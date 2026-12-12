// Command warmbox is the self-hosted GUI-desktop orchestrator: it boots
// microVMs from a pre-baked image with vfkit, keeps a warm pool, and streams
// each desktop to the browser — voxl by default, noVNC as the fallback.
package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"golang.org/x/sys/unix"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/s3"
	rfs "github.com/rclone/rclone/fs"

	"warmbox/internal/api"
	"warmbox/internal/catalog"
	"warmbox/internal/config"
	"warmbox/internal/desktop"
	"warmbox/internal/egress"
	"warmbox/internal/imagecfg"
	"warmbox/internal/release"
	"warmbox/internal/update"
	"warmbox/internal/volume"
)

// version is the release string reported by `warmbox version` and /api/status.
// "dev" is a build that is not any release, so `warmbox version` says so and the
// update check stays quiet rather than claiming a release is newer than a tree
// it knows nothing about. Releases override it: goreleaser passes
// -X main.version={{ .Tag }}.
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		cmdHome()
		return
	}
	switch os.Args[1] {
	case "daemon":
		cmdDaemon(os.Args[2:])
	case "service":
		cmdService(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		usage()
	case "setup":
		cmdSetup(os.Args[2:])
	case "login":
		cmdLogin(os.Args[2:])
	case "logout":
		cmdLogout(os.Args[2:])
	case "create":
		cmdCreate(os.Args[2:])
	case "images":
		cmdImages(os.Args[2:])
	case "image":
		cmdImage(os.Args[2:])
	case "list":
		cmdList(os.Args[2:])
	case "destroy":
		cmdDestroy(os.Args[2:])
	case "extend":
		cmdExtend(os.Args[2:])
	case "history":
		cmdHistory(os.Args[2:])
	case "processes":
		cmdProcesses(os.Args[2:])
	case "connect":
		cmdConnect(os.Args[2:])
	case "ssh":
		cmdSSH(os.Args[2:])
	case "checkpoint":
		cmdCheckpoint(os.Args[2:])
	case "checkpoints":
		cmdCheckpoints(os.Args[2:])
	case "restore":
		cmdRestore(os.Args[2:])
	case "hibernate":
		cmdHibernate(os.Args[2:])
	case "wake":
		cmdWake(os.Args[2:])
	case "volume":
		cmdVolume(os.Args[2:])
	case "snapshot":
		cmdSnapshot(os.Args[2:])
	case "cloud":
		cmdCloud(os.Args[2:])
	default:
		unknownCommand(os.Args[1])
	}
}

// cmdHome is what a bare `warmbox` prints: where the daemon is and what to do
// next, instead of a wall of usage.
func cmdHome() {
	base := apiBase(":7070")
	fmt.Fprintln(os.Stderr, "warmbox — self-hosted GUI desktop microVMs")

	client := &http.Client{Timeout: 2 * time.Second}
	homeReq, _ := http.NewRequest(http.MethodGet, withToken(base+"/api/desktops", tokenDefault()), nil)
	if s := sessionCookieValue(); s != "" {
		homeReq.AddCookie(&http.Cookie{Name: "warmbox_session", Value: s})
	}
	resp, err := client.Do(homeReq)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\ndaemon: not running (%s)\n", base)
		fmt.Fprintln(os.Stderr, "  start it in the background:  warmbox service start")
		fmt.Fprintln(os.Stderr, "  or in the foreground:        warmbox daemon")
	} else if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		fmt.Fprintf(os.Stderr, "\ndaemon: running at %s, but no session\n", base)
		fmt.Fprintln(os.Stderr, "  sign in first:  warmbox login")
	} else {
		defer resp.Body.Close()
		var out struct {
			Desktops []struct {
				ID      string `json:"id"`
				State   string `json:"state"`
				GuestIP string `json:"guest_ip"`
			} `json:"desktops"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		fmt.Fprintf(os.Stderr, "\ndaemon: running at %s\n", base)
		fmt.Fprintf(os.Stderr, "dashboard: %s/\n", base)
		if len(out.Desktops) == 0 {
			fmt.Fprintln(os.Stderr, "desktops: none")
		} else {
			for _, d := range out.Desktops {
				fmt.Fprintf(os.Stderr, "  %-14s %-6s %s%s\n", d.ID, d.State, base, "/d/"+d.ID)
			}
		}
	}
	fmt.Fprintln(os.Stderr, "\ncommands: login · logout · create [--image NAME] · images · list · destroy · volume · snapshot · service")
	fmt.Fprintln(os.Stderr, "          warmbox help for everything")
}

// unknownCommand prints a suggestion for a mistyped command (e.g. "deamon").
func unknownCommand(cmd string) {
	known := []string{"daemon", "service", "setup", "login", "logout", "create", "images", "image",
		"list", "destroy", "extend", "history", "processes", "volume", "snapshot", "version", "help"}
	best, dist := "", 3
	for _, k := range known {
		if d := editDistance(cmd, k); d < dist {
			best, dist = k, d
		}
	}
	if best != "" {
		fmt.Fprintf(os.Stderr, "unknown command %q — did you mean %q?\n", cmd, best)
	} else {
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
	}
	fmt.Fprintln(os.Stderr, "run `warmbox help` for the list")
	os.Exit(1)
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func usage() {
	fmt.Fprint(os.Stderr, `warmbox — self-hosted GUI desktop orchestrator (vfkit + voxl)

Usage:
  warmbox daemon            Run the orchestrator (web dashboard + REST API)
  warmbox service <cmd>     Manage the background daemon (launchd on macOS,
                            systemd on Linux):
                            install | start | stop | restart | status
  warmbox setup             Install what's missing: hypervisor, guest image, noVNC
                            (the fallback console)
  warmbox login             Sign in as a user (stores a session)
  warmbox logout            End the CLI session
  warmbox create            Provision a desktop, print its console URL
                            (--ttl 600 stops it by itself; --idempotency-key
                            makes a retry safe)
  warmbox images            List the named guest images the daemon can boot
  warmbox image build <name> Build an image from the registry in deploy/images
                            (--all builds every image the checkout can build)
  warmbox image pack <name> Pack an image into <name>.tar.zst (compressed)
  warmbox image pull <name> [file|url]
                            Expand an image into the images directory; with no
                            source, the published image for this platform
  warmbox image list        List the local images (offline)
  warmbox image import <file|url> --name NAME
                            Import an installer ISO as a bootable image
                            (--disk-size 20G, --firmware auto|efi|bios,
                            --sha256 HEX)
  warmbox list              List desktops
  warmbox destroy <id>      Destroy a desktop
  warmbox extend <id> --ttl <seconds>
                            Move a desktop's auto-stop deadline (0 = never)
  warmbox history <id>      What the guest has run, with its output
  warmbox processes <id>    What is running in the guest right now
  warmbox connect <id>      Open an interactive shell inside a desktop
                            (full terminal when the image supports it)
  warmbox ssh <id> [-- cmd]  SSH into a desktop (dropbear, key-only, port 22)
  warmbox checkpoint <id> [name]
                            Save a desktop's live memory to disk (keeps running)
  warmbox checkpoints <id>  List a desktop's memory checkpoints
  warmbox restore <id> [name]
                            Roll a desktop back to a checkpoint, in place
  warmbox hibernate <id>    Checkpoint a desktop and stop it (no RAM, no CPU)
  warmbox wake <id>         Resume a hibernated desktop from its checkpoint
  warmbox version           Print the version

  warmbox volume create <name> [--size 8G] [--from <name>] [--from-snapshot <id>]
  warmbox volume list
  warmbox volume clone <name> <new>
  warmbox volume rm <name>
  warmbox volume gc [--dry-run]

  warmbox snapshot create <volume> [--name <id>]
  warmbox snapshot list
  warmbox snapshot rm <id>

  warmbox cloud set --bucket <name> --endpoint <url> --access-key <k> --secret-key <s>
  warmbox cloud show        Show where volume bytes are stored
  warmbox cloud clear       Forget the cloud settings (back to local storage)

The daemon needs vfkit (brew install vfkit) and a pre-baked guest image
(see deploy/guest/Dockerfile).
`)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// stat reports whether path is non-empty and exists.
func stat(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func addCommonFlags(fs *flag.FlagSet, cfg *desktop.Config) {
	fs.StringVar(&cfg.WorkDir, "workdir", cfg.WorkDir, "state directory")
	fs.StringVar(&cfg.Image, "image", cfg.Image, "default guest image to boot and warm (default: xfce)")
	fs.StringVar(&cfg.ImageDir, "image-dir", cfg.ImageDir, "directory of guest images (<name>/ with meta.json)")
	fs.StringVar(&cfg.GPU, "gpu", cfg.GPU, "virtio-gpu size, e.g. 1440x900 (empty = headless)")
	fs.BoolVar(&cfg.Input, "input", cfg.Input, "attach virtio keyboard/pointing devices")
	fs.StringVar(&cfg.Accel, "accel", cfg.Accel, "QEMU accelerator: kvm (default) or tcg (software emulation, slow)")
	fs.BoolVar(&cfg.GUI, "gui", cfg.GUI, "open the hypervisor window (vfkit only; bring-up aid)")
	fs.StringVar(&cfg.TLSCert, "tls-cert", cfg.TLSCert, "serve the dashboard over HTTPS with this certificate")
	fs.StringVar(&cfg.TLSKey, "tls-key", cfg.TLSKey, "private key for --tls-cert")
	fs.BoolVar(&cfg.Insecure, "insecure", cfg.Insecure, "allow a non-loopback --addr with no TLS (plaintext cookies and console)")
	fs.StringVar(&cfg.NoVNCDir, "novnc", cfg.NoVNCDir, "noVNC asset directory")
	fs.StringVar(&cfg.VfkitPath, "vfkit", cfg.VfkitPath, "vfkit binary")
	fs.StringVar(&cfg.Backend, "backend", cfg.Backend, "hypervisor backend (vfkit)")
	fs.StringVar(&cfg.APIAddr, "addr", cfg.APIAddr, "HTTP listen address (dashboard + API)")
	fs.StringVar(&cfg.GuestAddr, "guest-addr", cfg.GuestAddr, "address for guest readiness callbacks (default: the guest gateway on the daemon port; \"off\" disables)")
	fs.StringVar(&cfg.HostAddr, "host", cfg.HostAddr, "address guests use to reach this host")
	fs.UintVar(&cfg.MemMiB, "mem", cfg.MemMiB, "memory per VM (MiB)")
	fs.UintVar(&cfg.CPUs, "cpus", cfg.CPUs, "vCPUs per VM")
	fs.IntVar(&cfg.PoolSize, "pool", cfg.PoolSize, "warm pool size")
	fs.DurationVar(&cfg.PoolIdleTimeout, "pool-idle-timeout", cfg.PoolIdleTimeout, "drain warm-pool VMs after this long without a lease, reclaiming their RAM (0 = keep warm)")
	fs.StringVar(&cfg.ShareDir, "share", cfg.ShareDir, "host directory shared with guests via virtiofs (mounted at /workspace)")
	fs.StringVar(&cfg.ShareTag, "share-tag", cfg.ShareTag, "virtiofs mount tag")
	fs.StringVar(&cfg.Token, "token", cfg.Token, "deprecated and ignored; use account login")
	fs.StringVar(&cfg.VolumeDir, "volume-dir", cfg.VolumeDir, "local cache dir for volume images")
	fs.StringVar(&cfg.VolumeBase, "volume-base", cfg.VolumeBase, "base ext4 image cloned for new volumes")
	fs.IntVar(&cfg.VolumeChunkMiB, "volume-chunk", cfg.VolumeChunkMiB, "volume transfer chunk size (MiB)")
	fs.StringVar(&cfg.VolumePrefix, "volume-prefix", cfg.VolumePrefix, "remote prefix for volumes")
	fs.StringVar(&cfg.EgressAddr, "egress", cfg.EgressAddr, "run the egress policy proxy on this address (e.g. :8099; empty = off)")
	fs.Var(listFlag{&cfg.Allow}, "allow", "comma-separated allowed domains for guest egress (default-deny when set)")
	fs.Var(listFlag{&cfg.Deny}, "deny", "comma-separated denied domains for guest egress")
}

// listFlag collects a comma-separated flag into a []string.
type listFlag struct{ v *[]string }

func (l listFlag) String() string {
	if l.v == nil {
		return ""
	}
	return strings.Join(*l.v, ",")
}
func (l listFlag) Set(s string) error {
	*l.v = egress.ParseList(s)
	return nil
}

const warmboxLabel = "com.warmbox.daemon"

// On macOS the daemon runs as a system LaunchDaemon (/Library/LaunchDaemons),
// not a per-user LaunchAgent. macOS local-network privacy (Apple TN3179)
// exempts launchd *daemons* — and root, and Terminal/SSH children — but
// explicitly not launchd *agents*. An agent is therefore denied vmnet, the
// 192.168.64.0/24 network vfkit puts guests on: the daemon cannot dial its own
// guests, and every exec, console and `warmbox connect` fails with
// "no route to host" (which the API reports as "could not reach the desktop's
// agent"). A daemon is exempt, so this is the shape that reaches guests.
func launchDaemonPath() string {
	return filepath.Join("/Library/LaunchDaemons", warmboxLabel+".plist")
}

// legacyLaunchAgentPath is the old per-user path. `service install` migrates
// away from it; it survives so the stale plist can be found and removed.
func legacyLaunchAgentPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", warmboxLabel+".plist")
}

// serviceOwner is the account the daemon runs as: the user who invoked
// `sudo warmbox service install`, never root. The daemon owns that user's
// ~/.warmbox, and it still reaches vmnet because local-network privacy exempts
// a launchd daemon regardless of the uid it runs as (TN3179).
type serviceOwner struct {
	name  string
	group string
	uid   int
	gid   int
	home  string
}

// resolveServiceOwner finds the real user behind a possible `sudo`. sudo sets
// SUDO_USER to the invoking account; without it (already root, or no sudo) we
// fall back to the current user.
func resolveServiceOwner() (serviceOwner, error) {
	name := os.Getenv("SUDO_USER")
	if name == "" || name == "root" {
		u, err := user.Current()
		if err != nil {
			return serviceOwner{}, err
		}
		name = u.Username
	}
	u, err := user.Lookup(name)
	if err != nil {
		return serviceOwner{}, fmt.Errorf("cannot resolve user %q: %w", name, err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	group := u.Gid
	if grp, err := user.LookupGroupId(u.Gid); err == nil {
		group = grp.Name
	}
	return serviceOwner{name: u.Username, group: group, uid: uid, gid: gid, home: u.HomeDir}, nil
}

// launchdLoaded reports whether the warmbox daemon is loaded. It checks the
// system domain (the supported install) and, for an install that predates the
// LaunchDaemon, the invoking user's per-user agent domain.
func launchdLoaded() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	if launchctlPrint("system/" + warmboxLabel) {
		return true
	}
	uid := os.Getuid()
	if s := os.Getenv("SUDO_UID"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			uid = n
		}
	}
	return launchctlPrint(fmt.Sprintf("gui/%d/%s", uid, warmboxLabel))
}

// launchctlPrint reports whether launchctl knows about a target (a loaded job).
func launchctlPrint(target string) bool {
	c := exec.Command("launchctl", "print", target)
	c.Stdout, c.Stderr = nil, nil
	return c.Run() == nil
}

// preflightAddr refuses to start a daemon on an address another one holds: that
// would silently run a second orchestrator (e.g. alongside the launchd service)
// with different settings. A short retry covers a service handover.
func preflightAddr(addr string) {
	var lerr error
	for i := 0; i < 6; i++ {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		lerr = err
		time.Sleep(500 * time.Millisecond)
	}
	if serviceRunning() {
		fatal("another daemon is already listening on %s (the background service).\n  stop it first:  warmbox service stop\n  (or run this on a different --addr)", addr)
	}
	fatal("can't listen on %s: %v", addr, lerr)
}

// serviceToken used to mint the shared daemon token at ~/.warmbox/token. The
// daemon now ignores --token entirely (accounts own access), so new service
// installs no longer write it; the flag itself stays accepted so plists written
// by older versions keep starting.

// appendServiceFlags puts the configured knobs on the daemon's command line, so
// a service runs with what it was installed with instead of the built-in
// defaults. Anything still at its default is left off, which keeps the unit
// honest about what was chosen and lets a later default reach people who never
// asked for anything.
//
// Sizing used to be accepted by `service install` and then silently dropped:
// the unit was written without it, the daemon started on 4 GiB and 4 vCPUs, and
// nothing anywhere said the flag had been ignored. On a small host that is more
// memory than the machine has.
func appendServiceFlags(args []string, cfg *desktop.Config) []string {
	def := desktop.DefaultConfig()
	if cfg.MemMiB != def.MemMiB {
		args = append(args, "--mem", fmt.Sprint(cfg.MemMiB))
	}
	if cfg.CPUs != def.CPUs {
		args = append(args, "--cpus", fmt.Sprint(cfg.CPUs))
	}
	if cfg.GPU != def.GPU {
		args = append(args, "--gpu", cfg.GPU)
	}
	if cfg.Input != def.Input {
		args = append(args, "--input")
	}
	if cfg.Accel != def.Accel {
		args = append(args, "--accel", cfg.Accel)
	}
	if cfg.GuestAddr != def.GuestAddr {
		args = append(args, "--guest-addr", cfg.GuestAddr)
	}
	// A service bound to the network needs its certificate remembered, or it
	// would refuse to start when the unit runs it without one.
	if cfg.TLSCert != "" {
		args = append(args, "--tls-cert", cfg.TLSCert)
	}
	if cfg.TLSKey != "" {
		args = append(args, "--tls-key", cfg.TLSKey)
	}
	if cfg.Insecure {
		args = append(args, "--insecure")
	}
	return args
}

// renderLaunchDaemonPlist builds the system plist. It runs as the invoking
// user (UserName + GroupName + HOME), so the daemon owns that user's ~/.warmbox
// while still counting as a launchd daemon for local-network privacy.
func renderLaunchDaemonPlist(cfg *desktop.Config, pool int, owner serviceOwner) (string, error) {
	if vf, err := exec.LookPath(cfg.VfkitPath); err == nil {
		cfg.VfkitPath = vf
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	logPath := filepath.Join(cfg.WorkDir, "daemon.log")

	args := []string{
		self, "daemon",
		"--workdir", cfg.WorkDir,
		"--addr", cfg.APIAddr,
		"--pool", fmt.Sprint(pool),
		"--pool-idle-timeout", cfg.PoolIdleTimeout.String(),
		"--vfkit", cfg.VfkitPath,
	}
	// Sizing is persisted so `service install --mem 1024` means something. It
	// used to be accepted and silently dropped, which left the daemon on the
	// built-in 4 GiB and 4 vCPUs with no way to tell it otherwise — on a small
	// host that is the whole machine.
	if cfg.Image != "" {
		args = append(args, "--image", cfg.Image)
	}
	args = appendServiceFlags(args, cfg)
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	var b strings.Builder
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", esc(a))
	}

	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>UserName</key><string>%s</string>
  <key>GroupName</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key><string>%s</string>
    <key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, warmboxLabel, esc(owner.name), esc(owner.group), b.String(), esc(owner.home), esc(logPath), esc(logPath))
	return plist, nil
}

// writeLaunchDaemon installs the plist into /Library/LaunchDaemons. launchd
// requires the file to be root:wheel 0644, so this must run as root (via sudo).
func writeLaunchDaemon(plist string) error {
	if err := os.MkdirAll(filepath.Dir(launchDaemonPath()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(launchDaemonPath(), []byte(plist), 0o644); err != nil {
		return err
	}
	if err := os.Chown(launchDaemonPath(), 0, 0); err != nil {
		return err
	}
	return os.Chmod(launchDaemonPath(), 0o644)
}

// ensureDirsOwned creates the daemon's state directories owned by the user it
// runs as. `sudo warmbox service install` runs as root, so a plain MkdirAll
// would leave the daemon unable to write its own state.
func ensureDirsOwned(cfg *desktop.Config, owner serviceOwner) error {
	dirs := []string{cfg.WorkDir, filepath.Join(cfg.WorkDir, "vms"), filepath.Join(cfg.WorkDir, "snapshots")}
	if cfg.VolumeDir != "" {
		dirs = append(dirs, cfg.VolumeDir)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
		if err := os.Chown(d, owner.uid, owner.gid); err != nil {
			return err
		}
	}
	return nil
}

// migrateLegacyAgent removes a per-user LaunchAgent left by an older install.
// It must be booted out before the system daemon starts, or the old job keeps
// the API port and the daemon cannot bind.
func migrateLegacyAgent(owner serviceOwner, lcQuiet func(...string) error) {
	_ = lcQuiet("bootout", fmt.Sprintf("gui/%d/%s", owner.uid, warmboxLabel))
	_ = os.Remove(legacyLaunchAgentPath(owner.home))
}

// cmdService manages the warmbox daemon as a background service: launchd on
// macOS, systemd on Linux.
func cmdService(args []string) {
	switch runtime.GOOS {
	case "darwin":
		serviceLaunchd(args)
	case "linux":
		serviceSystemd(args)
	default:
		fatal("service management supports macOS (launchd) and Linux (systemd); elsewhere run `warmbox daemon` under your init system")
	}
}

// serviceLaunchd manages the daemon as a system launchd daemon (macOS). A
// system daemon is what reaches vmnet guests under local-network privacy; see
// the note on launchDaemonPath.
func serviceLaunchd(args []string) {
	cfg := desktop.DefaultConfig()
	pool := 0
	fs := flag.NewFlagSet("service", flag.ExitOnError)
	fs.StringVar(&cfg.WorkDir, "workdir", cfg.WorkDir, "state directory")
	fs.StringVar(&cfg.APIAddr, "addr", cfg.APIAddr, "HTTP listen address (dashboard + API)")
	fs.StringVar(&cfg.GuestAddr, "guest-addr", cfg.GuestAddr, "address for guest readiness callbacks (default: the guest gateway on the daemon port; \"off\" disables)")
	fs.StringVar(&cfg.Image, "image", cfg.Image, "default image")
	fs.UintVar(&cfg.MemMiB, "mem", cfg.MemMiB, "memory per VM (MiB)")
	fs.UintVar(&cfg.CPUs, "cpus", cfg.CPUs, "vCPUs per VM")
	fs.StringVar(&cfg.GPU, "gpu", cfg.GPU, "virtio-gpu size, e.g. 1440x900 (empty = headless)")
	fs.BoolVar(&cfg.Input, "input", cfg.Input, "attach virtio keyboard/pointing devices")
	fs.StringVar(&cfg.TLSCert, "tls-cert", cfg.TLSCert, "serve the dashboard over HTTPS with this certificate")
	fs.StringVar(&cfg.TLSKey, "tls-key", cfg.TLSKey, "private key for --tls-cert")
	fs.BoolVar(&cfg.Insecure, "insecure", cfg.Insecure, "allow a non-loopback --addr with no TLS")
	fs.IntVar(&pool, "pool", 0, "warm pool size (0 = boot on demand; 1+ = instant create, holds RAM)")
	sub := ""
	if len(args) > 0 {
		sub = args[0]
		_ = fs.Parse(args[1:])
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	owner, err := resolveServiceOwner()
	if err != nil {
		fatal("Error: %v", err)
	}
	// Under sudo, HOME is root's home. The service belongs to the human who ran
	// it, so default the state directory there too.
	if !setFlags["workdir"] {
		cfg.WorkDir = filepath.Join(owner.home, ".warmbox")
	}

	domain := "system"
	target := domain + "/" + warmboxLabel
	lc := func(a ...string) error {
		cmd := exec.Command("launchctl", a...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		return cmd.Run()
	}
	lcQuiet := func(a ...string) error {
		return exec.Command("launchctl", a...).Run()
	}
	loaded := func() bool { return launchctlPrint(target) }
	// bootstrap can race a just-issued bootout (launchd returns before the old
	// process exits), so retry briefly.
	bootstrap := func() error {
		var err error
		for i := 0; i < 10; i++ {
			if err = lc("bootstrap", domain, launchDaemonPath()); err == nil {
				return nil
			}
			time.Sleep(400 * time.Millisecond)
		}
		return err
	}
	// explainRoot teaches the fix instead of just refusing. Writing the plist to
	// /Library/LaunchDaemons and bootstrapping the system domain are privileged,
	// but the daemon still runs as the invoking user, not root.
	explainRoot := func(verb string) {
		self, _ := os.Executable()
		fatal(`a system LaunchDaemon is required on macOS so the daemon can reach its guests.

macOS local-network privacy exempts launchd *daemons* but denies per-user
*agents* (Apple TN3179), so a per-user service cannot connect to the vmnet
guests — every exec, console and "warmbox connect" fails with "no route to
host". Install warmbox in the system domain instead (it still runs as %s):

  sudo %s service %s`, owner.name, self, verb)
	}
	// Rewrite the plist when asked to (install), when flags are given, or when
	// no plist exists yet — but not on a bare start/restart, which must keep the
	// configured pool/image.
	needWrite := sub == "install" || len(setFlags) > 0 || !stat(launchDaemonPath())

	switch sub {
	case "install", "start":
		if os.Geteuid() != 0 {
			explainRoot(sub)
		}
		if err := ensureDirsOwned(cfg, owner); err != nil {
			fatal("Error: %v", err)
		}
		if needWrite {
			plist, err := renderLaunchDaemonPlist(cfg, pool, owner)
			if err != nil {
				fatal("Error: %v", err)
			}
			if err := writeLaunchDaemon(plist); err != nil {
				fatal("Error: %v", err)
			}
		}
		if sub == "install" {
			// Boot out any older install first, or it keeps the API port.
			migrateLegacyAgent(owner, lcQuiet)
			_ = lcQuiet("bootout", target)
		}
		if !loaded() {
			if err := bootstrap(); err != nil {
				fatal("Error: %v", err)
			}
		} else if err := lc("kickstart", target); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintf(os.Stderr, "started %s (system LaunchDaemon, running as %s)\n", warmboxLabel, owner.name)
	case "stop":
		if os.Geteuid() != 0 {
			explainRoot("stop")
		}
		if !loaded() {
			fmt.Fprintln(os.Stderr, "not running")
			return
		}
		if err := lc("bootout", target); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintln(os.Stderr, "stopped")
	case "restart":
		if os.Geteuid() != 0 {
			explainRoot("restart")
		}
		if needWrite {
			plist, err := renderLaunchDaemonPlist(cfg, pool, owner)
			if err != nil {
				fatal("Error: %v", err)
			}
			if err := writeLaunchDaemon(plist); err != nil {
				fatal("Error: %v", err)
			}
		}
		if loaded() {
			_ = lcQuiet("bootout", target)
		}
		if err := bootstrap(); err != nil {
			fatal("Error (install first?): %v", err)
		}
		fmt.Fprintln(os.Stderr, "restarted")
	case "status":
		if !stat(launchDaemonPath()) {
			if stat(legacyLaunchAgentPath(owner.home)) {
				self, _ := os.Executable()
				fmt.Fprintln(os.Stderr, "installed as a per-user LaunchAgent, which macOS local-network privacy blocks from reaching guests.")
				fmt.Fprintf(os.Stderr, "reinstall as a system daemon:  sudo %s service install\n", self)
				return
			}
			fmt.Fprintln(os.Stderr, "not installed")
			return
		}
		if !loaded() {
			fmt.Fprintln(os.Stderr, "not running")
		}
		_ = lc("print", target)
	default:
		fatal("Usage: warmbox service <install|start|stop|restart|status> [--pool N] [--image NAME]")
	}
}

// --- systemd (Linux) ---

// warmboxUnit is the systemd unit name; the launchd equivalent is warmboxLabel.
const warmboxUnit = "warmbox.service"

// systemdUserScope reports whether we manage a per-user unit rather than a
// machine-wide one: root installs a system unit (usable for KVM and networking
// without extra grants), everyone else a user unit.
func systemdUserScope() bool { return os.Geteuid() != 0 }

func systemdUnitPath() string {
	if !systemdUserScope() {
		return filepath.Join("/etc/systemd/system", warmboxUnit)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", warmboxUnit)
}

// systemctlArgs prefixes the verb with --user when we manage a user unit.
func systemctlArgs(verb ...string) []string {
	if systemdUserScope() {
		return append([]string{"--user"}, verb...)
	}
	return verb
}

func systemctlOut() string {
	if systemdUserScope() {
		return "--user "
	}
	return ""
}

// systemdActive reports whether the unit exists and is running.
func systemdActive() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	cmd := exec.Command("systemctl", systemctlArgs("is-active", "--quiet", warmboxUnit)...)
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Run() == nil
}

// systemdState is the unit's state as systemd sees it ("active", "activating",
// "failed", …), for reporting honestly when it will not stay up.
func systemdState() string {
	out, err := exec.Command("systemctl", systemctlArgs("is-active", warmboxUnit)...).Output()
	if err != nil && len(out) == 0 {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// systemdWaitActive waits briefly for the unit to settle. A daemon that is
// missing QEMU or the guest image exits immediately, and with Restart=always
// systemd reports "activating" — worth waiting to distinguish that from a
// success.
func systemdWaitActive(within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if systemdState() == "active" {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// serviceRunning reports whether the background service is running: launchd on
// macOS, systemd on Linux. Used to explain a port that is already taken.
func serviceRunning() bool {
	switch runtime.GOOS {
	case "darwin":
		return launchdLoaded()
	case "linux":
		return systemdActive()
	}
	return false
}

// systemdQuote renders one ExecStart argument the way systemd parses it.
func systemdQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// writeSystemdUnit renders the unit from the same settings the launchd plist
// carries, so both hosts describe the same daemon.
func writeSystemdUnit(cfg *desktop.Config, pool int, backend string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{
		self, "daemon",
		"--workdir", cfg.WorkDir,
		"--addr", cfg.APIAddr,
		"--pool", fmt.Sprint(pool),
		"--pool-idle-timeout", cfg.PoolIdleTimeout.String(),
		"--backend", backend,
	}
	if cfg.Image != "" {
		args = append(args, "--image", cfg.Image)
	}
	args = appendServiceFlags(args, cfg)
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, systemdQuote(a))
	}
	// A system unit waits for the network and is wanted by multi-user.target. The
	// per-user manager has no network-online.target, so a user unit just wants
	// default.target (and stops when the user's last session ends unless
	// lingering is on — see lingerHint).
	after, wantedBy := "After=network-online.target\nWants=network-online.target\n", "multi-user.target"
	if systemdUserScope() {
		after, wantedBy = "", "default.target"
	}
	// A system service inherits almost no environment, and warmbox resolves its
	// default paths (~/.warmbox/vmlinux, …) from $HOME. Without HOME the daemon
	// ends up looking for ".warmbox/vmlinux" relative to the root directory and
	// dies at startup, so set it explicitly.
	home, herr := os.UserHomeDir()
	if herr != nil || home == "" {
		return fmt.Errorf("can't determine the home directory to run the service from: %w", herr)
	}
	unit := fmt.Sprintf(`[Unit]
Description=warmbox — self-hosted GUI desktop microVMs
%s
[Service]
Type=simple
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
Environment=HOME=%s
ExecStart=%s
Restart=always
RestartSec=2
# The daemon parents each VM process, so stop the whole tree together.
KillMode=mixed
TimeoutStopSec=30

[Install]
WantedBy=%s
`, after, systemdQuote(home), strings.Join(quoted, " "), wantedBy)

	if err := os.MkdirAll(filepath.Dir(systemdUnitPath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(systemdUnitPath(), []byte(unit), 0o644)
}

// lingerHint makes a user service survive logout (and therefore start at boot).
// Without it, systemd stops the unit when the last session ends.
func lingerHint() {
	user := os.Getenv("USER")
	if user == "" {
		user = fmt.Sprint(os.Getuid())
	}
	cmd := exec.Command("loginctl", "enable-linger", user)
	cmd.Stdout, cmd.Stderr = nil, nil
	if cmd.Run() == nil {
		fmt.Fprintln(os.Stderr, "enabled lingering: the service starts at boot, no login needed")
		return
	}
	fmt.Fprintf(os.Stderr, "note: a user service stops when you log out. To start it at boot:\n  sudo loginctl enable-linger %s\n", user)
}

// serviceSystemd manages the daemon as a systemd unit (Linux).
func serviceSystemd(args []string) {
	cfg := desktop.DefaultConfig()
	pool := 0
	backend := "qemu"
	fs := flag.NewFlagSet("service", flag.ExitOnError)
	fs.StringVar(&cfg.WorkDir, "workdir", cfg.WorkDir, "state directory")
	fs.StringVar(&cfg.APIAddr, "addr", cfg.APIAddr, "HTTP listen address (dashboard + API)")
	fs.StringVar(&cfg.GuestAddr, "guest-addr", cfg.GuestAddr, "address for guest readiness callbacks (default: the guest gateway on the daemon port; \"off\" disables)")
	fs.StringVar(&cfg.Image, "image", cfg.Image, "default image")
	fs.UintVar(&cfg.MemMiB, "mem", cfg.MemMiB, "memory per VM (MiB)")
	fs.UintVar(&cfg.CPUs, "cpus", cfg.CPUs, "vCPUs per VM")
	fs.StringVar(&cfg.GPU, "gpu", cfg.GPU, "virtio-gpu size, e.g. 1440x900 (empty = headless)")
	fs.BoolVar(&cfg.Input, "input", cfg.Input, "attach virtio keyboard/pointing devices")
	fs.StringVar(&cfg.Accel, "accel", cfg.Accel, "QEMU accelerator: kvm (default) or tcg (software emulation, slow)")
	fs.StringVar(&cfg.TLSCert, "tls-cert", cfg.TLSCert, "serve the dashboard over HTTPS with this certificate")
	fs.StringVar(&cfg.TLSKey, "tls-key", cfg.TLSKey, "private key for --tls-cert")
	fs.BoolVar(&cfg.Insecure, "insecure", cfg.Insecure, "allow a non-loopback --addr with no TLS")
	fs.IntVar(&pool, "pool", 0, "warm pool size (0 = boot on demand; 1+ = instant create, holds RAM)")
	fs.StringVar(&backend, "backend", backend, "hypervisor backend (qemu on Linux)")
	sub := ""
	if len(args) > 0 {
		sub = args[0]
		_ = fs.Parse(args[1:])
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	// Confirm the daemon actually stays up: systemd reports success as soon as
	// the process is spawned, so a daemon that cannot start (no QEMU, no guest
	// image) would otherwise look like a win while it crash-loops.
	verifyUp := func() {
		if systemdWaitActive(10 * time.Second) {
			return
		}
		fmt.Fprintf(os.Stderr, "✗ %s is not staying up (systemd reports %q)\n", warmboxUnit, systemdState())
		fmt.Fprintf(os.Stderr, "  the daemon exits immediately when something is missing; see why:\n")
		fmt.Fprintf(os.Stderr, "    journalctl %s-u %s -n 20 --no-pager\n", systemctlOut(), warmboxUnit)
		fmt.Fprintln(os.Stderr, "  then re-run:  warmbox setup")
		os.Exit(1)
	}

	unitPath := systemdUnitPath()
	sc := func(a ...string) error {
		cmd := exec.Command("systemctl", systemctlArgs(a...)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	// Rewrite the unit when asked to (install), when flags are given, or when no
	// unit exists yet — but not on a bare start/restart, which must keep the
	// configured pool/image.
	needWrite := sub == "install" || len(setFlags) > 0 || !stat(unitPath)

	switch sub {
	case "install", "start":
		if err := cfg.EnsureDirs(); err != nil {
			fatal("Error: %v", err)
		}
		if needWrite {
			if err := writeSystemdUnit(cfg, pool, backend); err != nil {
				fatal("Error: %v", err)
			}
		}
		if err := sc("daemon-reload"); err != nil {
			fatal("Error: %v", err)
		}
		if sub == "install" {
			if err := sc("enable", warmboxUnit); err != nil {
				fatal("Error: %v", err)
			}
		}
		verb := "start"
		if systemdActive() {
			verb = "restart"
		}
		if err := sc(verb, warmboxUnit); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintf(os.Stderr, "started %s\n", warmboxUnit)
		verifyUp()
		fmt.Fprintf(os.Stderr, "unit: %s\nlogs: journalctl %s-u %s -f\n", unitPath, systemctlOut(), warmboxUnit)
		if sub == "install" && systemdUserScope() {
			lingerHint()
		}
	case "stop":
		if !systemdActive() {
			fmt.Fprintln(os.Stderr, "not running")
			return
		}
		if err := sc("stop", warmboxUnit); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintln(os.Stderr, "stopped")
	case "restart":
		if needWrite {
			if err := writeSystemdUnit(cfg, pool, backend); err != nil {
				fatal("Error: %v", err)
			}
			if err := sc("daemon-reload"); err != nil {
				fatal("Error: %v", err)
			}
		}
		verb := "start"
		if systemdActive() {
			verb = "restart"
		}
		if err := sc(verb, warmboxUnit); err != nil {
			fatal("Error (install first?): %v", err)
		}
		verifyUp()
		fmt.Fprintln(os.Stderr, "restarted")
	case "status":
		if !stat(unitPath) {
			fmt.Fprintf(os.Stderr, "not installed (%s)\n", unitPath)
			return
		}
		if !systemdActive() {
			fmt.Fprintln(os.Stderr, "not running")
		}
		_ = sc("status", "--no-pager", warmboxUnit)
		fmt.Fprintf(os.Stderr, "unit: %s\nlogs: journalctl %s-u %s -f\n", unitPath, systemctlOut(), warmboxUnit)
	default:
		fatal("Usage: warmbox service <install|start|stop|restart|status> [--pool N] [--image NAME]")
	}
}

func cmdDaemon(args []string) {
	cfg := desktop.DefaultConfig()
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	addCommonFlags(fs, cfg)
	_ = fs.Parse(args)

	if cfg.Token != "" {
		fmt.Fprintln(os.Stderr, "warmbox: --token is deprecated and ignored; sign in through setup or `warmbox login`")
	}
	if err := cfg.EnsureDirs(); err != nil {
		fatal("Error: %v", err)
	}
	preflightAddr(cfg.APIAddr)
	requireSafeBind(cfg)
	// Clear anything a previous daemon left behind before booting new VMs: we
	// hold the address now, so survivors belong to a crashed run (RAM, control
	// sockets and attached volumes included).
	if n := desktop.Reap(cfg, os.Stderr); n > 0 {
		fmt.Fprintf(os.Stderr, "warmbox: reaped %d leftover vm(s) from a previous run\n", n)
	}
	mgr := desktop.NewManager(cfg, os.Stderr)
	images := mgr.Images()
	if len(images) == 0 {
		fatal("no guest image in %s\n  run `warmbox setup` to install one,\n  or build one with `warmbox image build <name>` (see deploy/images/)", cfg.ImageDir)
	}
	fmt.Fprintf(os.Stderr, "warmbox: images: %v\n", images)
	// The default image must be one of them: a daemon whose --image points at
	// something it cannot boot would fail every unnamed create instead of
	// failing here, where the reason is obvious.
	deflt := desktop.DefaultFor(cfg.Image)
	if !slices.Contains(images, deflt) {
		fatal("default image %q not found under %s (have: %v)", deflt, cfg.ImageDir, images)
	}
	// An image built against a newer guest agent may make calls this daemon
	// cannot serve; say so now rather than at the first exec.
	for name, meta := range mgr.ImageMetas() {
		if meta.AgentAPI > desktop.AgentAPI {
			fmt.Fprintf(os.Stderr, "warmbox: warning: image %q targets agent API %d, this daemon speaks %d\n",
				name, meta.AgentAPI, desktop.AgentAPI)
		}
	}
	// A guest sized larger than its host is not caught anywhere else: it boots,
	// it reports ready, and then everything crawls while the host swaps. Say so
	// here, while the numbers are still in front of whoever set them.
	if total := hostRAMMiB(); total > 0 {
		pool := cfg.PoolSize + 1 // the pool, plus the desktop someone will ask for
		switch {
		case int(cfg.MemMiB) > total:
			fmt.Fprintf(os.Stderr, "warmbox: warning: each VM is sized at %d MiB, more than this host's %d MiB\n", cfg.MemMiB, total)
			fmt.Fprintln(os.Stderr, "warmbox:   lower it with --mem (a service keeps what `service install --mem` was given)")
		case int(cfg.MemMiB)*pool > total*9/10:
			fmt.Fprintf(os.Stderr, "warmbox: warning: %d VM(s) at %d MiB is %d MiB on a %d MiB host\n",
				pool, cfg.MemMiB, int(cfg.MemMiB)*pool, total)
			fmt.Fprintln(os.Stderr, "warmbox:   lower --pool or --mem if creates start to crawl")
		}
	}

	p := desktop.NewPool(mgr, cfg.PoolSize, cfg.PoolIdleTimeout, os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, backedBy := newVolumeStore(ctx, cfg)
	cat := openCatalog(cfg)
	if store != nil {
		backfillCatalog(ctx, cat, store, cfg)
		mgr.SetOnDestroy(func(vm *desktop.VM) {
			if vm.Volume == "" {
				return
			}
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := store.Commit(cctx, vm.Volume); err != nil {
				fmt.Fprintf(os.Stderr, "volume: commit %s: %v\n", vm.Volume, err)
			}
			if cat != nil {
				_ = cat.ReleaseLease(vm.Volume, vm.ID)
			} else {
				store.Release(vm.Volume, vm.ID)
			}
		})
	}

	go p.Run(ctx)

	apiSrv := api.New(mgr, p, cfg, store, cat, os.Stderr)

	// Desktops that were given a lifetime stop by themselves when it runs
	// out. The deadline lives in the catalog, so it survives a restart.
	apiSrv.StartExpiryReaper(ctx)

	// Leases never survive their VM, but they survive a daemon crash (SQLite
	// outlives the process that wrote it): reclaim anything a dead run left
	// held, or its volumes 409 forever.
	if n := apiSrv.ReapStaleLeases(); n > 0 {
		fmt.Fprintf(os.Stderr, "warmbox: reclaimed %d stale volume lease(s) from a previous run\n", n)
	}

	if cfg.EgressAddr != "" {
		policy := egress.Policy{Allow: cfg.Allow, Deny: cfg.Deny}
		eg := egress.New(cfg.EgressAddr, policy, os.Stderr, apiSrv.EgressPolicyForIP)
		if err := eg.Start(); err != nil {
			fatal("egress proxy: %v", err)
		}
		fmt.Fprintf(os.Stderr, "warmbox: egress policy on %s (default-deny=%v allow=%v deny=%v)\n",
			cfg.EgressAddr, policy.DefaultDeny(), cfg.Allow, cfg.Deny)
	}
	apiSrv.SetStatusInfo(api.StatusInfo{
		Version:       version,
		Backend:       cfg.Backend,
		VolumesBacked: backedBy,
		DefaultImage:  desktop.DefaultFor(cfg.Image),
	})
	// "Is there something newer?" for the Daemon tab. It runs in the
	// background and caches its answer: /api/status is polled, GitHub's API is
	// rate-limited, and a settings page should never wait on the network. The
	// installed image's checksum lives beside the image, so a daemon started
	// after `warmbox setup` picks the new one up on its own.
	updater := update.New(update.Config{
		Repo:         release.Repo,
		Current:      version,
		Arch:         runtime.GOARCH,
		ImageURL:     release.ImageURL(desktop.DefaultFor(cfg.Image), runtime.GOARCH),
		ImageRelease: release.ImagesTag,
		ImageSHA: func() string {
			return desktop.ReadImageSHA(filepath.Join(cfg.ImageDir, desktop.DefaultFor(cfg.Image)))
		},
	})
	apiSrv.SetUpdater(updater)
	updater.Start(ctx)
	// ReadHeaderTimeout and IdleTimeout only; a WriteTimeout or ReadTimeout
	// would kill the WebSocket/SSE streams and the long agent waits.
	srv := &http.Server{Addr: cfg.APIAddr, Handler: apiSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		fmt.Fprintf(os.Stderr, "warmbox: listening on %s (pool=%d)\n", cfg.APIAddr, cfg.PoolSize)
		var err error
		if cfg.TLSCert != "" && cfg.TLSKey != "" {
			fmt.Fprintf(os.Stderr, "warmbox: TLS on: %s\n", cfg.TLSCert)
			err = srv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "warmbox: server error: %v\n", err)
			stop()
		}
	}()
	// Guests dial the gateway address, never loopback, so their readiness
	// callbacks get a separate listener that serves nothing else. Keeping the
	// dashboard on --addr means it is not reachable from the network.
	guestSrv := serveGuestCallbacks(ctx, apiSrv, cfg)

	<-ctx.Done()
	fmt.Fprintln(os.Stderr, "warmbox: shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	if guestSrv != nil {
		_ = guestSrv.Shutdown(shutCtx)
	}
	mgr.Shutdown()
}

// serveGuestCallbacks listens for guest readiness callbacks on the gateway
// address guests are told to dial. The vmnet interface may not exist until the
// first VM boots, so it retries instead of failing startup, backing off from
// 250ms (the interface can appear at any moment during that first boot) to a
// steady 30s, and stops retrying when ctx is cancelled. Returns the server
// (nil when no separate listener is needed) for shutdown.
func serveGuestCallbacks(ctx context.Context, apiSrv *api.Server, cfg *desktop.Config) *http.Server {
	addr := guestListenAddr(cfg)
	if addr == "" {
		return nil
	}
	srv := &http.Server{Handler: apiSrv.GuestHandler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		warned := false
		backoff := 250 * time.Millisecond
		for {
			ln, err := net.Listen("tcp", addr)
			if err == nil {
				fmt.Fprintf(os.Stderr, "warmbox: guest callbacks on %s\n", addr)
				if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
					fmt.Fprintf(os.Stderr, "warmbox: guest listener: %v\n", err)
				}
				return
			}
			if !warned {
				fmt.Fprintf(os.Stderr, "warmbox: waiting for %s before guests can report ready (%v)\n", addr, err)
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}()
	return srv
}

// guestListenAddr is where the guest-only listener belongs: the gateway guests
// dial, on the daemon's port. Empty when the main listener already covers it
// (wildcard bind, or the same address) or when it has been turned off.
func guestListenAddr(cfg *desktop.Config) string {
	if cfg.GuestAddr == "off" {
		return ""
	}
	if cfg.GuestAddr != "" {
		return cfg.GuestAddr
	}
	if cfg.HostAddr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(cfg.APIAddr)
	if err != nil || port == "" {
		return ""
	}
	if host == "" {
		// A wildcard bind already answers on the gateway address.
		return ""
	}
	addr := net.JoinHostPort(cfg.HostAddr, port)
	if addr == cfg.APIAddr {
		return ""
	}
	return addr
}

// newVolumeStore builds a volume store backed by the configured cloud remote
// (S3/R2) when credentials are set, otherwise by a local directory so volumes
// still work for local development. It returns the store and a short human
// description of where volume bytes are kept (surfaced in the dashboard). The
// store is nil if none could be created.
func newVolumeStore(ctx context.Context, cfg *desktop.Config) (*volume.Store, string) {
	chunk := int64(cfg.VolumeChunkMiB) << 20

	if rc, err := config.LoadGlobal(); err == nil && rc != nil && rc.DefaultBucket != "" {
		if f, err := rc.NewFs(ctx, rc.DefaultBucket, ""); err == nil {
			fmt.Fprintf(os.Stderr, "warmbox: volumes backed by remote bucket %q\n", rc.DefaultBucket)
			return volume.NewStore(f, cfg.VolumePrefix, cfg.VolumeDir, cfg.VolumeBase, chunk),
				"rclone · " + rc.DefaultBucket
		} else {
			fmt.Fprintf(os.Stderr, "warmbox: volume remote unavailable (%v); using local storage\n", err)
		}
	}

	local := filepath.Join(cfg.WorkDir, "volume-remote")
	if err := os.MkdirAll(local, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "warmbox: volumes disabled: %v\n", err)
		return nil, "disabled"
	}
	f, err := rfs.NewFs(ctx, local)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warmbox: volumes disabled: %v\n", err)
		return nil, "disabled"
	}
	fmt.Fprintf(os.Stderr, "warmbox: volumes backed by local dir %s (no cloud remote configured; run `warmbox cloud set`)\n", local)
	st := volume.NewStore(f, cfg.VolumePrefix, cfg.VolumeDir, cfg.VolumeBase, chunk)
	// The remote is a dir on this disk: read chunks straight through to it
	// instead of copying every byte into the local cache first.
	st.SetLocalRemoteDir(local)
	return st, "local"
}

// openCatalog opens the SQLite catalog at <workdir>/warmbox.db.
func openCatalog(cfg *desktop.Config) *catalog.DB {
	cat, err := catalog.Open(filepath.Join(cfg.WorkDir, "warmbox.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warmbox: catalog disabled: %v\n", err)
		return nil
	}
	return cat
}

// backfillCatalog mirrors volumes that already exist in remote storage into the
// local catalog, so volumes created before the catalog existed still show up.
func backfillCatalog(ctx context.Context, cat *catalog.DB, store *volume.Store, cfg *desktop.Config) {
	if cat == nil {
		return
	}
	vols, err := store.List(ctx)
	if err != nil {
		return
	}
	for _, m := range vols {
		if _, err := cat.GetVolume(m.Name); err == nil {
			continue
		}
		_ = cat.UpsertVolume(&catalog.Volume{
			Name:      m.Name,
			Size:      m.Size,
			ChunkSize: m.ChunkSize,
			Remote:    cfg.VolumePrefix + "/" + m.Name,
			From:      m.From,
			CreatedAt: m.Created,
		})
	}
}

// requireSafeBind refuses to expose a plaintext daemon to the network.
//
// The dashboard, its session cookie, the console websocket and the guest agent
// API all travel in the clear, and each is a way into a machine. Loopback is the
// default and the only safe answer without TLS, so anything else has to be
// paired with a certificate or with an explicit --insecure — a decision someone
// makes on purpose, rather than one that happens because a colon got typed in
// front of the port.
func requireSafeBind(cfg *desktop.Config) {
	if bindIsLoopback(cfg.APIAddr) {
		return
	}
	if cfg.TLSCert != "" && cfg.TLSKey != "" {
		return
	}
	if cfg.Insecure {
		fmt.Fprintf(os.Stderr, "warmbox: warning: %s is reachable from the network without TLS\n", cfg.APIAddr)
		fmt.Fprintln(os.Stderr, "warmbox:   the dashboard, its session cookie and every console are plaintext")
		return
	}
	fatal("refusing to listen on %s without TLS.\n"+
		"  Everything the daemon serves is plaintext: the dashboard, its session cookie,\n"+
		"  the console stream and the guest API. Pick one:\n"+
		"    bind 127.0.0.1 and tunnel to it    ssh -L 7070:127.0.0.1:7070 <user>@<host>\n"+
		"    give it a certificate             --tls-cert cert.pem --tls-key key.pem\n"+
		"    accept it knowingly               --insecure", cfg.APIAddr)
}

// bindIsLoopback reports whether an address only accepts connections from this
// machine. An empty host (":7070") means every interface, which is the opposite
// of loopback and the case most likely to be typed by accident.
func bindIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// hostRAMMiB is the machine's total memory, or 0 when it cannot be read.
// It is used only to warn: a guest sized larger than its host still boots, it
// just makes everything else slow, and nothing else in the daemon would notice.
func hostRAMMiB() int {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.HasPrefix(line, "MemTotal:") {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 2 {
				return 0
			}
			kb, err := strconv.Atoi(f[1])
			if err != nil {
				return 0
			}
			return kb / 1024
		}
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return 0
		}
		b, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return 0
		}
		return int(b / (1 << 20))
	}
	return 0
}

// missingImages names the images the daemon expects but cannot find.
func missingImages(cfg *desktop.Config, want ...string) []string {
	have := desktop.ImagesIn(cfg.ImageDir)
	var missing []string
	for _, name := range want {
		if !slices.Contains(have, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

// --- making the host ready ---------------------------------------------------
//
// `setup` should leave a working machine, not a list of chores: when the
// hypervisor or the guest image is missing it installs or builds it, unless
// --no-install says otherwise.

func have(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// runCmd runs a command with its output attached, so the user can see what is
// being installed.
func runCmd(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	fmt.Fprintf(os.Stderr, "    $ %s %s\n", name, strings.Join(args, " "))
	return cmd.Run()
}

// installPackages installs host packages with whichever package manager this
// distro uses, as root (through sudo when needed).
func installPackages(names []string) bool {
	asRoot := func(bin string, args ...string) error {
		if os.Geteuid() == 0 {
			return runCmd("", os.Environ(), bin, args...)
		}
		if !have("sudo") {
			return fmt.Errorf("%s needs root and sudo is not installed", bin)
		}
		return runCmd("", os.Environ(), "sudo", append([]string{bin}, args...)...)
	}
	switch {
	case have("apt-get"):
		_ = asRoot("apt-get", "update", "-qq") // a fresh machine has no package index
		return asRoot("apt-get", append([]string{"install", "-y"}, names...)...) == nil
	case have("dnf"):
		return asRoot("dnf", append([]string{"install", "-y"}, names...)...) == nil
	case have("yum"):
		return asRoot("yum", append([]string{"install", "-y"}, names...)...) == nil
	case have("zypper"):
		return asRoot("zypper", append([]string{"install", "-y"}, names...)...) == nil
	case have("pacman"):
		return asRoot("pacman", append([]string{"-S", "--noconfirm"}, names...)...) == nil
	case have("apk"):
		return asRoot("apk", append([]string{"add"}, names...)...) == nil
	}
	return false
}

// ensureHypervisor makes sure the backend this host will actually use is
// installed.
func ensureHypervisor(cfg *desktop.Config, allowInstall bool) bool {
	if cfg.Backend != "qemu" {
		if have(cfg.VfkitPath) {
			fmt.Fprintln(os.Stderr, "✓ vfkit found")
			return true
		}
		if !allowInstall {
			fmt.Fprintln(os.Stderr, "✗ vfkit not found (--no-install)")
			return false
		}
		if !have("brew") {
			fmt.Fprintln(os.Stderr, "✗ vfkit not found, and Homebrew is not installed — see https://brew.sh")
			return false
		}
		fmt.Fprintln(os.Stderr, "… installing vfkit")
		if runCmd("", os.Environ(), "brew", "install", "vfkit") != nil || !have(cfg.VfkitPath) {
			fmt.Fprintln(os.Stderr, "✗ could not install vfkit")
			return false
		}
		fmt.Fprintln(os.Stderr, "✓ vfkit installed")
		return true
	}

	bin := desktop.QEMUSystemBinary()
	if !have(bin) {
		if !allowInstall {
			fmt.Fprintf(os.Stderr, "✗ %s not found (--no-install)\n", bin)
			return false
		}
		// Package names differ across distros, so try the usual suspects.
		candidates := [][]string{{"qemu-system-x86"}, {"qemu-kvm"}}
		if runtime.GOARCH == "arm64" {
			candidates = [][]string{{"qemu-system-arm"}, {"qemu-system-aarch64"}}
		}
		fmt.Fprintf(os.Stderr, "… installing %s\n", bin)
		for _, c := range candidates {
			if installPackages(c) && have(bin) {
				break
			}
		}
		if !have(bin) {
			fmt.Fprintf(os.Stderr, "✗ could not install %s — install it yourself, then re-run `warmbox setup`\n", bin)
			return false
		}
		fmt.Fprintf(os.Stderr, "✓ %s installed\n", bin)
	} else {
		fmt.Fprintf(os.Stderr, "✓ %s found\n", bin)
	}

	if err := kvmUsable(); err != nil {
		// Virtualisation is sometimes just not loaded yet; try the module once.
		_ = runCmd("", os.Environ(), "modprobe", "kvm")
		if err := kvmUsable(); err != nil {
			fmt.Fprintf(os.Stderr, "✗ /dev/kvm is not usable: %v\n", err)
			fmt.Fprintln(os.Stderr, "  enable virtualisation (BIOS/VM settings), or let this user open /dev/kvm (the kvm group)")
			fmt.Fprintln(os.Stderr, "  no KVM on this machine (Docker, WSL1, no VT)? desktops can still run emulated, about 20x slower:")
			fmt.Fprintln(os.Stderr, "    warmbox service install --pool 1 --accel tcg")
			return false
		}
	}
	fmt.Fprintln(os.Stderr, "✓ /dev/kvm")
	return true
}

// kvmUsable reports whether QEMU could actually use /dev/kvm.
//
// Existing is not the same as usable: QEMU opens this read-write, and a daemon
// running as a user outside the kvm group finds a file it can stat but not open.
// A stat-only check prints "✓ /dev/kvm" and leaves the VM to die at boot with
// "Could not access KVM kernel module: Permission denied".
func kvmUsable() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// buildGuestImage builds one guest image on this machine — there is no artifact
// to download for this platform, so it fetches the source for this version and
// runs the same registry-driven build `warmbox image build` does. Needs Docker,
// and about fifteen minutes.
func buildGuestImage(cfg *desktop.Config, allowInstall bool, name string) error {
	if !have("docker") {
		if !allowInstall {
			return fmt.Errorf("Docker is needed to build the guest image (--no-install given)")
		}
		fmt.Fprintln(os.Stderr, "… Docker is required to build the image; installing it")
		if !installPackages([]string{"docker.io"}) && !installPackages([]string{"docker"}) {
			return fmt.Errorf("could not install Docker — install it, then re-run `warmbox setup`")
		}
		if !have("docker") {
			return fmt.Errorf("Docker is installed but not on PATH — start it and re-run `warmbox setup`")
		}
	}

	dir, err := os.MkdirTemp("", "warmbox-src-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	fmt.Fprintf(os.Stderr, "… fetching the source for %s\n", version)
	url := release.SourceURL(version)
	if err := fetchTarball(url, dir); err != nil {
		return fmt.Errorf("%v\n  (or build it by hand: ./deploy/guest/build.sh in a checkout)", err)
	}

	fmt.Fprintln(os.Stderr, "… building the guest image (about 15 minutes; the build prints its own progress)")
	c, err := imagecfg.LoadOne(imagecfg.Dir(dir), name)
	if err != nil {
		return fmt.Errorf("the source for %s has no image called %q: %v", version, name, err)
	}
	if err := buildImage(c, filepath.Join(dir, "deploy"), cfg.WorkDir, "linux/"+runtime.GOARCH, false); err != nil {
		return fmt.Errorf("the guest image build failed: %v", err)
	}
	return nil
}

func cmdSetup(args []string) {
	cfg := desktop.DefaultConfig()
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	fs.StringVar(&cfg.WorkDir, "workdir", cfg.WorkDir, "state directory")
	fs.StringVar(&cfg.ImageDir, "image-dir", cfg.ImageDir, "directory of guest images")
	fs.StringVar(&cfg.Image, "image", cfg.Image, "guest image to install and make the default (default: xfce)")
	fs.StringVar(&cfg.NoVNCDir, "novnc", cfg.NoVNCDir, "noVNC asset directory")
	fs.StringVar(&cfg.Backend, "backend", cfg.Backend, "hypervisor backend (vfkit, qemu)")
	imageURL := fs.String("image-url", "", "guest image archive (default: the published release for this image)")
	imageSHA := fs.String("image-sha256", "", "expected sha256 (default: fetched from <url>.sha256)")
	force := fs.Bool("force", false, "re-download the guest image even if it is already installed")
	noImage := fs.Bool("no-image", false, "skip the guest image; check everything else")
	noInstall := fs.Bool("no-install", false, "don't install missing prerequisites, just report them")
	_ = fs.Parse(args)
	allowInstall := !*noInstall
	image := desktop.DefaultFor(cfg.Image)

	if err := cfg.EnsureDirs(); err != nil {
		fatal("Error: %v", err)
	}

	fmt.Fprintln(os.Stderr, "warmbox setup")
	ready := ensureHypervisor(cfg, allowInstall)

	switch {
	case *noImage:
		fmt.Fprintln(os.Stderr, "… skipping the guest image (--no-image)")
	case !*force && len(missingImages(cfg, image)) == 0:
		fmt.Fprintf(os.Stderr, "✓ guest image %q in %s\n", image, filepath.Join(cfg.ImageDir, image))
	default:
		if err := installGuestImage(cfg, image, *imageURL, *imageSHA, *force, allowInstall); err != nil {
			fmt.Fprintf(os.Stderr, "✗ guest image: %v\n", err)
			ready = false
		}
	}

	if _, err := os.Stat(filepath.Join(cfg.NoVNCDir, "vnc.html")); err == nil {
		fmt.Fprintf(os.Stderr, "✓ noVNC at %s\n", cfg.NoVNCDir)
	} else {
		fmt.Fprintf(os.Stderr, "… fetching noVNC to %s\n", cfg.NoVNCDir)
		if err := fetchNoVNC(cfg.NoVNCDir); err != nil {
			fmt.Fprintf(os.Stderr, "✗ noVNC download failed: %v\n", err)
			ready = false
		} else {
			fmt.Fprintf(os.Stderr, "✓ noVNC installed\n")
		}
	}

	if !ready {
		// Say so plainly: the daemon cannot start, and telling someone to
		// install the service here would just leave them with a unit that
		// crash-loops.
		fmt.Fprintln(os.Stderr, "\nnot ready: fix the ✗ lines above, then run `warmbox setup` again.")
		os.Exit(1)
	}

	fmt.Fprintln(os.Stderr, "\nready. start the daemon:")
	fmt.Fprintln(os.Stderr, "  warmbox service install --pool 1   # background service")
	fmt.Fprintln(os.Stderr, "  warmbox create                     # a desktop; prints its URL")
	fmt.Fprintf(os.Stderr, "\nthe dashboard is on %s\n", dashboardURL(cfg.APIAddr))
}

// dashboardURL says where to point a browser. The daemon binds loopback by
// default, so on a remote host the useful instruction is a tunnel rather than
// the machine's public address — and it is plaintext HTTP, so exposing it is a
// poor idea.
func dashboardURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "7070"
	}
	switch host {
	case "", "0.0.0.0", "::":
		return fmt.Sprintf("http://<this-host>:%s\n  (bound to every interface: reachable from the network, and plaintext — put a TLS proxy in front)", port)
	case "127.0.0.1", "::1", "localhost":
		return fmt.Sprintf("http://localhost:%s\n  from another machine, tunnel it:  ssh -L %s:127.0.0.1:%s <user>@<host>", port, port, port)
	}
	return "http://" + net.JoinHostPort(host, port)
}

// installGuestImage gets one guest image onto this machine: it downloads the
// published archive when there is one, and builds it from source when there is
// not. The archive is verified against the published checksum before anything
// lands under ImageDir.
func installGuestImage(cfg *desktop.Config, name, url, sha string, force, allowInstall bool) error {
	explicit := url != ""
	if !explicit {
		url = release.ImageURL(name, runtime.GOARCH)
	}
	if force {
		_ = os.Remove(filepath.Join(cfg.ImageDir, "."+name+".download.tar.zst"))
	}
	dir := filepath.Join(cfg.ImageDir, name)

	if sha == "" {
		s, err := desktop.FetchChecksum(url + ".sha256")
		if err != nil {
			if explicit {
				return fmt.Errorf("could not read %s.sha256: %v", url, err)
			}
			// Nothing published for this platform, so make one here rather than
			// leaving the user to do it.
			fmt.Fprintf(os.Stderr, "… no published image %q for %s/%s\n", name, runtime.GOOS, runtime.GOARCH)
			if err := buildGuestImage(cfg, allowInstall, name); err != nil {
				return err
			}
			if missing := missingImages(cfg, name); len(missing) > 0 {
				return fmt.Errorf("the build finished but %s has no %q image", cfg.ImageDir, name)
			}
			fmt.Fprintf(os.Stderr, "✓ guest image %q built in %s\n", name, dir)
			// Not a published archive, so there is nothing to compare it to;
			// the dashboard says "built locally" instead of offering an update.
			_ = desktop.WriteImageSHA(dir, "local")
			return seedVolumeBase(cfg, name)
		}
		sha = s
	}

	fmt.Fprintf(os.Stderr, "… fetching the %s guest image for %s (several hundred MB, resumable)\n  %s\n", name, runtime.GOARCH, url)
	if err := desktop.FetchImage(cfg.ImageDir, name, url, sha, os.Stderr); err != nil {
		return fmt.Errorf("%v\n  (re-run to resume; pass --force to start clean)", err)
	}
	fmt.Fprintf(os.Stderr, "✓ guest image %q installed in %s\n", name, dir)
	return seedVolumeBase(cfg, name)
}

// seedVolumeBase puts an image's volume-base.img where volumes look for it. The
// base is a shared sparse ext4 seed that travels inside the image archive, so
// the first image installed with one provides it for the whole machine.
func seedVolumeBase(cfg *desktop.Config, name string) error {
	if cfg.VolumeBase == "" || stat(cfg.VolumeBase) {
		return nil
	}
	src := filepath.Join(cfg.ImageDir, name, "volume-base.img")
	if !stat(src) {
		return nil
	}
	if err := desktop.CopyFile(src, cfg.VolumeBase); err != nil {
		return fmt.Errorf("installing the volume base: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ volume base seeded from the %s image\n", name)
	return nil
}

const noVNCTarball = "https://github.com/novnc/noVNC/archive/refs/tags/v1.6.0.tar.gz"

// fetchNoVNC is a thin wrapper: noVNC ships as a GitHub source archive.
func fetchNoVNC(dest string) error { return fetchTarball(noVNCTarball, dest) }

// fetchTarball downloads a gzipped tar and unpacks it into dest, stripping the
// single leading directory that GitHub wraps source archives in.
func fetchTarball(url, dest string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// Strip the leading "<name>-<version>/" path component.
		name := hdr.Name
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		} else {
			continue
		}
		if name == "" {
			continue
		}
		out := filepath.Join(dest, name)
		if hdr.Typeflag == tar.TypeDir {
			_ = os.MkdirAll(out, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		f, err := os.Create(out)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
	return nil
}

func apiBase(addr string) string {
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	if strings.HasPrefix(addr, ":") {
		return "http://localhost" + addr
	}
	return "http://" + addr
}

// withToken appends the daemon token as a query parameter when set.
func withToken(rawURL, token string) string {
	if token == "" {
		return rawURL
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + "token=" + url.QueryEscape(token)
}

// tokenDefault resolves a user API token: $WARMBOX_TOKEN, else the legacy
// token file (~/.warmbox/token) if one exists. Prefer `warmbox login`, which
// stores a session cookie instead.
func tokenDefault() string {
	if t := os.Getenv("WARMBOX_TOKEN"); t != "" {
		return t
	}
	if home, err := os.UserHomeDir(); err == nil {
		if b, err := os.ReadFile(filepath.Join(home, ".warmbox", "token")); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// sessionFile is where `warmbox login` keeps the session cookie (0600).
func sessionFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".warmbox", "session")
}

// warmboxDir is the CLI's home for its own key material (session-adjacent,
// never the user's ssh config).
func warmboxDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".warmbox")
}

func sessionCookieValue() string {
	p := sessionFile()
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// doAuthed executes a request with the login session attached. An explicit
// --token still travels as ?token= (user API tokens work there); the session
// cookie takes precedence server-side. A 401 means login is missing or
// expired, never a transient error, so it explains itself.
// defaultAPITimeout bounds every daemon call: a stalled network used to hang
// the CLI forever (a hung connect even survived SIGTERM, because its cleanup
// call hung too). Commands that legitimately wait override it per call.
const defaultAPITimeout = 30 * time.Second

// createTimeout covers a cold boot: the server waits up to ~120s for
// readiness before giving up, so anything shorter would kill healthy creates.
const createTimeout = 180 * time.Second

// destroyTimeout covers a slow volume commit: destroy commits the volume
// before answering, and a multi-GB commit outlasts the default API timeout —
// which used to make the CLI report failure for an operation that then
// succeeded server-side (and left the lease looking stale).
const destroyTimeout = 150 * time.Second

// cleanupTimeout bounds best-effort teardown (connect's session DELETE):
// long enough for a slow daemon, short enough that Ctrl-C always exits.
const cleanupTimeout = 5 * time.Second

func doAuthed(req *http.Request) (*http.Response, error) {
	return doAuthedTimeout(req, defaultAPITimeout)
}

// doAuthedTimeout is doAuthed with an explicit timeout; timeout <= 0 means
// none (the connect output stream lives as long as the session).
func doAuthedTimeout(req *http.Request, timeout time.Duration) (*http.Response, error) {
	// A user API token in the query string only authorizes reads: the server
	// refuses to let a URL authorize a mutation, because URLs leak into logs
	// and history. The CLI builds its URLs with ?token= everywhere, so the
	// token is moved into an Authorization header here, where it is safe and
	// works for every method. Without this, `warmbox create --token ...` and
	// every other write answered 401.
	if q := req.URL.Query(); q.Get("token") != "" {
		tok := q.Get("token")
		q.Del("token")
		req.URL.RawQuery = q.Encode()
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if s := sessionCookieValue(); s != "" {
		req.AddCookie(&http.Cookie{Name: "warmbox_session", Value: s})
	}
	client := http.DefaultClient
	if timeout > 0 {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%v (is the daemon at %s up?)", err, req.URL.Host)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		fatal("not logged in — run `warmbox login` (or pass --token with a user API token)")
	}
	return resp, err
}

func getAuthed(rawURL string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return doAuthed(req)
}

func postAuthed(rawURL, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return doAuthed(req)
}

// postAuthedTimeout is postAuthed with an explicit timeout (create waits out
// a whole cold boot server-side).
func postAuthedTimeout(rawURL, contentType string, body io.Reader, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return doAuthedTimeout(req, timeout)
}

// putAuthed is postAuthed with PUT: some endpoints (guest files) only speak
// it, and the mux answers any other method with 405.
func putAuthed(rawURL, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPut, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return doAuthed(req)
}

// readPassword prompts without echoing when a TTY is available.
func readPassword(prompt string) string {
	fmt.Fprintf(os.Stderr, "%s: ", prompt)
	if f, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0); err == nil {
		if pw, err := term.ReadPassword(int(f.Fd())); err == nil {
			f.Close()
			fmt.Fprintln(os.Stderr)
			return strings.TrimSpace(string(pw))
		}
		f.Close()
	}
	fmt.Fprintln(os.Stderr, "(warning: input will echo)")
	var line string
	_, _ = fmt.Scanln(&line)
	return strings.TrimSpace(line)
}

// cmdLogin authenticates as a user and stores the session cookie for later
// commands. `warmbox login --email a@b.c` prompts for the password;
// --password-stdin reads it (for scripts).
func cmdLogin(args []string) {
	addr := ":7070"
	email := ""
	passwordStdin := false
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&email, "email", email, "account email")
	fs.BoolVar(&passwordStdin, "password-stdin", false, "read the password from stdin")
	_ = fs.Parse(args)
	if email == "" {
		fmt.Fprint(os.Stderr, "email: ")
		_, _ = fmt.Scanln(&email)
		email = strings.TrimSpace(email)
	}
	var password string
	if passwordStdin {
		b, _ := io.ReadAll(os.Stdin)
		password = strings.TrimSpace(string(b))
	} else {
		password = readPassword("password")
	}
	if email == "" || password == "" {
		fatal("email and password are required")
	}
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	resp, err := http.Post(apiBase(addr)+"/api/login", "application/json", strings.NewReader(string(body)))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		var msg struct {
			Error   json.RawMessage `json:"error"`
			Message string          `json:"message"`
		}
		_ = json.Unmarshal(b, &msg)
		text := msg.Message
		if text == "" {
			var s string
			if json.Unmarshal(msg.Error, &s) == nil {
				text = s
			}
		}
		if text == "" {
			text = resp.Status
		}
		fatal("login failed: %s", text)
	}
	var session string
	for _, c := range resp.Cookies() {
		if c.Name == "warmbox_session" {
			session = c.Value
		}
	}
	if session == "" {
		fatal("login failed: daemon returned no session")
	}
	p := sessionFile()
	if p == "" {
		fatal("cannot determine home directory")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		fatal("Error: %v", err)
	}
	if err := os.WriteFile(p, []byte(session+"\n"), 0o600); err != nil {
		fatal("Error: %v", err)
	}
	var me struct {
		User struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"user"`
		Role      string `json:"role"`
		Workspace struct {
			Name string `json:"name"`
		} `json:"workspace"`
	}
	req, _ := http.NewRequest(http.MethodGet, apiBase(addr)+"/api/me", nil)
	req.AddCookie(&http.Cookie{Name: "warmbox_session", Value: session})
	if res, err := doAuthed(req); err == nil {
		defer res.Body.Close()
		_ = json.NewDecoder(res.Body).Decode(&me)
	}
	fmt.Fprintf(os.Stderr, "logged in as %s (%s · %s)\n", me.User.Email, me.Role, me.Workspace.Name)
}

// cmdLogout ends the session and deletes the stored credential.
func cmdLogout(args []string) {
	addr := ":7070"
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	_ = fs.Parse(args)
	if s := sessionCookieValue(); s != "" {
		req, _ := http.NewRequest(http.MethodPost, apiBase(addr)+"/api/logout", nil)
		req.AddCookie(&http.Cookie{Name: "warmbox_session", Value: s})
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	if p := sessionFile(); p != "" {
		_ = os.Remove(p)
	}
	fmt.Fprintln(os.Stderr, "logged out")
}

func cmdCreate(args []string) {
	addr := ":7070"
	token := tokenDefault()
	vol := ""
	image := ""
	ttl := 0
	idemKey := ""
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	fs.StringVar(&vol, "volume", "", "attach a persistent volume by name")
	fs.StringVar(&image, "image", "", "boot from a named image (e.g. omarchy)")
	fs.IntVar(&ttl, "ttl", 0, "stop the desktop by itself after this many seconds (0 = never)")
	fs.StringVar(&idemKey, "idempotency-key", "", "make the create safe to retry: the same key returns the same desktop")
	_ = fs.Parse(args)

	req := map[string]any{}
	if vol != "" {
		req["volume"] = vol
	}
	if image != "" {
		req["image"] = image
	}
	if ttl > 0 {
		req["ttl_seconds"] = ttl
	}
	var body io.Reader
	if len(req) > 0 {
		b, _ := json.Marshal(req)
		body = strings.NewReader(string(b))
	}
	req2, err := http.NewRequest(http.MethodPost, withToken(apiBase(addr)+"/api/desktops", token), body)
	if err != nil {
		fatal("Error: %v", err)
	}
	if len(req) > 0 {
		req2.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req2.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := doAuthedTimeout(req2, createTimeout)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		fatal("create failed: %s", apiErr(resp))
	}
	var out struct {
		ID  string `json:"id"`
		VNC string `json:"vnc"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if out.ID == "" {
		fatal("daemon returned no desktop (status %s)", resp.Status)
	}
	// A headless image answers with no console URL: say so, and print the
	// desktop's API resource instead of an empty path.
	if out.VNC == "" {
		fmt.Fprintf(os.Stderr, "desktop %s ready (headless — no screen)\n", out.ID)
	} else {
		fmt.Fprintf(os.Stderr, "desktop %s ready\n", out.ID)
	}
	loc := out.VNC
	if loc == "" {
		loc = "/api/desktops/" + out.ID
	}
	fmt.Printf("%s%s\n", apiBase(addr), loc)
}

// desktopFlags parses the flags every desktop-scoped command shares: where the
// daemon is and who to talk to it as. The command adds its own flags through
// setup. The positional arguments come back too, so a command can take the
// desktop's id.
func desktopFlags(args []string, name string, setup ...func(*flag.FlagSet)) (addr, token string, rest []string) {
	addr = ":7070"
	token = tokenDefault()
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	for _, f := range setup {
		f(fs)
	}
	rest = parseInterspersed(fs, args)
	return addr, token, rest
}

// cmdExtend moves a desktop's auto-stop deadline. A TTL of zero means the
// desktop never stops by itself.
func cmdExtend(args []string) {
	ttl := 0
	addr, token, rest := desktopFlags(args, "extend", func(fs *flag.FlagSet) {
		fs.IntVar(&ttl, "ttl", 0, "seconds until the desktop stops (0 = never)")
	})
	if len(rest) != 1 {
		fatal("Usage: warmbox extend <id> --ttl <seconds>   (0 = never stop by itself)")
	}
	if ttl < 0 {
		fatal("--ttl must be 0 or more")
	}
	b, _ := json.Marshal(map[string]any{"ttl_seconds": ttl})
	resp, err := postAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/extend", token),
		"application/json", strings.NewReader(string(b)))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("extend failed: %s", apiErr(resp))
	}
	var out struct {
		ExpiresAt string `json:"expiresAt"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.ExpiresAt == "" {
		fmt.Fprintf(os.Stderr, "%s will not stop by itself\n", rest[0])
		return
	}
	fmt.Fprintf(os.Stderr, "%s stops at %s\n", rest[0], out.ExpiresAt)
}

// cmdHistory lists what the guest has run. The guest keeps the record, so it
// says what happened in that desktop rather than in the daemon.
func cmdHistory(args []string) {
	limit := 50
	addr, token, rest := desktopFlags(args, "history", func(fs *flag.FlagSet) {
		fs.IntVar(&limit, "limit", 50, "how many entries to show")
	})
	if len(rest) != 1 {
		fatal("Usage: warmbox history <id> [--limit N]")
	}
	url := withToken(fmt.Sprintf("%s/api/desktops/%s/history?limit=%d", apiBase(addr), rest[0], limit), token)
	resp, err := getAuthed(url)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("history failed: %s", apiErr(resp))
	}
	var out struct {
		Entries []struct {
			Cmd    string `json:"cmd"`
			Exit   int    `json:"exit"`
			Output string `json:"output"`
		} `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if len(out.Entries) == 0 {
		fmt.Fprintln(os.Stderr, "nothing has run in that desktop yet")
		return
	}
	for _, e := range out.Entries {
		fmt.Printf("%-4d  %s\n", e.Exit, e.Cmd)
		if e.Output != "" {
			for _, line := range strings.Split(strings.TrimRight(e.Output, "\n"), "\n") {
				fmt.Printf("      %s\n", line)
			}
		}
	}
}

// cmdProcesses lists what is running in the guest now.
func cmdProcesses(args []string) {
	addr, token, rest := desktopFlags(args, "processes")
	if len(rest) != 1 {
		fatal("Usage: warmbox processes <id>")
	}
	resp, err := getAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/processes", token))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("processes failed: %s", apiErr(resp))
	}
	var out struct {
		Processes []struct {
			PID  int    `json:"pid"`
			PPID int    `json:"ppid"`
			User string `json:"user"`
			Args string `json:"args"`
		} `json:"processes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if len(out.Processes) == 0 {
		fmt.Fprintln(os.Stderr, "nothing is running")
		return
	}
	fmt.Printf("%-7s %-7s %-10s %s\n", "PID", "PPID", "USER", "COMMAND")
	for _, p := range out.Processes {
		fmt.Printf("%-7d %-7d %-10s %s\n", p.PID, p.PPID, p.User, p.Args)
	}
}

// cmdImage packs/pulls guest images and lists them offline.
func cmdImage(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: warmbox image <build|pack|pull|list|import>")
		os.Exit(1)
	}
	cfg := desktop.DefaultConfig()
	switch args[0] {
	case "build":
		cmdImageBuild(args[1:])
	case "list":
		names := desktop.ImagesIn(cfg.ImageDir)
		if len(names) == 0 {
			fmt.Fprintln(os.Stderr, "(no images)")
			return
		}
		for _, n := range names {
			fmt.Println(n)
		}
	case "pack":
		fs := flag.NewFlagSet("image pack", flag.ExitOnError)
		out := fs.String("o", "", "output path (default <images>/<name>.tar.zst)")
		rest := parseArgsAnywhere(fs, args[1:])
		if len(rest) < 1 {
			fatal("Usage: warmbox image pack <name> [-o out.tar.zst]")
		}
		label := rest[0]
		p, err := desktop.Pack(cfg.ImageDir, label, *out)
		if err != nil {
			fatal("Error: %v", err)
		}
		// Ship the checksum alongside, so `warmbox setup` can verify a download.
		sum, err := desktop.SHA256File(p)
		if err != nil {
			fatal("Error: %v", err)
		}
		side := p + ".sha256"
		if err := os.WriteFile(side, []byte(sum+"  "+filepath.Base(p)+"\n"), 0o644); err != nil {
			fatal("Error writing %s: %v", side, err)
		}
		fi, _ := os.Stat(p)
		fmt.Fprintf(os.Stderr, "packed %s -> %s (%.2f GiB)\n  sha256 %s\n  wrote %s\n",
			label, p, float64(fi.Size())/(1<<30), sum, side)
	case "pull":
		fs := flag.NewFlagSet("image pull", flag.ExitOnError)
		sha := fs.String("sha256", "", "expected sha256 (default: fetched from <url>.sha256)")
		rest := parseArgsAnywhere(fs, args[1:])
		if len(rest) < 1 || len(rest) > 2 {
			fatal("Usage: warmbox image pull <name> [file|url]\n" +
				"       warmbox image pull <name>   # the published image for this platform")
		}
		name := rest[0]
		src := release.ImageURL(name, runtime.GOARCH)
		if len(rest) == 2 {
			src = rest[1]
		}
		remote := strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://")
		if remote {
			// A download is checked against the published checksum before it is
			// expanded: an image is code that boots.
			if *sha == "" {
				s, err := desktop.FetchChecksum(src + ".sha256")
				if err != nil {
					if len(rest) == 2 {
						fatal("Error: could not read %s.sha256: %v\n  pass --sha256 to pull it anyway", src, err)
					}
					fatal("Error: no published image %q for %s/%s\n  build it here instead: warmbox image build %s",
						name, runtime.GOOS, runtime.GOARCH, name)
				}
				*sha = s
			}
			if err := desktop.FetchImage(cfg.ImageDir, name, src, *sha, os.Stderr); err != nil {
				fatal("Error: %v", err)
			}
		} else if err := desktop.Pull(cfg.ImageDir, name, src); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintf(os.Stderr, "pulled %s into %s\n", name, filepath.Join(cfg.ImageDir, name))
	case "import":
		cmdImageImport(args[1:])
	default:
		fatal("unknown image command %q (build|pack|pull|list|import)", args[0])
	}
}

// parseArgsAnywhere parses flags that appear before, between or after the
// positional arguments. The flag package stops at the first positional, which
// would make `warmbox image build lxqt --dry-run` treat --dry-run as an image
// name. Returns the positionals, in order.
func parseArgsAnywhere(fs *flag.FlagSet, args []string) []string {
	var rest []string
	for {
		// A bare -- ends flag parsing: everything after it is positional,
		// verbatim. This is what lets `warmbox ssh <id> -- ls -la` pass
		// dash-args through instead of choking on them as unknown flags.
		if len(args) > 0 && args[0] == "--" {
			return append(rest, args[1:]...)
		}
		_ = fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return rest
		}
		rest = append(rest, args[0])
		args = args[1:]
	}
}

// cmdImageBuild builds images from the registry in deploy/images.
//
// It is a checkout operation, like ./deploy/guest/build.sh itself: a released
// binary ships without an engine. What it adds is that the *definition* of an
// image lives in one place instead of in someone's shell history, and that the
// image's meta.json is generated from it rather than hand-written per engine.
func cmdImageBuild(args []string) {
	fs := flag.NewFlagSet("image build", flag.ExitOnError)
	deployDir := fs.String("deploy", "", "the checkout's deploy/ directory (default: found)")
	buildAll := fs.Bool("all", false, "build every image the checkout can build")
	publishable := fs.Bool("publishable", false, "print the names of the images marked publish: true, one per line")
	dryRun := fs.Bool("dry-run", false, "show what would run, building nothing")
	platform := fs.String("platform", "", "docker build platform, e.g. linux/arm64 (default: the script's)")
	rest := parseArgsAnywhere(fs, args)

	dir, err := findDeployDir(*deployDir)
	if err != nil {
		fatal("Error: %v", err)
	}
	reg := filepath.Join(dir, "images")
	cfgs, err := imagecfg.Load(reg)
	if err != nil {
		fatal("Error: %v", err)
	}

	workdir := desktop.DefaultConfig().WorkDir

	// Scripting hook: the release workflow asks the registry which images ship
	// rather than hard-coding a list that drifts from deploy/images/.
	if *publishable {
		for _, c := range cfgs {
			if c.Publish {
				fmt.Println(c.Name)
			}
		}
		return
	}

	// No target names the registry itself, which is the point of having one.
	if !*buildAll && len(rest) == 0 {
		printRegistry(cfgs, workdir)
		return
	}

	var targets []imagecfg.Config
	if *buildAll {
		for _, c := range cfgs {
			if c.RequiresInputs() {
				fmt.Fprintf(os.Stderr, "… skipping %s: the %s engine needs inputs from this host (%s)\n",
					c.Name, c.Engine, c.Script(dir))
				continue
			}
			targets = append(targets, c)
		}
	} else {
		for _, name := range rest {
			c, err := imagecfg.LoadOne(reg, name)
			if err != nil {
				fatal("Error: %v", err)
			}
			targets = append(targets, c)
		}
	}
	if len(targets) == 0 {
		fatal("nothing to build")
	}

	for _, c := range targets {
		if err := buildImage(c, dir, workdir, *platform, *dryRun); err != nil {
			fatal("Error: %v", err)
		}
	}
}

// buildImage renders one config into the environment its engine script already
// understands and runs it. The script stays the build system; the config is how
// the build is described.
func buildImage(c imagecfg.Config, deployDir, workdir, platform string, dryRun bool) error {
	script := c.Script(deployDir)
	if _, err := os.Stat(script); err != nil {
		return err
	}

	rendered := c.Env(platform)
	keys := make([]string, 0, len(rendered))
	for k := range rendered {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	env := os.Environ()
	for _, k := range keys {
		env = append(env, k+"="+rendered[k])
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "%s\n", script)
		for _, k := range keys {
			fmt.Fprintf(os.Stderr, "  %s=%s\n", k, rendered[k])
		}
		return nil
	}

	fmt.Fprintf(os.Stderr, "==> building %s (engine %s)\n", c.Name, c.Engine)
	cmd := exec.Command(script)
	cmd.Dir = filepath.Dir(deployDir)
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("building %s: %w", c.Name, err)
	}

	// The run-time contract is meta.json. If the engine did not honour META_JSON
	// the image would boot from a config nobody can see, so refuse it here
	// rather than discovering it on a desktop that refuses to open.
	out := c.OutDir(workdir)
	if _, err := os.Stat(filepath.Join(out, "meta.json")); err != nil {
		return fmt.Errorf("built %s but %s has no meta.json", c.Name, out)
	}
	fmt.Fprintf(os.Stderr, "✓ %s → %s\n  boot it with: warmbox create --image %s\n", c.Name, out, c.Name)
	return nil
}

// printRegistry lists what can be built and what is already installed.
func printRegistry(cfgs []imagecfg.Config, workdir string) {
	fmt.Fprintf(os.Stderr, "images that can be built (deploy/images)\n\n")
	fmt.Fprintf(os.Stderr, "  %-16s %-9s %-9s %-10s %s\n", "NAME", "ENGINE", "HEADLESS", "INSTALLED", "PUBLISHED")
	for _, c := range cfgs {
		headless, installed, published := "no", "no", "no"
		if c.Headless {
			headless = "yes"
		}
		if imageInstalled(c.OutDir(workdir)) {
			installed = "yes"
		}
		if c.Publish {
			published = "yes"
		}
		fmt.Fprintf(os.Stderr, "  %-16s %-9s %-9s %-10s %s\n", c.Name, c.Engine, headless, installed, published)
	}
	fmt.Fprintf(os.Stderr, "\nbuild one with: warmbox image build <name>\n")
}

// imageInstalled reports whether an image directory holds bootable artifacts —
// either kind of image, whether or not it has a meta.json.
func imageInstalled(dir string) bool {
	for _, f := range []string{"vmlinux", "disk.raw"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return true
		}
	}
	return false
}

// findDeployDir locates a checkout's deploy/ directory: an explicit flag, then
// $WARMBOX_DEPLOY, then the working directory and its parents, then wherever
// this binary lives (so ./warmbox at a repo root works).
func findDeployDir(explicit string) (string, error) {
	var candidates []string
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if env := os.Getenv("WARMBOX_DEPLOY"); env != "" {
		candidates = append(candidates, env)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, ancestors(wd)...)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, ancestors(filepath.Dir(exe))...)
	}
	for _, c := range candidates {
		// Accept either the deploy directory or the repo root containing it.
		for _, d := range []string{c, filepath.Join(c, "deploy")} {
			if isDeployDir(d) {
				return d, nil
			}
		}
	}
	return "", fmt.Errorf("no deploy/ directory found — run this from a checkout, or pass --deploy (or set WARMBOX_DEPLOY)")
}

// ancestors is dir and each of its parents, nearest first.
func ancestors(dir string) []string {
	var out []string
	for {
		out = append(out, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			return out
		}
		dir = parent
	}
}

func isDeployDir(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "images"))
	return err == nil && st.IsDir()
}

func cmdImages(args []string) {
	addr := ":7070"
	token := tokenDefault()
	fs := flag.NewFlagSet("images", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	_ = fs.Parse(args)

	resp, err := getAuthed(withToken(apiBase(addr)+"/api/images", token))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Images []string `json:"images"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if len(out.Images) == 0 {
		fmt.Fprintln(os.Stderr, "(no named images)")
		return
	}
	for _, n := range out.Images {
		fmt.Println(n)
	}
}

func cmdList(args []string) {
	addr := ":7070"
	token := tokenDefault()
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	_ = fs.Parse(args)

	resp, err := getAuthed(withToken(apiBase(addr)+"/api/desktops", token))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Desktops []struct {
			ID      string `json:"id"`
			State   string `json:"state"`
			GuestIP string `json:"guest_ip"`
		} `json:"desktops"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if len(out.Desktops) == 0 {
		fmt.Fprintln(os.Stderr, "(no desktops)")
		return
	}
	for _, d := range out.Desktops {
		fmt.Printf("%s  %-8s  %s\n", d.ID, d.State, d.GuestIP)
	}
}

func cmdDestroy(args []string) {
	addr := ":7070"
	token := tokenDefault()
	fs := flag.NewFlagSet("destroy", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	rest := parseInterspersed(fs, args)
	if len(rest) < 1 {
		fatal("Usage: warmbox destroy <id>")
	}
	req, _ := http.NewRequest(http.MethodDelete, withToken(apiBase(addr)+"/api/desktops/"+rest[0], token), nil)
	resp, err := doAuthedTimeout(req, destroyTimeout)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("destroy failed: %s", resp.Status)
	}
	fmt.Fprintf(os.Stderr, "destroyed %s\n", rest[0])
}

// --- memory checkpoints (live RAM snapshots; qemu backend) ---

func checkpointFlags(args []string, name string) (addr, token string, rest []string) {
	addr = ":7070"
	token = tokenDefault()
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	rest = parseInterspersed(fs, args)
	return addr, token, rest
}

// apiErr reads the daemon's error envelope, falling back to the status. The
// envelope carries the message twice — at the top and inside "error" — and an
// older daemon sent it as a bare string, so both shapes are read.
func apiErr(resp *http.Response) string {
	var e struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.NewDecoder(resp.Body).Decode(&e) == nil {
		if e.Message != "" {
			return e.Message
		}
		var s string
		if json.Unmarshal(e.Error, &s) == nil && s != "" {
			return s
		}
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(e.Error, &inner) == nil && inner.Message != "" {
			return inner.Message
		}
	}
	return resp.Status
}

func cmdCheckpoint(args []string) {
	addr, token, rest := checkpointFlags(args, "checkpoint")
	if len(rest) < 1 || len(rest) > 2 {
		fatal("Usage: warmbox checkpoint <id> [name]")
	}
	req := map[string]string{}
	if len(rest) > 1 {
		req["name"] = rest[1]
	}
	var body io.Reader
	if len(req) > 0 {
		b, _ := json.Marshal(req)
		body = strings.NewReader(string(b))
	}
	resp, err := postAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/checkpoint", token), "application/json", body)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		fatal("checkpoint failed: %s", apiErr(resp))
	}
	var out struct {
		Name         string `json:"name"`
		Size         int64  `json:"size"`
		CheckpointMs int64  `json:"checkpoint_ms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	fmt.Fprintf(os.Stderr, "checkpointed %s as %q (%d bytes in %dms, still running)\n",
		rest[0], out.Name, out.Size, out.CheckpointMs)
}

func cmdCheckpoints(args []string) {
	addr, token, rest := checkpointFlags(args, "checkpoints")
	if len(rest) < 1 {
		fatal("Usage: warmbox checkpoints <id> | warmbox checkpoints rm <id> <name>")
	}
	if rest[0] == "rm" {
		if len(rest) != 3 {
			fatal("Usage: warmbox checkpoints rm <id> <name>")
		}
		req, _ := http.NewRequest(http.MethodDelete, withToken(apiBase(addr)+"/api/desktops/"+rest[1]+"/checkpoints/"+rest[2], token), nil)
		resp, err := doAuthed(req)
		if err != nil {
			fatal("Error: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fatal("delete failed: %s", apiErr(resp))
		}
		fmt.Fprintf(os.Stderr, "deleted checkpoint %q of %s\n", rest[2], rest[1])
		return
	}
	if len(rest) != 1 {
		fatal("Usage: warmbox checkpoints <id> | warmbox checkpoints rm <id> <name>")
	}
	resp, err := getAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/checkpoints", token))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("list failed: %s", apiErr(resp))
	}
	var out struct {
		Checkpoints []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Created string `json:"created"`
			Image   string `json:"image"`
		} `json:"checkpoints"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fatal("Error decoding response: %v", err)
	}
	if len(out.Checkpoints) == 0 {
		fmt.Fprintf(os.Stderr, "%s has no checkpoints\n", rest[0])
		return
	}
	for _, c := range out.Checkpoints {
		fmt.Fprintf(os.Stdout, "%s  %d bytes  %s  %s\n", c.Name, c.Size, c.Created, c.Image)
	}
}

func cmdRestore(args []string) {
	addr, token, rest := checkpointFlags(args, "restore")
	if len(rest) < 1 || len(rest) > 2 {
		fatal("Usage: warmbox restore <id> [name]  (no name: most recent checkpoint)")
	}
	req := map[string]string{}
	if len(rest) > 1 {
		req["name"] = rest[1]
	}
	var body io.Reader
	if len(req) > 0 {
		b, _ := json.Marshal(req)
		body = strings.NewReader(string(b))
	}
	resp, err := postAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/restore", token), "application/json", body)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("restore failed: %s", apiErr(resp))
	}
	var out struct {
		RestoreMs int64 `json:"restore_ms"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	fmt.Fprintf(os.Stderr, "restored %s in %dms (same desktop, guest uptime continues)\n", rest[0], out.RestoreMs)
}

func cmdHibernate(args []string) {
	addr, token, rest := checkpointFlags(args, "hibernate")
	if len(rest) != 1 {
		fatal("Usage: warmbox hibernate <id>")
	}
	resp, err := postAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/hibernate", token), "", nil)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("hibernate failed: %s", apiErr(resp))
	}
	fmt.Fprintf(os.Stderr, "hibernated %s (no RAM, no CPU — wake it with: warmbox wake %s)\n", rest[0], rest[0])
}

func cmdWake(args []string) {
	addr, token, rest := checkpointFlags(args, "wake")
	if len(rest) != 1 {
		fatal("Usage: warmbox wake <id>")
	}
	resp, err := postAuthed(withToken(apiBase(addr)+"/api/desktops/"+rest[0]+"/wake", token), "", nil)
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal("wake failed: %s", apiErr(resp))
	}
	var out struct {
		RestoreMs int64 `json:"restore_ms"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	fmt.Fprintf(os.Stderr, "woke %s in %dms\n", rest[0], out.RestoreMs)
}

// --- connect: an interactive shell inside a desktop ---
//
// The guest agent runs a shell with its stdin held open (a session) and
// streams everything it prints as Server-Sent Events. Connect wires those to
// this terminal. With a terminal on this side and a new enough image on the
// other, the session gets a real pseudoterminal: raw mode, cursor addressing,
// job control, resize — opencode, vim and friends work. Otherwise (piped
// input, or an image predating pty support) it falls back to line mode:
// type a line, see its output. Ctrl-D or `exit` leaves cleanly either way.
func cmdConnect(args []string) {
	addr := ":7070"
	token := tokenDefault()
	shell := "/bin/sh"
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	fs.StringVar(&shell, "shell", shell, "shell to run inside the desktop")
	rest := parseInterspersed(fs, args)
	if len(rest) != 1 {
		fatal("Usage: warmbox connect <id>")
	}
	id := rest[0]
	base := withToken(apiBase(addr)+"/api/desktops/"+id+"/sessions", token)
	interactive := term.IsTerminal(int(os.Stdin.Fd()))

	// 1. Start the session, asking for a terminal when we have one to offer.
	createReq := map[string]any{"shell": shell}
	if interactive {
		cols, rows := terminalSize(int(os.Stdin.Fd()))
		termEnv := os.Getenv("TERM")
		if termEnv == "" {
			termEnv = "xterm-256color"
		}
		createReq["pty"] = true
		createReq["cols"] = cols
		createReq["rows"] = rows
		createReq["env"] = map[string]string{"TERM": termEnv}
	}
	createBody, _ := json.Marshal(createReq)
	resp, err := postAuthed(base, "application/json", strings.NewReader(string(createBody)))
	if err != nil {
		fatal("Error: %v", err)
	}
	var created struct {
		ID  string `json:"id"`
		Pty bool   `json:"pty"`
	}
	if resp.StatusCode != http.StatusCreated {
		msg := apiErr(resp)
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			fatal("no such desktop %q", id)
		case http.StatusConflict:
			fatal("%s (try: warmbox wake %s)", msg, id)
		case http.StatusServiceUnavailable:
			fatal("%s (the desktop may still be booting)", msg)
		default:
			fatal("connect failed: %s", msg)
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.ID == "" {
		resp.Body.Close()
		fatal("daemon returned no session (status %s)", resp.Status)
	}
	resp.Body.Close()
	sid := created.ID
	sessURL := base + "/" + sid

	// From here on every exit path kills the guest shell, so a Ctrl-C does
	// not orphan a shell holding the session open. (sessURL already carries
	// ?token= via withToken, so DELETE needs no extra auth work.)
	cleanup := func() {
		req, _ := http.NewRequest(http.MethodDelete, sessURL, nil)
		if resp, err := doAuthedTimeout(req, cleanupTimeout); err == nil {
			resp.Body.Close()
		}
	}

	if interactive && created.Pty {
		connectRaw(id, sessURL, token, cleanup)
		return
	}
	if interactive {
		fmt.Fprintln(os.Stderr, "guest agent is too old for terminal mode (rebuild the image) — line mode")
	}
	connectLine(id, sessURL, token, interactive, cleanup)
}

// connectLine is the fallback when either side has no terminal: stdin lines
// go in, output comes out. The guest appends the newline, so whole lines.
func connectLine(id, sessURL, token string, interactive bool, cleanup func()) {
	if interactive {
		fmt.Fprintf(os.Stderr, "connected to %s — Ctrl-D or `exit` to leave\n", id)
	}

	// Stream output in the background until the shell exits.
	done := make(chan int, 1) // shell exit code, once
	go func() {
		code := streamSession(sessURL+"/output", id)
		done <- code
	}()

	// Feed stdin lines to the shell. Ctrl-C kills the session and exits
	// (there is no foreground process group to interrupt into).
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sig
		fmt.Fprintln(os.Stderr)
		cleanup()
		os.Exit(130)
	}()

	reader := bufio.NewReader(os.Stdin)
	prompt := id + "$ "
	// stdinResult carries one line (or read error) from the reader goroutine.
	// The reader runs detached because stdin can outlive the shell: once the
	// user types `exit`, done fires while a Read is still blocked, and the
	// loop must notice without waiting for another keystroke.
	type stdinResult struct {
		line string
		err  error
	}
	inch := make(chan stdinResult)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				inch <- stdinResult{line: line}
			}
			if err != nil {
				inch <- stdinResult{err: err}
				return
			}
		}
	}()
	if interactive {
		fmt.Fprint(os.Stdout, prompt)
	}
	eofSent := false
	for {
		select {
		case r := <-inch:
			if r.line != "" {
				if perr := postSessionInput(sessURL+"/input", token, r.line); perr != nil {
					fmt.Fprintf(os.Stderr, "\nsession gone: %v\n", perr)
					cleanup()
					os.Exit(1)
				}
				if interactive {
					fmt.Fprint(os.Stdout, prompt)
				}
			}
			if r.err != nil && !eofSent { // EOF: leave cleanly
				eofSent = true
				postSessionInput(sessURL+"/input", token, "exit\n")
			}
		case code := <-done: // the shell exited on its own (typed `exit`)
			if code != 0 {
				fmt.Fprintf(os.Stderr, "session ended (exit %d)\n", code)
			}
			return
		}
	}
}

// connectRaw is the full terminal: the local tty goes raw, bytes flow both
// ways untouched, and window changes propagate. Ctrl-C arrives as 0x03 and
// the guest's line discipline turns it into SIGINT for whatever runs there —
// exactly like ssh. Terminal state is always restored, including on signals
// (os.Exit skips defers, so the signal path restores explicitly).
func connectRaw(id, sessURL, token string, cleanup func()) {
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "raw terminal failed (%v) — line mode\n", err)
		connectLine(id, sessURL, token, true, cleanup)
		return
	}
	restore := func() {
		_ = term.Restore(fd, oldState)
	}
	fmt.Fprintf(os.Stderr, "connected to %s — Ctrl-D or `exit` to leave\n", id)

	// Stream output in the background until the shell exits.
	done := make(chan int, 1) // shell exit code, once
	go func() {
		code := streamSession(sessURL+"/output", id)
		done <- code
	}()

	// Signals: terminal size changes propagate; everything else restores the
	// tty, kills the session and exits.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGWINCH, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for s := range sig {
			if s == syscall.SIGWINCH {
				cols, rows := terminalSize(fd)
				_ = postSessionResize(sessURL+"/resize", token, cols, rows)
				continue
			}
			fmt.Fprintln(os.Stderr)
			restore()
			cleanup()
			os.Exit(130)
		}
	}()

	// Forward keystrokes as they arrive (small reads, no line buffering).
	// The reader runs detached, like line mode: once the shell exits, done
	// fires while a Read is still blocked, and the loop must notice.
	type stdinChunk struct {
		buf []byte
		err error
	}
	inch := make(chan stdinChunk)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				inch <- stdinChunk{buf: cp}
			}
			if err != nil {
				inch <- stdinChunk{err: err}
				return
			}
		}
	}()
	eofSent := false
	for {
		select {
		case c := <-inch:
			if len(c.buf) > 0 {
				if perr := postSessionInput(sessURL+"/input", token, string(c.buf)); perr != nil {
					fmt.Fprintf(os.Stderr, "\nsession gone: %v\n", perr)
					restore()
					cleanup()
					os.Exit(1)
				}
			}
			if c.err != nil && !eofSent { // EOF (Ctrl-D): ask the shell to exit
				eofSent = true
				postSessionInput(sessURL+"/input", token, "exit\n")
			}
		case code := <-done: // the shell exited on its own
			restore()
			if code != 0 {
				fmt.Fprintf(os.Stderr, "session ended (exit %d)\n", code)
			}
			return
		}
	}
}

// terminalSize reads the tty dimensions, falling back to 80x24 when the fd
// is not a terminal or the ioctl fails (piped, CI, odd terminals).
func terminalSize(fd int) (cols, rows int) {
	cols, rows = 80, 24
	if ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); err == nil && ws != nil {
		if ws.Col > 0 && ws.Row > 0 {
			cols, rows = int(ws.Col), int(ws.Row)
		}
	}
	return cols, rows
}

// postSessionResize tells a terminal session its new size (the guest kernel
// raises SIGWINCH to the foreground process group itself).
func postSessionResize(url, token string, cols, rows int) error {
	body, _ := json.Marshal(map[string]int{"cols": cols, "rows": rows})
	resp, err := postAuthed(withToken(url, token), "application/json", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", apiErr(resp))
	}
	return nil
}

// postSessionInput sends raw bytes to a session's stdin. Unlike the agent's
// /runs stdin endpoint this one adds a trailing newline, but connect already
// reads whole lines, so sending them as-is is correct either way.
func postSessionInput(url, token, line string) error {
	resp, err := postAuthed(withToken(url, token), "application/octet-stream", strings.NewReader(line))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", apiErr(resp))
	}
	return nil
}

// streamIdleTimeout bounds wire silence: the server sends a keepalive
// comment every 15s, so 45s with no bytes at all means the connection is
// dead (half-open sockets otherwise hang forever with no error).
const streamIdleTimeout = 45 * time.Second

// maxStreamRetries bounds reconnection: about half a minute of outage is
// tolerated, then the user gets an answer instead of an eternal hang.
const maxStreamRetries = 5

// streamSession reads the session's SSE output until the server ends it with
// an exit event. A stalled or broken connection is re-opened from the last
// confirmed byte offset (the server supports ?from=), so a network flap
// prints "resuming…" and continues instead of freezing forever.
func streamSession(url, _ string) int {
	var offset int64
	backoff := time.Second
	for fails := 0; ; fails++ {
		code, consumed, gone, err := openStream(url, offset)
		offset += consumed
		if err == nil {
			return code // clean exit event
		}
		if gone {
			fmt.Fprintf(os.Stderr, "\nsession is gone (the desktop or its shell ended)\n")
			return -1
		}
		if fails >= maxStreamRetries {
			fmt.Fprintf(os.Stderr, "\nconnection to the desktop lost (%v)\n", err)
			return -1
		}
		fmt.Fprintf(os.Stderr, "\nconnection stalled, resuming…\n")
		time.Sleep(backoff)
		backoff *= 2
	}
}

// openStream reads one stream lifetime: clean exit event (err nil), a gone
// session/desktop (gone true, don't retry), or a broken connection (retry).
func openStream(rawURL string, offset int64) (code int, consumed int64, gone bool, err error) {
	u := rawURL
	if offset > 0 {
		// The URL already carries ?token= when a token is in play; extend
		// its query rather than appending a second one.
		parsed, perr := url.Parse(u)
		if perr != nil {
			return -1, 0, false, perr
		}
		q := parsed.Query()
		q.Set("from", strconv.FormatInt(offset, 10))
		parsed.RawQuery = q.Encode()
		u = parsed.String()
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return -1, 0, false, err
	}
	resp, err := doAuthedTimeout(req, 0) // the stream lives as long as the session
	if err != nil {
		return -1, 0, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return -1, 0, true, fmt.Errorf("%s", apiErr(resp))
	}
	if resp.StatusCode != http.StatusOK {
		return -1, 0, false, fmt.Errorf("%s", apiErr(resp))
	}
	// A break here is always retryable: if the session is actually gone, the
	// re-opened stream 404s and reports it as such.
	code, consumed, streamErr := readSSEStream(resp.Body, os.Stdout, streamIdleTimeout)
	return code, consumed, false, streamErr
}

// readSSEStream copies a session's SSE output to out until the server ends it
// with an exit event. Comment events (: ping keepalives) are ignored per the
// SSE spec. Returns the shell's exit code and the bytes consumed (the ?from=
// offset for resuming), or a non-nil error when the stream broke first —
// including idleness past idleTimeout with no bytes at all, which is how a
// half-open socket (no RST, no error, no data, forever) is detected.
func readSSEStream(r io.ReadCloser, out io.Writer, idle time.Duration) (code int, consumed int64, err error) {
	// Event lines can be megabytes (the buffer holds up to 4 MiB of
	// scrollback), so ReadBytes, not a capped Scanner.
	reader := bufio.NewReader(r)
	defer r.Close()
	// Lines arrive on lines; the watchdog fires when the wire goes quiet.
	// The reader goroutine exits with the function (done closes) so a timed
	// out stream does not leak it behind a blocked channel send.
	type lineRes struct {
		line []byte
		err  error
	}
	lines := make(chan lineRes, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			line, err := reader.ReadBytes('\n')
			select {
			case lines <- lineRes{line, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var data []string
	flush := func() int {
		if len(data) == 0 {
			return -1 // keep going; blank line with no event
		}
		var ev struct {
			Out  string `json:"out"`
			Exit *struct {
				Exit int `json:"exit"`
			} `json:"exit"`
		}
		joined := strings.Join(data, "\n")
		data = nil
		if err := json.Unmarshal([]byte(joined), &ev); err != nil {
			return -1 // a malformed event is not worth dying over
		}
		if ev.Out != "" {
			fmt.Fprint(out, ev.Out)
			consumed += int64(len(ev.Out))
		}
		if ev.Exit != nil {
			return ev.Exit.Exit
		}
		return -1
	}
	idleTimer := time.NewTimer(idle)
	defer idleTimer.Stop()
	// pingSeen arms the idle timer: only streams from agents that emit
	// keepalive comments (new images) are ever declared dead by silence.
	// Older agents stay silent when idle, and churning reconnects there
	// would spam and leak a server-side stream handler per cycle — so
	// without a single observed ping, wait unbounded as before.
	pingSeen := false
	for {
		var timeoutCh <-chan time.Time
		if pingSeen {
			timeoutCh = idleTimer.C
		}
		select {
		case res := <-lines:
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(idle)
			s := strings.TrimRight(string(res.line), "\r\n")
			if strings.HasPrefix(s, ":") {
				pingSeen = true
			} else if strings.HasPrefix(s, "data:") {
				v := s[len("data:"):]
				data = append(data, strings.TrimPrefix(v, " "))
			} else if s == "" {
				if code := flush(); code >= 0 {
					return code, consumed, nil
				}
			}
			if res.err != nil { // EOF or broken pipe
				if code := flush(); code >= 0 {
					return code, consumed, nil
				}
				return -1, consumed, fmt.Errorf("stream ended without an exit event")
			}
		case <-timeoutCh:
			return -1, consumed, fmt.Errorf("no output for %s (connection may be dead)", idle)
		}
	}
}

// --- ssh: real SSH into a desktop ---
//
// The guest runs dropbear (key-only root on 22); QEMU forwards a host port to
// it, vfkit dials the guest IP directly, and the daemon reports the dial
// address as the desktop's "ssh" field. This command keeps its own ed25519
// keypair, provisions the public half into /root/.ssh/authorized_keys over
// the agent file API on first use, pins the guest host key per desktop id in
// its own known_hosts (host keys rotate every boot, so TOFU scoped to
// warmbox instead of the system file), and execs ssh so the terminal and
// signals behave natively — Ctrl-C, job control, scp-style use, all of it.
func cmdSSH(args []string) {
	addr := ":7070"
	token := tokenDefault()
	fs := flag.NewFlagSet("ssh", flag.ExitOnError)
	fs.StringVar(&addr, "addr", addr, "daemon API address")
	fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
	rest := parseInterspersed(fs, args)
	if len(rest) < 1 {
		fatal("Usage: warmbox ssh <id> [-- command...]")
	}
	id, remote := rest[0], rest[1:]

	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		fatal("ssh not found: install OpenSSH to use `warmbox ssh`")
	}
	keyPath, err := sshClientKey()
	if err != nil {
		fatal("Error: %v", err)
	}

	var info struct {
		State string `json:"state"`
		SSH   string `json:"ssh"`
	}
	resp, err := getAuthed(withToken(apiBase(addr)+"/api/desktops/"+id, token))
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			fatal("Error decoding response: %v", err)
		}
	case http.StatusNotFound:
		fatal("no such desktop %q", id)
	case http.StatusConflict:
		fatal("%s (try: warmbox wake %s)", apiErr(resp), id)
	default:
		fatal("ssh failed: %s", apiErr(resp))
	}
	if info.SSH == "" {
		fatal("no SSH address for %s: the desktop may still be booting, or daemon and image predate sshd support", id)
	}
	host, port, err := net.SplitHostPort(info.SSH)
	if err != nil {
		fatal("bad SSH address %q: %v", info.SSH, err)
	}
	if err := provisionSSHKey(addr, token, id, keyPath); err != nil {
		fatal("Error: %v", err)
	}
	if warmboxDir() == "" {
		fatal("cannot find a home directory for known_hosts")
	}
	knownHosts := filepath.Join(warmboxDir(), "known_hosts")
	sshArgs := buildSSHArgs(sshBin, keyPath, knownHosts, id, host, port, remote)
	if err := execSSH(sshBin, sshArgs); err != nil {
		fatal("Error: %v", err)
	}
}

// buildSSHArgs assembles the ssh invocation: its own key, its own
// known_hosts (never the user's), the VM id as HostKeyAlias so per-boot key
// rotation lands on per-desktop entries instead of scary-changed warnings,
// batch mode so a rejected key fails instead of hanging on a password prompt
// dropbear would never answer (passwords are disabled in the guest).
func buildSSHArgs(sshBin, keyPath, knownHosts, id, host, port string, remote []string) []string {
	args := []string{sshBin,
		"-i", keyPath,
		"-p", port,
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "HostKeyAlias=" + id,
		"root@" + host,
	}
	return append(args, remote...)
}

// execSSH replaces the CLI with ssh so the terminal, job control and signals
// behave exactly like a native ssh session.
func execSSH(sshBin string, args []string) error {
	if runtime.GOOS == "windows" {
		cmd := exec.Command(sshBin, args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	return syscall.Exec(sshBin, args, os.Environ())
}

// sshClientKey returns the CLI's managed keypair path, creating it (ed25519,
// no passphrase) on first use. It belongs to warmbox, not the user: never the
// user's own keys, never ssh-agent negotiation surprises.
func sshClientKey() (string, error) {
	dir := warmboxDir()
	if dir == "" {
		return "", fmt.Errorf("cannot find a home directory for the client key")
	}
	path := filepath.Join(dir, "ssh_client_key")
	if _, err := os.Stat(path + ".pub"); err == nil {
		return path, nil
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		return "", fmt.Errorf("ssh-keygen not found: install OpenSSH to use `warmbox ssh`")
	}
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-C", "warmbox", "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ssh-keygen: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return path, nil
}

// provisionSSHKey ensures the CLI's public key is in the guest's root
// authorized_keys (read-modify-write over the agent file API; agent PUT
// creates parents and writes root-owned, which satisfies dropbear's
// permission checks). Idempotent: a key already present is left alone.
func provisionSSHKey(addr, token, id, keyPath string) error {
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return err
	}
	pubKey := strings.TrimSpace(string(pub))
	const authKeys = "/root/.ssh/authorized_keys"
	existing, err := sshFileGet(addr, token, id, authKeys)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(existing, "\n") {
		if strings.TrimSpace(line) == pubKey {
			return nil
		}
	}
	merged := mergeAuthorizedKeys(existing, pubKey)
	return sshFilePut(addr, token, id, authKeys, merged)
}

// mergeAuthorizedKeys appends a key unless already present (exact line
// match). Kept pure for testing; the guest round-trip is covered by the
// agent's own file tests.
func mergeAuthorizedKeys(existing, pubKey string) string {
	for _, line := range strings.Split(existing, "\n") {
		if strings.TrimSpace(line) == pubKey {
			return existing
		}
	}
	if existing == "" || strings.HasSuffix(existing, "\n") {
		return existing + pubKey + "\n"
	}
	return existing + "\n" + pubKey + "\n"
}

func sshFileGet(addr, token, id, path string) (string, error) {
	resp, err := getAuthed(withToken(apiBase(addr)+"/api/desktops/"+id+"/file?path="+url.QueryEscape(path), token))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil // no authorized_keys yet: first provisioning
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s", apiErr(resp))
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func sshFilePut(addr, token, id, path, content string) error {
	resp, err := putAuthed(withToken(apiBase(addr)+"/api/desktops/"+id+"/file?path="+url.QueryEscape(path), token),
		"application/octet-stream", strings.NewReader(content))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", apiErr(resp))
	}
	return nil
}

// --- volumes ---

func volumeUsage() {
	fmt.Fprint(os.Stderr, `warmbox volume — portable, cloud-backed disks

Usage:
  warmbox volume create <name> [--size 8G] [--from <name>]
  warmbox volume list
  warmbox volume clone <name> <new>
  warmbox volume rm <name>
  warmbox volume gc [--dry-run]   delete chunks no volume or snapshot uses
`)
}

// parseInterspersed parses flags that may appear after positional arguments.
// The stdlib flag package stops at the first non-flag, so this re-parses the
// remainder and returns positional arguments in order.
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		// A bare -- ends flag parsing: everything after it is positional,
		// verbatim (`warmbox ssh <id> -- ls -la` must not choke on -la).
		if len(args) > 0 && args[0] == "--" {
			return append(positional, args[1:]...)
		}
		_ = fs.Parse(args)
		rest := fs.Args()
		if len(rest) == 0 {
			return positional
		}
		if len(rest[0]) > 1 && strings.HasPrefix(rest[0], "-") {
			args = rest
			continue
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// cmdCloud reads and writes the cloud settings (S3/R2) that back volumes.
func cmdCloud(args []string) {
	orDash := func(s string) string {
		if s == "" {
			return "(not set)"
		}
		return s
	}
	mask := func(s string) string {
		if s == "" {
			return "(not set)"
		}
		if len(s) <= 4 {
			return "****"
		}
		return s[:4] + strings.Repeat("*", 8)
	}

	if len(args) < 1 {
		cloudUsage()
		os.Exit(1)
	}
	switch args[0] {
	case "set":
		fs := flag.NewFlagSet("cloud set", flag.ExitOnError)
		bucket := fs.String("bucket", "", "bucket name (required)")
		endpoint := fs.String("endpoint", "", "S3 endpoint URL")
		provider := fs.String("provider", "Cloudflare", "rclone s3 provider")
		region := fs.String("region", "", "region")
		access := fs.String("access-key", "", "access key id")
		secret := fs.String("secret-key", "", "secret access key")
		_ = fs.Parse(args[1:])
		if *bucket == "" {
			cloudUsage()
			os.Exit(1)
		}
		// Keep whatever is already stored (e.g. an encryption key) unless a
		// flag overrides it.
		cfg, _ := config.LoadGlobal()
		if cfg == nil {
			cfg = &config.RemoteConfig{}
		}
		cfg.Provider = *provider
		cfg.Endpoint = *endpoint
		cfg.Region = *region
		cfg.AccessKey = *access
		cfg.SecretKey = *secret
		cfg.DefaultBucket = *bucket
		if err := config.SaveGlobal(cfg); err != nil {
			fatal("Error: %v", err)
		}
		p, _ := config.GlobalPath()
		fmt.Fprintf(os.Stderr, "warmbox: cloud settings saved to %s\n", p)
		fmt.Fprintln(os.Stderr, "  restart the daemon to pick them up:  warmbox service restart")

	case "show":
		fs := flag.NewFlagSet("cloud show", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		cfg, err := config.LoadGlobal()
		if err != nil {
			fatal("Error: %v", err)
		}
		p, _ := config.GlobalPath()
		if !cfg.Configured() {
			fmt.Fprintf(os.Stderr, "no cloud remote configured (%s)\n", p)
			fmt.Fprintln(os.Stderr, "  volumes are stored locally; set one with:  warmbox cloud set --bucket <name>")
			return
		}
		fmt.Printf("config:   %s\n", p)
		fmt.Printf("provider: %s\n", orDash(cfg.Provider))
		fmt.Printf("bucket:   %s\n", cfg.DefaultBucket)
		fmt.Printf("endpoint: %s\n", orDash(cfg.Endpoint))
		fmt.Printf("region:   %s\n", orDash(cfg.Region))
		fmt.Printf("key:      %s\n", mask(cfg.AccessKey))
		fmt.Printf("secret:   %s\n", mask(cfg.SecretKey))

	case "clear":
		fs := flag.NewFlagSet("cloud clear", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if err := config.Clear(); err != nil {
			fatal("Error: %v", err)
		}
		fmt.Fprintln(os.Stderr, "warmbox: cloud settings cleared; volumes fall back to local storage")
		fmt.Fprintln(os.Stderr, "  restart the daemon:  warmbox service restart")

	default:
		cloudUsage()
		os.Exit(1)
	}
}

func cloudUsage() {
	fmt.Fprint(os.Stderr, `Manage the cloud remote that stores volume bytes (S3 or Cloudflare R2).

Usage:
  warmbox cloud set --bucket <name> [--endpoint <url>] [--access-key <k>] [--secret-key <s>]
  warmbox cloud show      Show where volume bytes are stored
  warmbox cloud clear     Forget the settings and fall back to local storage

Example (Cloudflare R2):
  warmbox cloud set --endpoint https://<account>.r2.cloudflarestorage.com \
      --access-key <id> --secret-key <secret> --bucket warmbox
`)
}

func cmdVolume(args []string) {
	if len(args) < 1 {
		volumeUsage()
		os.Exit(1)
	}
	addr := ":7070"
	token := tokenDefault()

	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("volume create", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		size := fs.String("size", "", "volume size, e.g. 8G (default: base image size)")
		from := fs.String("from", "", "clone from an existing volume")
		fromSnap := fs.String("from-snapshot", "", "create from a snapshot id")
		rest := parseInterspersed(fs, args[1:])
		if len(rest) < 1 {
			fatal("Usage: warmbox volume create <name> [--size 8G] [--from <name>] [--from-snapshot <id>]")
		}
		payload, _ := json.Marshal(map[string]string{"name": rest[0], "size": *size, "from": *from, "from_snapshot": *fromSnap})
		resp, err := postAuthed(withToken(apiBase(addr)+"/api/volumes", token),
			"application/json", strings.NewReader(string(payload)))
		doVolume(resp, err)

	case "list":
		fs := flag.NewFlagSet("volume list", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		_ = fs.Parse(args[1:])
		resp, err := getAuthed(withToken(apiBase(addr)+"/api/volumes", token))
		if err != nil {
			fatal("Error: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			Volumes []struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
				From string `json:"from"`
			} `json:"volumes"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			fatal("Error decoding response: %v", err)
		}
		if len(out.Volumes) == 0 {
			fmt.Fprintln(os.Stderr, "(no volumes)")
			return
		}
		for _, v := range out.Volumes {
			fmt.Printf("%-20s %6s  %s\n", v.Name, humanSize(v.Size), v.From)
		}

	case "clone":
		fs := flag.NewFlagSet("volume clone", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		rest := parseInterspersed(fs, args[1:])
		if len(rest) < 2 {
			fatal("Usage: warmbox volume clone <name> <new>")
		}
		payload, _ := json.Marshal(map[string]string{"name": rest[1]})
		resp, err := postAuthed(withToken(apiBase(addr)+"/api/volumes/"+rest[0]+"/clone", token),
			"application/json", strings.NewReader(string(payload)))
		doVolume(resp, err)

	case "rm":
		fs := flag.NewFlagSet("volume rm", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		rest := parseInterspersed(fs, args[1:])
		if len(rest) < 1 {
			fatal("Usage: warmbox volume rm <name>")
		}
		req, _ := http.NewRequest(http.MethodDelete, withToken(apiBase(addr)+"/api/volumes/"+rest[0], token), nil)
		resp, err := doAuthed(req)
		doVolume(resp, err)

	case "gc":
		fs := flag.NewFlagSet("volume gc", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		dry := fs.Bool("dry-run", false, "list orphaned chunks without deleting them")
		_ = fs.Parse(args[1:])
		payload, _ := json.Marshal(map[string]bool{"dry_run": *dry})
		resp, err := postAuthed(withToken(apiBase(addr)+"/api/volumes/gc", token),
			"application/json", strings.NewReader(string(payload)))
		doVolume(resp, err)

	default:
		volumeUsage()
		os.Exit(1)
	}
}

func doVolume(resp *http.Response, err error) {
	if err != nil {
		fatal("Error: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		fatal("volume request failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	fmt.Fprintf(os.Stderr, "%s\n", resp.Status)
	if s := strings.TrimSpace(string(body)); s != "" {
		fmt.Println(s)
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%dT", n>>40)
	case n >= 1<<30:
		return fmt.Sprintf("%dG", n>>30)
	case n >= 1<<20:
		return fmt.Sprintf("%dM", n>>20)
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func snapshotUsage() {
	fmt.Fprint(os.Stderr, `warmbox snapshot — frozen volume manifests

Usage:
  warmbox snapshot create <volume> [--name <id>]
  warmbox snapshot list
  warmbox snapshot rm <id>
`)
}

func cmdSnapshot(args []string) {
	if len(args) < 1 {
		snapshotUsage()
		os.Exit(1)
	}
	addr := ":7070"
	token := tokenDefault()

	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("snapshot create", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		name := fs.String("name", "", "snapshot id (default: random)")
		rest := parseInterspersed(fs, args[1:])
		if len(rest) < 1 {
			fatal("Usage: warmbox snapshot create <volume> [--name <id>]")
		}
		payload, _ := json.Marshal(map[string]string{"volume": rest[0], "name": *name})
		resp, err := postAuthed(withToken(apiBase(addr)+"/api/snapshots", token),
			"application/json", strings.NewReader(string(payload)))
		doVolume(resp, err)

	case "list":
		fs := flag.NewFlagSet("snapshot list", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		_ = fs.Parse(args[1:])
		resp, err := getAuthed(withToken(apiBase(addr)+"/api/snapshots", token))
		if err != nil {
			fatal("Error: %v", err)
		}
		defer resp.Body.Close()
		var out struct {
			Snapshots []struct {
				ID      string `json:"id"`
				Volume  string `json:"volume"`
				Size    int64  `json:"size"`
				Created string `json:"created_at"`
			} `json:"snapshots"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			fatal("Error decoding response: %v", err)
		}
		if len(out.Snapshots) == 0 {
			fmt.Fprintln(os.Stderr, "(no snapshots)")
			return
		}
		for _, s := range out.Snapshots {
			fmt.Printf("%-14s %-16s %6s  %s\n", s.ID, s.Volume, humanSize(s.Size), s.Created)
		}

	case "rm":
		fs := flag.NewFlagSet("snapshot rm", flag.ExitOnError)
		fs.StringVar(&addr, "addr", addr, "daemon API address")
		fs.StringVar(&token, "token", token, "user API token (or `warmbox login` first)")
		rest := parseInterspersed(fs, args[1:])
		if len(rest) < 1 {
			fatal("Usage: warmbox snapshot rm <id>")
		}
		req, _ := http.NewRequest(http.MethodDelete, withToken(apiBase(addr)+"/api/snapshots/"+rest[0], token), nil)
		resp, err := doAuthed(req)
		doVolume(resp, err)

	default:
		snapshotUsage()
		os.Exit(1)
	}
}

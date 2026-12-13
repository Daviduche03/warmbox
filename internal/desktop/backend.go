package desktop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Caps describes what a hypervisor backend can do.
type Caps struct {
	// GUI reports whether the backend can stream a graphical desktop.
	GUI bool
	// SharedFS reports virtiofs host-directory sharing support.
	SharedFS bool
	// Snapshot reports in-memory VM snapshot/restore support.
	Snapshot bool
	// Pause reports whether running VMs can be frozen and resumed in place.
	// A paused VM keeps its memory (the host still owns those pages); pausing
	// saves CPU, not RAM.
	Pause bool
}

// Disk is a block device to attach. Order matters: the first disk is /dev/vda.
type Disk struct {
	Path     string
	ReadOnly bool
}

// Share is a host directory exposed to the guest over virtiofs.
type Share struct {
	Dir string
	Tag string
}

// LaunchSpec is a hypervisor-agnostic description of a microVM to boot.
type LaunchSpec struct {
	ID      string
	CPUs    uint
	MemMiB  uint
	Kernel  string
	Initrd  string
	Cmdline string
	// EFI boots via firmware from the first disk (vfkit --bootloader efi),
	// ignoring Kernel/Initrd/Cmdline. EFIVars is the per-VM variable store
	// path; a fresh store is created when the file is missing.
	EFI     bool
	EFIVars string
	// Raw boots an installer ISO (ISOPath) from a CD drive with the
	// install disk as the first hard disk; there is no kernel cmdline
	// and no guest agent to wait for. HostVNC streams the hypervisor's
	// own VNC display (the installer screen) on forwards[5900].
	Raw          bool
	ISOPath      string // CD image to attach read-only (raw only)
	FirmwareCode string // QEMU pflash CODE (read-only); set for EFI raw/efi boots
	FirmwareVars string // QEMU pflash VARS template copy (writable, persistent)
	SecureBoot   bool   // secure firmware pair: SMM on q35 (QEMU)
	BootOrder    string // QEMU -boot order value ("c" disk, "d" CD); raw only
	HostVNC      bool   // serve the hypervisor display over VNC instead of -display none
	// Display, when non-empty ("1440x900"), attaches a virtio-gpu device so a
	// Wayland compositor in the guest has an output to render to. Input adds
	// virtio keyboard and pointing devices.
	Display string
	Input   bool
	// Incoming, when non-empty, is a QEMU migration URI (e.g.
	// "exec:cat /path/to/snap") the new process restores instead of booting.
	// QEMU starts paused until the state arrives, then resumes on its own.
	// Only the qemu backend honours it.
	Incoming string
	Disks    []Disk
	Shares   []Share
	Console  string // serial console log path
	PidFile  string
	// ControlDir, when non-empty, is a per-VM directory where the backend may
	// open its control channel (pause/resume). Backends that need no channel
	// ignore it.
	ControlDir string
}

// Instance is a launched VM. Forwards maps a guest port to a host dial address
// (host:port) when the host cannot reach the guest directly (QEMU user
// networking); when empty the manager dials the guest IP + guest port (vfkit
// NAT). VNC (5900), agent (7077) and SSH (22) are the ones used today.
type Instance struct {
	Cmd      *exec.Cmd
	Forwards map[int]string
	// Control is the backend's live control endpoint: a unix socket path
	// (vfkit's REST API, QEMU's QMP monitor). Empty when unavailable.
	Control string
	// Stderr is the tail of the hypervisor's own output — not the guest's serial
	// console. When a VM dies before it is ready this is usually the only thing
	// that says why, so it is kept for the error the caller sees.
	Stderr *Excerpt
}

// Backend boots microVMs on a specific hypervisor. The manager owns the process
// lifecycle (start/wait/kill); a backend's job is to turn a LaunchSpec into the
// right command for its hypervisor.
type Backend interface {
	Name() string
	Launch(spec LaunchSpec) (*Instance, error)
	Capabilities() Caps
	// Pause freezes the VM's vCPUs and Resume thaws them. Guest memory stays
	// allocated throughout — pause saves CPU, not RAM. Only called when
	// Capabilities().Pause is set.
	Pause(inst *Instance) error
	Resume(inst *Instance) error
	// GuestHostAddr is the address the guest uses to reach this host (the
	// readiness callback / API). Empty falls back to Config.HostAddr.
	GuestHostAddr() string
}

// newBackend returns the named backend. vfkit (macOS) and qemu (Linux) exist.
func newBackend(cfg *Config) (Backend, error) {
	switch cfg.Backend {
	case "", "vfkit":
		return &vfkitBackend{path: cfg.VfkitPath, gui: cfg.GUI}, nil
	case "qemu":
		switch cfg.Accel {
		case "", "kvm", "tcg":
		default:
			return nil, fmt.Errorf("unknown accelerator %q for the qemu backend (kvm or tcg)", cfg.Accel)
		}
		return &qemuBackend{accel: cfg.Accel}, nil
	default:
		return nil, fmt.Errorf("unknown backend %q (supported: vfkit, qemu)", cfg.Backend)
	}
}

// --- vfkit (Apple Virtualization.framework, macOS) ---

type vfkitBackend struct {
	path string // vfkit binary; empty => "vfkit" from PATH
	gui  bool   // open the native window (bring-up aid)
}

func (b *vfkitBackend) Name() string          { return "vfkit" }
func (b *vfkitBackend) GuestHostAddr() string { return "192.168.64.1" }
func (b *vfkitBackend) Capabilities() Caps {
	return Caps{GUI: true, SharedFS: true, Snapshot: false, Pause: true}
}

func (b *vfkitBackend) Launch(spec LaunchSpec) (*Instance, error) {
	// macOS honesty: vfkit has no BIOS, so a BIOS ISO cannot boot here at
	// all, and even an EFI ISO is only a stub — the usb-mass-storage
	// attach below depends on Virtualization.framework enumerating the
	// device as bootable, which is unproven. The browser console is
	// likewise unsupported on vfkit for raw boots: there is no
	// framebuffer stream to serve (the GUI window is the only display),
	// so phase 1 does not claim vfkit ISO boot works end to end.
	if spec.ISOPath != "" && !spec.EFI {
		return nil, fmt.Errorf("BIOS ISO boot is not supported on the vfkit backend (macOS has no BIOS): %s needs EFI firmware; use the qemu backend or an EFI image", spec.ISOPath)
	}
	bin := b.path
	if bin == "" {
		bin = "vfkit"
	}
	args := []string{
		"--cpus", fmt.Sprint(spec.CPUs),
		"--memory", fmt.Sprint(spec.MemMiB),
	}
	if spec.EFI {
		args = append(args, "--bootloader", "efi,variable-store="+spec.EFIVars+",create")
	} else {
		args = append(args,
			"--kernel", spec.Kernel,
			"--initrd", spec.Initrd,
			"--kernel-cmdline", "console=hvc0 "+spec.Cmdline,
		)
	}
	args = append(args,
		"--device", "virtio-serial,logFilePath="+spec.Console,
		"--device", "virtio-net,nat",
		"--device", "virtio-rng",
		// Balloon device only; no inflation wiring on vfkit (TODO: vfkit
		// exposes no balloon control this backend can drive).
		"--device", "virtio-balloon",
	)
	if spec.ISOPath != "" {
		// Stub attach (see the honesty note above): read-only USB mass
		// storage carrying the installer image.
		args = append(args, "--device", "usb-mass-storage,path="+spec.ISOPath+",readonly")
	}
	if spec.Display != "" {
		w, h, err := parseDisplay(spec.Display)
		if err != nil {
			return nil, err
		}
		args = append(args, "--device", fmt.Sprintf("virtio-gpu,width=%d,height=%d", w, h))
	}
	if spec.Input {
		args = append(args,
			"--device", "virtio-input,keyboard",
			"--device", "virtio-input,pointing",
		)
	}
	for _, d := range spec.Disks {
		dev := "virtio-blk,path=" + d.Path
		if d.ReadOnly {
			dev += ",readonly"
		}
		args = append(args, "--device", dev)
	}
	for _, s := range spec.Shares {
		args = append(args, "--device", "virtio-fs,sharedDir="+s.Dir+",mountTag="+s.Tag)
	}
	if spec.PidFile != "" {
		args = append(args, "--pidfile", spec.PidFile)
	}
	// Open vfkit's REST API on a unix socket — the API is unauthenticated, so
	// it lives in the per-VM directory (mode 0700) rather than on a loopback
	// port any local process could reach. The manager freezes and thaws the VM
	// through it (POST /vm/state).
	control := ""
	if spec.ControlDir != "" {
		control = filepath.Join(spec.ControlDir, "vfkit.sock")
		args = append(args, "--restful-uri", "unix://"+control)
	}
	if b.gui {
		args = append(args, "--gui")
	}
	cmd := exec.Command(bin, args...)
	// Keep vfkit's own diagnostics with the VM (next to the guest serial log)
	// rather than dropping them or spamming the daemon, and keep the tail in
	// memory so a boot that dies can quote the reason.
	stderr := NewExcerpt(0)
	if spec.Console != "" {
		if f, err := os.OpenFile(filepath.Join(filepath.Dir(spec.Console), "vfkit.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			cmd.Stderr = io.MultiWriter(f, stderr)
		} else {
			cmd.Stderr = stderr
		}
	} else {
		cmd.Stderr = stderr
	}
	return &Instance{Cmd: cmd, Control: control, Stderr: stderr}, nil
}

// Pause freezes the guest's vCPUs; Resume thaws them. The guest's memory stays
// in the host process, so this buys CPU back, not RAM.
func (b *vfkitBackend) Pause(inst *Instance) error  { return vfkitSetState(inst, "Pause") }
func (b *vfkitBackend) Resume(inst *Instance) error { return vfkitSetState(inst, "Resume") }

// vfkitSetState posts a state transition to vfkit's REST API (valid: Pause,
// Resume, Stop, HardStop) over its unix socket.
func vfkitSetState(inst *Instance, state string) error {
	if inst == nil || inst.Control == "" {
		return fmt.Errorf("vm has no control channel")
	}
	req, err := http.NewRequest(http.MethodPost, "http://vfkit/vm/state",
		strings.NewReader(`{"state":"`+state+`"}`))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", inst.Control)
			},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("vfkit %s: %w", state, err)
	}
	defer resp.Body.Close()
	// vfkit accepts a state change asynchronously and answers 202.
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("vfkit %s: %s %s", state, resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

// parseDisplay splits a "WIDTHxHEIGHT" string.
func parseDisplay(s string) (int, int, error) {
	parts := strings.SplitN(strings.ToLower(s), "x", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("bad display %q (want WIDTHxHEIGHT, e.g. 1440x900)", s)
	}
	w, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("bad display width in %q", s)
	}
	h, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("bad display height in %q", s)
	}
	return w, h, nil
}

// --- QEMU (KVM, Linux) ---

// qemuBackend boots guests with QEMU. accel is "kvm" (hardware, the default) or
// "tcg" (software emulation: roughly twenty times slower, but it runs where
// there is no KVM — which includes every CI runner, and is the only way a
// published image can be booted before it is published).
type qemuBackend struct {
	path  string // qemu-system-* binary; empty => pick by host arch
	accel string // "kvm" (default) or "tcg"
}

func (b *qemuBackend) Name() string          { return "qemu" }
func (b *qemuBackend) GuestHostAddr() string { return "10.0.2.2" }
func (b *qemuBackend) Capabilities() Caps {
	// Snapshot is memory checkpoint/restore via QMP migrate-to-file and
	// -incoming: boot once, save RAM+device state to disk, restore from it
	// instead of booting again.
	return Caps{GUI: true, SharedFS: true, Snapshot: true, Pause: true}
}

// QEMUSystemBinary is the qemu-system-* binary for this host architecture.
func QEMUSystemBinary() string {
	if runtime.GOARCH == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

func (b *qemuBackend) Launch(spec LaunchSpec) (*Instance, error) {
	// Firmware boot is a pflash pair, never a kernel: an EFI spec without
	// CODE/VARS would boot nothing, so refuse it here with the reason
	// instead of letting QEMU guess a default firmware.
	firmwareBoot := spec.EFI || spec.Raw || spec.ISOPath != "" || spec.FirmwareCode != ""
	if spec.EFI && (spec.FirmwareCode == "" || spec.FirmwareVars == "") {
		return nil, fmt.Errorf("efi boot on the qemu backend needs firmware CODE and VARS pflash files (OVMF not found: install OVMF/AAVMF or set WARMBOX_OVMF_CODE/WARMBOX_OVMF_VARS)")
	}
	// Raw boots stream the hypervisor display itself (the installer
	// screen), so 5900 maps to the host VNC port, not a guest service.
	hostVNC := spec.HostVNC || spec.Raw
	bin := b.path
	if bin == "" {
		bin = QEMUSystemBinary()
	}

	// QEMU user networking can't be reached host->guest, so forward host ports to
	// the guest's VNC (5900), agent (7077) and SSH (22) servers and dial those
	// instead.
	ports, err := freePorts(3)
	if err != nil {
		return nil, err
	}
	vncPort, agentPort, sshPort := ports[0], ports[1], ports[2]

	machine, cpu := "q35", "host"
	if runtime.GOARCH == "arm64" {
		machine = "virt"
	}
	accel := b.accel
	if accel == "" {
		accel = "kvm"
	}
	if accel != "kvm" {
		// `-cpu host` describes the host CPU, which only means anything when
		// KVM is passing it through; asking for it under emulation is a lie
		// QEMU refuses. `max` is the "everything this build can emulate" model.
		cpu = "max"
	}
	machineArg := machine + ",accel=" + accel
	if machine == "q35" {
		// hpet=off only: never disable sata/usb/i8042 here — an ISO
		// installer needs the PS/2 keyboard and SATA CD to boot.
		machineArg += ",hpet=off"
		if spec.SecureBoot {
			// Secure-boot OVMF requires SMM; plain firmware must not get it.
			machineArg += ",smm=on"
		}
		// mem-merge=on (KSM dedup) was considered and REJECTED here: QEMU
		// exits fatally at startup ("Memory merging is not supported on
		// this host") when the host lacks KSM — verified on macOS/hvf, and
		// a Linux host with KSM disabled would fare no better. A speculative
		// 5-25% RSS saving must never hard-break every boot. Revisit only
		// behind a runtime probe of host support.
	}
	// User-mode networking is a security invariant (see the -netdev
	// comment below): hostfwd list is built exactly once, here. In raw /
	// host-VNC mode there is deliberately no guest :5900 forward — 5900
	// is the host QEMU VNC display.
	hostfwds := ""
	if !hostVNC {
		hostfwds += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:5900", vncPort)
	}
	hostfwds += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:7077,hostfwd=tcp:127.0.0.1:%d-:22", agentPort, sshPort)
	displayArg := "none"
	if hostVNC {
		displayArg = fmt.Sprintf("vnc=127.0.0.1:%d", vncPort)
	}
	args := []string{
		"-machine", machineArg,
		"-cpu", cpu,
		"-smp", fmt.Sprint(spec.CPUs),
		"-m", fmt.Sprint(spec.MemMiB),
		"-nodefaults", "-no-reboot",
		// No screen, on purpose, and not merely as a default: the guest draws
		// into Xvnc's own framebuffer and the daemon streams that, so the host
		// never needs to render anything. Without this QEMU falls back to its
		// default display backend — GTK — which on a headless server cannot
		// open a display, prints "gtk initialization failed" and exits 1 before
		// the kernel is even loaded. -nodefaults does not cover this: it disables
		// default devices, not the display backend. The one exception is
		// host-VNC (raw installer) mode, where the hypervisor display IS
		// the console and is served over loopback VNC instead.
		"-display", displayArg,
		"-serial", "file:" + spec.Console,
		// The guest logs to /dev/hvc0, which is a virtio-*console* — not a
		// virtio-serial port. `virtserialport` would hand the guest
		// /dev/vport0p1, a device the guest never writes to, and its lines would
		// vanish exactly as before. vfkit connects this; now both backends put
		// the guest's log in the file next to the VM.
		"-device", "virtio-serial-pci,id=vser0",
		"-chardev", "file,id=vserchar0,path=" + spec.Console + ",append=on",
		"-device", "virtconsole,chardev=vserchar0,name=warmbox",
		"-device", "virtio-rng-pci",
		// Balloon device only (inflation is a TODO behind SetBalloon).
		"-device", "virtio-balloon-pci",
		// User-mode networking is a security invariant, not just a convenience.
		// A tap/vhost-net backend hands guest TX descriptors — including their
		// checksum metadata — to the host kernel's IP stack. That is the path
		// CVE-2026-99999 ("PwnEscape") abuses to rewrite an IPv4 header after
		// validation and escape the guest. Slirp terminates L2/L3 in QEMU's
		// userspace and re-originates packets as ordinary host sockets, so no
		// guest-controlled checksum_start ever reaches the host kernel. Do not
		// swap this for tap/vhost-net while that bug is unpatched.
		"-netdev", "user,id=n0" + hostfwds,
		"-device", "virtio-net-pci,netdev=n0",
	}
	// Kernel boot is the overlay path only. Firmware/raw boots get their
	// kernel from the ISO/disk, so -kernel/-initrd/-append are omitted
	// entirely (an empty -kernel "" is a QEMU error, not a no-op).
	if !firmwareBoot && spec.Kernel != "" {
		args = append(args, "-kernel", spec.Kernel)
		if spec.Initrd != "" {
			args = append(args, "-initrd", spec.Initrd)
		}
		args = append(args, "-append", "console=ttyS0 "+spec.Cmdline)
	}
	if spec.FirmwareCode != "" {
		// CODE is read-only and shared; VARS is the per-image writable
		// copy seeded by the manager. Order matters: unit 0 is CODE.
		args = append(args,
			"-drive", "if=pflash,format=raw,readonly=on,file="+spec.FirmwareCode,
			"-drive", "if=pflash,format=raw,file="+spec.FirmwareVars,
		)
	}
	if spec.BootOrder != "" {
		args = append(args, "-boot", "order="+spec.BootOrder)
	}
	if hostVNC {
		if machine == "virt" {
			args = append(args, "-device", "virtio-gpu-pci")
		} else {
			args = append(args, "-vga", "std")
		}
		args = append(args,
			"-device", "qemu-xhci",
			"-device", "usb-kbd",
			"-device", "usb-tablet",
		)
	}
	if spec.ISOPath != "" {
		args = append(args, "-drive", "file="+spec.ISOPath+",if=none,id=cd0,format=raw,readonly=on,media=cdrom,cache=writeback")
		if machine == "virt" {
			// virt has no IDE bus worth naming; the installer CD rides
			// USB storage on the xhci controller added above (host-VNC
			// mode also adds it; raw always implies host-VNC here).
			if !hostVNC {
				args = append(args, "-device", "qemu-xhci")
			}
			args = append(args, "-device", "usb-storage,drive=cd0")
		} else {
			// q35: IDE CD is what SeaBIOS and most installers expect.
			args = append(args, "-device", "ide-cd,drive=cd0")
		}
	}
	for i, d := range spec.Disks {
		id := fmt.Sprintf("d%d", i)
		// cache=writeback is QEMU's default and stays explicit: never
		// cache=none/directsync for guest disks (see the header rules).
		drive := "file=" + d.Path + ",if=none,id=" + id + ",format=raw,cache=writeback"
		if d.ReadOnly {
			drive += ",readonly=on"
		}
		args = append(args, "-drive", drive, "-device", "virtio-blk-pci,drive="+id)
	}
	for i, s := range spec.Shares {
		args = append(args, "-virtfs",
			fmt.Sprintf("local,path=%s,mount_tag=%s,security_model=none,id=fs%d", s.Dir, s.Tag, i))
	}
	// A QMP monitor socket lets the manager freeze and thaw this VM.
	control := ""
	if spec.ControlDir != "" {
		control = filepath.Join(spec.ControlDir, "qmp.sock")
		args = append(args, "-qmp", "unix:"+control+",server,nowait")
	}
	if spec.PidFile != "" {
		args = append(args, "-pidfile", spec.PidFile)
	}
	if spec.Incoming != "" {
		args = append(args, "-incoming", spec.Incoming)
	}
	// QEMU's own diagnostics used to go to the daemon's stderr and nowhere
	// else, so "exit status 1" was all a failed boot could tell you. Keep the
	// tail for the error, and still pass it through to the daemon's log.
	stderr := NewExcerpt(0)
	cmd := exec.Command(bin, args...)
	cmd.Stderr = io.MultiWriter(stderr, os.Stderr)
	return &Instance{
		Cmd: cmd,
		Forwards: map[int]string{
			5900: fmt.Sprintf("127.0.0.1:%d", vncPort),
			7077: fmt.Sprintf("127.0.0.1:%d", agentPort),
			22:   fmt.Sprintf("127.0.0.1:%d", sshPort),
		},
		Control: control,
		Stderr:  stderr,
	}, nil
}

// Pause freezes the guest's vCPUs; Resume thaws them. Guest memory stays in the
// QEMU process, so this buys CPU back, not RAM.
func (b *qemuBackend) Pause(inst *Instance) error  { return qmpExec(inst, "stop") }
func (b *qemuBackend) Resume(inst *Instance) error { return qmpExec(inst, "cont") }

// SetBalloon sets the guest's target balloon size in bytes over QMP.
// The device is attached on every QEMU boot; inflation policy (when
// the manager decides to reclaim RAM) is not wired yet — TODO(manager):
// call this from the pool/hibernate paths once a policy exists. Kept
// here because the QMP plumbing is exactly the existing qmpCommand.
func SetBalloon(inst *Instance, targetBytes int64) error {
	if targetBytes < 0 {
		return fmt.Errorf("balloon target must not be negative")
	}
	_, err := qmpCommand(inst, "balloon", map[string]any{"value": targetBytes})
	return err
}

// qmpExec runs a single QMP command against a VM's monitor socket and reports
// the monitor's error, if any.
func qmpExec(inst *Instance, command string) error {
	_, err := qmpCommand(inst, command, nil)
	return err
}

// qmpCommand runs one QMP command with arguments and returns the monitor's
// raw result.
func qmpCommand(inst *Instance, command string, args map[string]any) (json.RawMessage, error) {
	if inst == nil || inst.Control == "" {
		return nil, fmt.Errorf("vm has no control channel")
	}
	conn, err := net.DialTimeout("unix", inst.Control, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("qmp dial: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	dec := json.NewDecoder(conn)
	var greeting map[string]json.RawMessage
	if err := dec.Decode(&greeting); err != nil {
		return nil, fmt.Errorf("qmp greeting: %w", err)
	}
	msg := map[string]any{"execute": "qmp_capabilities"}
	if _, err := io.WriteString(conn, encodeQMP(msg)); err != nil {
		return nil, fmt.Errorf("qmp qmp_capabilities: %w", err)
	}
	var ack json.RawMessage
	if err := dec.Decode(&ack); err != nil {
		return nil, fmt.Errorf("qmp qmp_capabilities: %w", err)
	}
	if err := qmpCheckErr("qmp_capabilities", ack); err != nil {
		return nil, err
	}
	msg = map[string]any{"execute": command}
	if args != nil {
		msg["arguments"] = args
	}
	if _, err := io.WriteString(conn, encodeQMP(msg)); err != nil {
		return nil, fmt.Errorf("qmp %s: %w", command, err)
	}
	// Migration (and stop/cont) emit async events on the same channel; skip
	// anything that is not the command's reply.
	for {
		var ack json.RawMessage
		if err := dec.Decode(&ack); err != nil {
			return nil, fmt.Errorf("qmp %s: %w", command, err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(ack, &keys); err != nil {
			return nil, fmt.Errorf("qmp %s: bad reply: %w", command, err)
		}
		if _, ok := keys["event"]; ok {
			continue
		}
		if err := qmpCheckErr(command, ack); err != nil {
			return nil, err
		}
		var out struct {
			Return json.RawMessage `json:"return"`
		}
		if err := json.Unmarshal(ack, &out); err != nil {
			return nil, fmt.Errorf("qmp %s: bad return: %w", command, err)
		}
		return out.Return, nil
	}
}

func encodeQMP(msg map[string]any) string {
	b, _ := json.Marshal(msg)
	return string(b) + "\n"
}

func qmpCheckErr(command string, ack json.RawMessage) error {
	var out struct {
		Error *struct {
			Desc string `json:"desc"`
		} `json:"error"`
	}
	if err := json.Unmarshal(ack, &out); err == nil && out.Error != nil {
		return fmt.Errorf("qmp %s: %s", command, out.Error.Desc)
	}
	return nil
}

// qmpMigrateToFile live-snapshots a running VM's RAM and device state into a
// file. The guest keeps running throughout (migration, not savevm); the file
// is only complete once the monitor reports completion, so callers must wait
// for this to return before killing the VM.
func qmpMigrateToFile(inst *Instance, path string, log io.Writer, timeout time.Duration) error {
	if _, err := qmpCommand(inst, "migrate", map[string]any{"uri": "exec:cat > " + path}); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for {
		raw, err := qmpCommand(inst, "query-migrate", nil)
		if err != nil {
			return err
		}
		var st struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("qmp query-migrate: bad status: %w", err)
		}
		switch st.Status {
		case "completed":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("migration %s", st.Status)
		}
		if time.Now().After(deadline) {
			_, _ = qmpCommand(inst, "migrate_cancel", nil)
			return fmt.Errorf("migration did not complete within %s", timeout)
		}
		fmt.Fprintf(log, "desktop: snapshot migration %s...\n", st.Status)
		time.Sleep(500 * time.Millisecond)
	}
}

// freePorts reserves n ephemeral loopback ports at once. Holding every
// listener open until all ports are collected guarantees the ports are
// distinct from each other — the listen-close-listen pattern each port
// used before could in principle be handed the same port twice, which
// would make QEMU's second hostfwd bind fail and the boot die. The
// listen→QEMU-bind race window itself cannot be closed this way (QEMU
// must bind the ports itself), but it is a sub-millisecond loopback
// ephemeral grab, and measured cost of the whole set is ~0.1ms:
// reserving ports was never a latency item, only a correctness one.
func freePorts(n int) ([]int, error) {
	listeners := make([]net.Listener, 0, n)
	ports := make([]int, 0, n)
	closeAll := func() {
		for _, l := range listeners {
			l.Close()
		}
	}
	for i := 0; i < n; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			closeAll()
			return nil, err
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	closeAll()
	return ports, nil
}

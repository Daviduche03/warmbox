package desktop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Manager boots and tracks guest microVMs.
type Manager struct {
	cfg     *Config
	log     io.Writer
	backend Backend

	onDestroy func(*VM)

	mu  sync.Mutex
	vms map[string]*VM

	// imgLocks is the per-image single-writer lock for iso images: one
	// VM may hold a given installer's disk.raw at a time (map+mutex,
	// modelled on the server's volume lease). Values are owning VM ids.
	imgLockMu sync.Mutex
	imgLocks  map[string]string
}

// NewManager creates a Manager using the backend named in cfg (default vfkit).
func NewManager(cfg *Config, log io.Writer) *Manager {
	if log == nil {
		log = io.Discard
	}
	backend, err := newBackend(cfg)
	if err != nil {
		fmt.Fprintf(log, "desktop: %v; using vfkit\n", err)
		backend, _ = newBackend(&Config{Backend: "vfkit", VfkitPath: cfg.VfkitPath, GUI: cfg.GUI})
	}
	return &Manager{cfg: cfg, log: log, backend: backend, vms: map[string]*VM{}}
}

// Backend returns the manager's hypervisor backend.
func (m *Manager) Backend() Backend { return m.backend }

// SetOnDestroy registers a callback invoked for each VM as it is destroyed
// (after the process has exited), e.g. to commit and release its volume.
func (m *Manager) SetOnDestroy(fn func(*VM)) { m.onDestroy = fn }

// Config returns the manager's config.
func (m *Manager) Config() *Config { return m.cfg }

// NewID returns a short random VM id.
func NewID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// StartSpec describes the desktop to boot. Zero fields fall back to the
// daemon's defaults (or the image's own meta.json overrides).
type StartSpec struct {
	ID string
	// VolumeName/VolumeImage attach a persistent volume (its name for later
	// commit, and the resolved local image path).
	VolumeName  string
	VolumeImage string
	// ImageName is a named guest image under ImageDir; empty means the
	// daemon's default.
	ImageName string
	// CPUs and MemMiB override the daemon's per-VM defaults when non-zero.
	CPUs   uint
	MemMiB uint
	// BootPhase overrides boot-order auto-detection for iso images:
	// "install" (boot the CD, order d), "installed" (boot the disk,
	// order c), or "" (meta.json Boot, else auto-detect from the disk).
	// "c"/"d" are accepted as aliases.
	BootPhase string
}

// Start launches a new microVM from the default image and returns it (state =
// booting). Callers wait for readiness with WaitReady.
//
// Everything else goes through StartDesktop with a StartSpec: a convenience
// wrapper per option was how a volume-backed create ended up silently ignoring
// the image the caller asked for.
func (m *Manager) Start(id string) (*VM, error) { return m.start(StartSpec{ID: id}) }

// StartDesktop boots exactly what the caller asked for, including explicit
// vCPU/memory requests (which rule out a warm-pool VM: those are sized when
// they are booted).
func (m *Manager) StartDesktop(spec StartSpec) (*VM, error) { return m.start(spec) }

// lockImage takes the single-writer lock for an iso image. A second
// writer on the same disk.raw would corrupt the install, so this
// refuses rather than queues: the caller can see which VM holds it.
func (m *Manager) lockImage(name, owner string) error {
	m.imgLockMu.Lock()
	defer m.imgLockMu.Unlock()
	if m.imgLocks == nil {
		m.imgLocks = map[string]string{}
	}
	if held, ok := m.imgLocks[name]; ok && held != owner {
		return fmt.Errorf("image %q is already in use by vm %s (iso images have a single writable install disk)", name, held)
	}
	m.imgLocks[name] = owner
	return nil
}

func (m *Manager) unlockImage(name, owner string) {
	if m == nil || name == "" {
		return
	}
	m.imgLockMu.Lock()
	defer m.imgLockMu.Unlock()
	if cur, ok := m.imgLocks[name]; ok && cur == owner {
		delete(m.imgLocks, name)
	}
}

// normalizeBootOrder maps a boot-phase/boot string onto a QEMU boot
// order letter, or "" when it carries no opinion.
func normalizeBootOrder(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "c", "disk", "hd", "harddisk", "hard-disk", "installed":
		return "c"
	case "d", "cd", "cdrom", "cd-rom", "iso", "install", "installer":
		return "d"
	default:
		return ""
	}
}

// resolveBootOrder: explicit StartSpec wins, then meta.json Boot, then
// auto-detection from the install disk (installed -> c, fresh -> d).
func resolveBootOrder(specPhase, metaBoot, diskPath string) string {
	if v := normalizeBootOrder(specPhase); v != "" {
		return v
	}
	if v := normalizeBootOrder(metaBoot); v != "" {
		return v
	}
	if installed, err := DetectInstalled(diskPath); err == nil && installed {
		return "c"
	}
	return "d"
}

func (m *Manager) start(spec StartSpec) (*VM, error) {
	t0 := time.Now()
	id, volumeName, volumeImage := spec.ID, spec.VolumeName, spec.VolumeImage
	// Every VM boots a named image: a caller that names none gets this daemon's
	// default. The warm pool boots this way, so getting it wrong would hand out
	// one image no matter what --image the daemon was started with.
	imageName := CanonicalImage(spec.ImageName, m.cfg.Image)
	if id == "" {
		id = NewID()
	}
	dir := m.cfg.VMDir(id)
	// 0700: the directory holds this VM's control socket, which is
	// unauthenticated by design (vfkit's REST API has no auth).
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating vm dir: %w", err)
	}

	consolePath := filepath.Join(dir, "console.log")
	pidPath := filepath.Join(dir, "vm.pid")

	// Resolve the boot image: an EFI disk or an overlay (squashfs) image. Both
	// kinds are named images under ImageDir; there is no fallback, because a
	// daemon with no bootable image has nothing to boot and should say so.
	img, err := m.resolveImage(imageName)
	if err != nil {
		return nil, err
	}
	meta := img.meta

	// Per-image overrides win over the daemon defaults; an explicit request
	// wins over both (the caller asked for that size).
	cpus, mem := m.cfg.CPUs, m.cfg.MemMiB
	display, input := m.cfg.GPU, m.cfg.Input
	if meta.CPUs > 0 {
		cpus = meta.CPUs
	}
	if meta.MemMiB > 0 {
		mem = meta.MemMiB
	}
	if spec.CPUs > 0 {
		cpus = spec.CPUs
	}
	if spec.MemMiB > 0 {
		mem = spec.MemMiB
	}
	if meta.Headless {
		// The image declares it has no screen, so don't arm a GPU or input
		// devices for a compositor that is never coming up — whatever the
		// daemon's defaults happen to be. The image wins here.
		display, input = "", false
	} else {
		if meta.GPU != "" {
			display = meta.GPU
		}
		if meta.Input {
			input = true
		}
	}

	hostAddr := m.backend.GuestHostAddr()
	if hostAddr == "" {
		hostAddr = m.cfg.HostAddr
	}
	cmdline := fmt.Sprintf(
		"warmbox.id=%s warmbox.host=%s warmbox.port=%s",
		id, hostAddr, portOf(m.cfg.APIAddr),
	)
	if m.cfg.ShareDir != "" && m.cfg.ShareTag != "" {
		cmdline += " warmbox.share=" + m.cfg.ShareTag
	}
	if volumeImage != "" {
		cmdline += " warmbox.volume=1"
	}
	if m.cfg.EgressAddr != "" {
		cmdline += fmt.Sprintf(" warmbox.proxy=%s:%s", hostAddr, portOf(m.cfg.EgressAddr))
	}
	// Ask the guest for a per-VM VNC password. The flag is not a secret; the
	// password itself goes the other way, over the readiness callback. An image
	// that predates the flag ignores it and serves as it always did, so this is
	// safe in both directions.
	cmdline += " warmbox.vncauth=1"

	launch := LaunchSpec{
		ID:         id,
		CPUs:       cpus,
		MemMiB:     mem,
		Console:    consolePath,
		PidFile:    pidPath,
		Display:    display,
		Input:      input,
		ControlDir: dir,
	}
	var lockedImage string
	switch img.kind {
	case "iso":
		if volumeImage != "" {
			return nil, fmt.Errorf("volume attach is not supported for iso image %q: its disk.raw is the install target", img.name)
		}
		if _, err := os.Stat(img.iso); err != nil {
			return nil, fmt.Errorf("iso image %s: %w", img.iso, err)
		}
		if _, err := os.Stat(img.disk); err != nil {
			if os.IsNotExist(err) {
				size := img.diskSize
				if size <= 0 {
					size = 20 << 30
				}
				if err := CreateSparseDisk(img.disk, size); err != nil {
					return nil, fmt.Errorf("creating install disk %s: %w", img.disk, err)
				}
			} else {
				return nil, fmt.Errorf("install disk %s: %w", img.disk, err)
			}
		}
		firmware, arch := img.firmware, img.arch
		if firmware == "" {
			probe, perr := ProbeISO(img.iso)
			if perr != nil {
				return nil, fmt.Errorf("probing iso image %q: %w", img.name, perr)
			}
			firmware = probe.Firmware
			if arch == "" {
				arch = probe.Arch
			}
			for _, w := range probe.Warnings {
				fmt.Fprintf(m.log, "desktop: iso %q: %s\n", img.name, w)
			}
		} else if arch == "" {
			if probe, perr := ProbeISO(img.iso); perr == nil {
				arch = probe.Arch
			}
		}
		hostArch := NormalizeArch(runtime.GOARCH)
		effectiveArch := arch
		if effectiveArch == "" || effectiveArch == "unknown" {
			effectiveArch = hostArch
		}
		// Cross-arch is a hard refusal on a real hypervisor (an x86_64
		// installer cannot run under the arm64 binary, and vice versa);
		// import enforces the same rule. Test doubles are exempt so a
		// capture backend can still record the spec on any host.
		if arch != "" && arch != "unknown" && arch != hostArch &&
			(m.backend.Name() == "qemu" || m.backend.Name() == "vfkit") {
			return nil, fmt.Errorf("iso image %q is for %s but this host is %s (cross-architecture boot is not supported)", img.name, arch, hostArch)
		}
		launch.Raw = true
		launch.HostVNC = true
		launch.ISOPath = img.iso
		launch.BootOrder = resolveBootOrder(spec.BootPhase, meta.Boot, img.disk)
		// Persistent install target, attached directly — never cloned:
		// the installer's writes are the point of the image.
		launch.Disks = append(launch.Disks, Disk{Path: img.disk})
		// No virtiofs config share and no identity cmdline for raw: an
		// installer ISO has no warmbox guest agent to read either.
		if firmware == "efi" {
			launch.EFI = true
			varsPath := filepath.Join(filepath.Dir(img.iso), "efi-vars.fd")
			launch.EFIVars = varsPath
			if m.backend.Name() == "qemu" {
				pair, err := DiscoverQEMUFirmware(effectiveArch, QEMUMachineForArch(effectiveArch), img.secureBoot)
				if err != nil {
					return nil, fmt.Errorf("iso image %q: %w", img.name, err)
				}
				if err := SeedEFIVars(pair.Vars, varsPath); err != nil {
					return nil, fmt.Errorf("iso image %q: seeding efi vars: %w", img.name, err)
				}
				launch.FirmwareCode = pair.Code
				launch.FirmwareVars = varsPath
				launch.SecureBoot = pair.Secure
			}
		}
		if err := m.lockImage(imageName, id); err != nil {
			return nil, err
		}
		lockedImage = imageName
	case "efi":
		if _, err := os.Stat(img.disk); err != nil {
			return nil, fmt.Errorf("efi disk %s: %w", img.disk, err)
		}
		diskPath := filepath.Join(dir, "disk.raw")
		if err := cloneFile(img.disk, diskPath); err != nil {
			return nil, fmt.Errorf("cloning efi disk: %w", err)
		}
		// Seed the boot entry from the machine that installed the disk when a
		// variable store is provided; otherwise let vfkit create a fresh one.
		varPath := filepath.Join(dir, "efi-vars.fd")
		if img.vars != "" {
			if err := CopyFile(img.vars, varPath); err != nil {
				return nil, fmt.Errorf("seeding efi vars: %w", err)
			}
		} else {
			_ = os.Remove(varPath)
		}
		launch.EFI = true
		launch.EFIVars = varPath
		if m.backend.Name() == "qemu" {
			arch := img.arch
			if arch == "" || arch == "unknown" {
				arch = NormalizeArch(runtime.GOARCH)
			}
			pair, err := DiscoverQEMUFirmware(arch, QEMUMachineForArch(arch), img.secureBoot)
			if err != nil {
				return nil, fmt.Errorf("efi image %q: %w", img.name, err)
			}
			if img.vars == "" {
				if err := SeedEFIVars(pair.Vars, varPath); err != nil {
					return nil, fmt.Errorf("seeding efi vars: %w", err)
				}
			}
			launch.FirmwareCode = pair.Code
			launch.FirmwareVars = varPath
			launch.SecureBoot = pair.Secure
		}
		launch.Disks = append(launch.Disks, Disk{Path: diskPath})
		// EFI boot has no kernel cmdline, so hand the guest its identity over a
		// virtiofs share instead: the image's warmbox-ready unit reads it and
		// reports readiness back to the daemon.
		cfgDir := filepath.Join(dir, "config")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			return nil, fmt.Errorf("creating config share: %w", err)
		}
		confMap := map[string]string{
			"id":   id,
			"host": hostAddr,
			"port": portOf(m.cfg.APIAddr),
		}
		if volumeImage != "" {
			confMap["volume"] = "1"
		}
		if m.cfg.EgressAddr != "" {
			confMap["proxy"] = hostAddr + ":" + portOf(m.cfg.EgressAddr)
		}
		conf, _ := json.Marshal(confMap)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), conf, 0o644); err != nil {
			return nil, fmt.Errorf("writing config.json: %w", err)
		}
		launch.Shares = append(launch.Shares, Share{Dir: cfgDir, Tag: "warmbox-config"})
	case "overlay":
		// warmbox boots the kernel directly, so the guest gets its identity on
		// the kernel cmdline and the rootfs is a shared read-only squashfs.
		// quiet loglevel=3 keeps routine boot chatter out of the console
		// log; panics are above loglevel 3 and stay visible.
		launch.Kernel = img.kernel
		launch.Cmdline = cmdline + " quiet loglevel=3"
		launch.Initrd = img.initrd
		launch.Disks = append(launch.Disks, Disk{Path: img.squash, ReadOnly: true})
	default:
		return nil, fmt.Errorf("image %q has an unknown boot kind %q", img.name, img.kind)
	}
	if volumeImage != "" {
		launch.Disks = append(launch.Disks, Disk{Path: volumeImage})
	}
	if img.kind != "iso" && m.cfg.ShareDir != "" && m.cfg.ShareTag != "" {
		// iso images get no virtiofs share: there is no guest agent to
		// mount one, and the installer must not see host directories.
		launch.Shares = append(launch.Shares, Share{Dir: m.cfg.ShareDir, Tag: m.cfg.ShareTag})
	}

	inst, err := m.backend.Launch(launch)
	if err != nil {
		m.unlockImage(lockedImage, id)
		return nil, err
	}
	cmd := inst.Cmd
	if err := cmd.Start(); err != nil {
		m.unlockImage(lockedImage, id)
		return nil, fmt.Errorf("starting %s: %w", m.backend.Name(), err)
	}
	// Host launch phase ends here: from start() entry (image resolve,
	// per-kind prep, backend Launch) to the hypervisor process spawned.
	// Everything after is hypervisor init + guest boot, measured as
	// "ready" when the guest reports in (see logBooted).
	launched := time.Now()
	launchMs := launched.Sub(t0).Milliseconds()

	vm := &VM{
		ID:          id,
		State:       StateBooting,
		Started:     time.Now(),
		Volume:      volumeName,
		Headless:    meta.Headless,
		Raw:         launch.Raw,
		ImageKind:   img.kind,
		forwards:    inst.Forwards,
		cmd:         cmd,
		inst:        inst,
		dir:         dir,
		launch:      launch,
		image:       imageName,
		launchMs:    launchMs,
		procStarted: launched,
		ready:       make(chan struct{}),
		done:        make(chan struct{}),
	}

	m.mu.Lock()
	m.vms[id] = vm
	m.mu.Unlock()

	fmt.Fprintf(m.log, "desktop: booting vm %s via %s (pid %d)\n", id, m.backend.Name(), cmd.Process.Pid)

	m.watch(id, vm)

	if launch.Raw {
		// A raw installer has no guest agent to report readiness: the
		// hypervisor process running IS ready, and WaitReady callers
		// (the API create path) must not sit timing out on an install
		// that legitimately takes twenty minutes.
		vm.markReady("")
		fmt.Fprintf(m.log, "desktop: vm %s ready (raw iso boot, host vnc console)\n", id)
		m.logBooted(vm)
	}

	return vm, nil
}

// watch records how a VM process ends. Every launched process gets exactly
// one watcher, whether it booted or was restored from a checkpoint.
func (m *Manager) watch(id string, vm *VM) {
	go func() {
		err := vm.cmd.Wait()
		vm.setState(StateDead)
		vm.markExited(err)
		if vm.Raw {
			m.unlockImage(vm.image, vm.ID)
		}
		if err != nil {
			fmt.Fprintf(m.log, "desktop: vm %s exited: %v\n", id, err)
		} else {
			fmt.Fprintf(m.log, "desktop: vm %s exited\n", id)
		}
	}()
}

// ErrDuplicateGuestIP means another live desktop already answers at this
// address.
var ErrDuplicateGuestIP = errors.New("another desktop already has this guest address")

// MarkReady is called by the API when a guest reports readiness.
//
// Two desktops at one address is not a near miss. The daemon reaches guests by
// address, so an exec meant for one desktop would run in the other, and the
// VNC console would show the wrong screen. The guest asks the host's DHCP for
// its address and the host does not choose it, so the only place to catch a
// collision is here — and the only safe answer is to refuse this boot and let
// another VM try.
func (m *Manager) MarkReady(id, ip string) error {
	m.mu.Lock()
	vm, ok := m.vms[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("unknown vm %s", id)
	}
	if ip != "" {
		for other, ovm := range m.vms {
			if other == id {
				continue
			}
			if ovm.Info().GuestIP == ip && ovm.Info().State != StateDead {
				m.mu.Unlock()
				return fmt.Errorf("%w: %s is already at %s", ErrDuplicateGuestIP, other, ip)
			}
		}
	}
	// First readiness report only: a duplicate report from the guest
	// must not emit a second phase line. wasReady (the ready channel),
	// not the state, is the test — the watcher may already have flipped
	// a just-exited VM to dead by the time a late report lands.
	firstReady := !vm.wasReady()
	m.mu.Unlock()
	vm.markReady(ip)
	fmt.Fprintf(m.log, "desktop: vm %s ready at %s\n", id, ip)
	if firstReady {
		m.logBooted(vm)
	}
	return nil
}

// logBooted reports the cold-boot phase split once a VM is ready:
// launch is the host-side span (start() entry → hypervisor process
// spawned: image resolve, per-kind prep, backend Launch, cmd.Start)
// and ready is hypervisor init + guest boot (process spawned → guest
// readiness report). One line per boot, emitted only on the first
// readiness report, in the same parenthesised style as
// relaunchFromSnapshot's checkpoint line. VMs without a recorded
// launch (restored checkpoints) log nothing here.
func (m *Manager) logBooted(vm *VM) {
	if vm.procStarted.IsZero() {
		return
	}
	fmt.Fprintf(m.log, "desktop: vm %s booted (launch=%dms ready=%dms)\n",
		vm.ID, vm.launchMs, time.Since(vm.procStarted).Milliseconds())
}

// ErrExitedBeforeReady is a boot whose VM process ended before the guest
// reported ready. It is a dead boot rather than a slow one: the hypervisor
// refused to start or the guest died, and trying again gives the same answer.
var ErrExitedBeforeReady = errors.New("the vm exited before it became ready")

// WaitReady blocks until the VM is ready or ctx is done.
func (m *Manager) WaitReady(ctx context.Context, id string) (*VM, error) {
	m.mu.Lock()
	vm, ok := m.vms[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown vm %s", id)
	}
	select {
	case <-vm.Ready():
		return vm, nil
	case <-vm.Done():
		// The process is gone. Waiting out the rest of the timeout would only
		// hide why: a vfkit that could not open its kernel should read as "the
		// vm exited", not as a boot that was merely slow.
		if vm.wasReady() {
			// It did come up first; the caller gets the VM and can see its
			// state. Reporting this as a failed boot would be a lie.
			return vm, nil
		}
		if err := vm.ExitError(); err != nil {
			return nil, fmt.Errorf("%w: %w%s", ErrExitedBeforeReady, err, vm.exitDetail())
		}
		return nil, fmt.Errorf("%w%s", ErrExitedBeforeReady, vm.exitDetail())
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Get returns a VM by id.
func (m *Manager) Get(id string) (*VM, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	vm, ok := m.vms[id]
	return vm, ok
}

// List returns serialisable snapshots of all VMs, oldest first.
//
// The VMs live in a map, and Go randomises map iteration order on every pass —
// without a sort the dashboard would see the rows reshuffle on every poll.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.vms))
	for _, vm := range m.vms {
		out = append(out, vm.Info())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Started.Equal(out[j].Started) {
			return out[i].ID < out[j].ID
		}
		return out[i].Started.Before(out[j].Started)
	})
	return out
}

// Destroy stops and removes a VM. Its memory checkpoints go with it: a
// checkpoint without its VM is unrestorable, so snapshots are never orphaned.
func (m *Manager) Destroy(id string) error {
	m.mu.Lock()
	vm, ok := m.vms[id]
	if ok {
		delete(m.vms, id)
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown vm %s", id)
	}

	m.killVM(vm)
	if vm.Raw || vm.launch.Raw {
		m.unlockImage(vm.image, vm.ID)
	}
	if m.onDestroy != nil {
		m.onDestroy(vm)
	}
	_ = os.RemoveAll(vm.dir)
	_ = os.RemoveAll(m.cfg.SnapshotDir(id))
	vm.setState(StateDead)
	fmt.Fprintf(m.log, "desktop: destroyed vm %s\n", id)
	return nil
}

// killVM stops a VM's process and waits (briefly) for the exit to land. The
// record, directory and checkpoints are untouched: Destroy removes those,
// hibernate and restore keep them.
func (m *Manager) killVM(vm *VM) {
	if vm.cmd == nil || vm.cmd.Process == nil {
		return
	}
	_ = vm.cmd.Process.Kill()
	// The watcher closes Done when Wait returns; an already-dead process
	// returns at once, an unkillable one costs the timeout, not forever.
	select {
	case <-vm.Done():
	case <-time.After(3 * time.Second):
	}
}

// Pause freezes a VM's vCPUs in place. The guest keeps its memory (and with it
// its running session); the host simply stops scheduling it, so pause reclaims
// CPU rather than RAM. Use Destroy to hand the memory back.
func (m *Manager) Pause(id string) error {
	vm, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("unknown vm %s", id)
	}
	switch st := vm.Info().State; st {
	case StatePaused:
		return nil
	case StateReady, StateBusy:
		// Fine to freeze.
	default:
		return fmt.Errorf("cannot pause vm %s in state %s", id, st)
	}
	if !m.backend.Capabilities().Pause {
		return fmt.Errorf("backend %s cannot pause vms", m.backend.Name())
	}
	if err := m.backend.Pause(vm.inst); err != nil {
		return err
	}
	vm.markPaused()
	fmt.Fprintf(m.log, "desktop: paused vm %s (memory retained)\n", id)
	return nil
}

// Resume thaws a paused VM. Its guest session continues where it left off.
func (m *Manager) Resume(id string) error {
	vm, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("unknown vm %s", id)
	}
	if st := vm.Info().State; st != StatePaused {
		return fmt.Errorf("vm %s is not paused (state %s)", id, st)
	}
	if !m.backend.Capabilities().Pause {
		return fmt.Errorf("backend %s cannot resume vms", m.backend.Name())
	}
	if err := m.backend.Resume(vm.inst); err != nil {
		return err
	}
	vm.markResumed()
	fmt.Fprintf(m.log, "desktop: resumed vm %s\n", id)
	return nil
}

// Shutdown destroys every VM.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.vms))
	for id := range m.vms {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.Destroy(id)
	}
}

// cloneFile makes a copy-on-write clone when the filesystem supports it
// (APFS "cp -c"), otherwise a full copy.
func cloneFile(src, dst string) error {
	if err := exec.Command("cp", "-c", src, dst).Run(); err == nil {
		return nil
	}
	return CopyFile(src, dst)
}

// CopyFile copies src to dst. Exporting it keeps main.go from growing its own
// version of the same ten lines.
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// portOf extracts the port from an address like ":7070".
func portOf(addr string) string {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[i+1:]
		}
	}
	return "7070"
}

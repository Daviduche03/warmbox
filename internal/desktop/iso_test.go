package desktop

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// --- synthetic ISO fixtures ---

const (
	fixtureCatalogLBA = 20
	fixtureBIOSLBA    = 21
	fixtureEFILBA     = 22
	fixtureSectors    = 40
)

func isoFixtureBuffer() []byte { return make([]byte, fixtureSectors*isoSector) }

func putPVD(buf []byte) {
	off := 16 * isoSector
	buf[off] = 1
	copy(buf[off+1:], "CD001")
	buf[off+6] = 1
}

func putBootRecord(buf []byte, catalogLBA uint32) {
	off := 17 * isoSector
	buf[off] = 0
	copy(buf[off+1:], "CD001")
	buf[off+6] = 1
	copy(buf[off+7:], "EL TORITO SPECIFICATION")
	binary.LittleEndian.PutUint32(buf[off+71:], catalogLBA)
}

func putMBRHybrid(buf []byte) {
	for i := 0; i < 4; i++ {
		if i == 0 {
			buf[446+4] = 0xEF
		}
	}
	buf[510], buf[511] = 0x55, 0xAA
}

func catalogRecord(buf []byte, idx int, rec [32]byte) {
	copy(buf[fixtureCatalogLBA*isoSector+idx*32:], rec[:])
}

func validationRecord(platform byte) [32]byte {
	var r [32]byte
	r[0] = 1
	r[1] = platform
	// Checksum word such that the 16 words sum to zero (cosmetic here).
	var sum uint16
	for i := 0; i < 32; i += 2 {
		if i == 28 {
			continue
		}
		sum += uint16(r[i]) | uint16(r[i+1])<<8
	}
	binary.LittleEndian.PutUint16(r[28:], -sum)
	r[30], r[31] = 0x55, 0xAA
	return r
}

func bootRecord(loadRBA uint32, sectors uint16) [32]byte {
	var r [32]byte
	r[0] = 0x88
	binary.LittleEndian.PutUint16(r[6:], sectors)
	binary.LittleEndian.PutUint32(r[8:], loadRBA)
	return r
}

func sectionHeaderRecord(platform byte, final bool) [32]byte {
	var r [32]byte
	if final {
		r[0] = 0x91
	} else {
		r[0] = 0x90
	}
	r[1] = platform
	binary.LittleEndian.PutUint16(r[8:], 1) // one section entry follows
	return r
}

func fixtureFATDirEntry(name11 string, attr byte, cluster uint32, size uint32) []byte {
	e := make([]byte, 32)
	copy(e[:11], name11)
	e[11] = attr
	binary.LittleEndian.PutUint16(e[26:], uint16(cluster))
	binary.LittleEndian.PutUint32(e[28:], size)
	return e
}

// fatEFIImage builds a minimal FAT16 image (9 sectors) holding
// EFI\BOOT\<bootFile>, or just EFI\BOOT\ when bootFile is "".
func fatEFIImage(bootFile string) []byte {
	const (
		bps      = 512
		reserved = 1
		fatSecs  = 2
		rootSecs = 1
		dataSecs = 3 // clusters 2,3,4
	)
	img := make([]byte, (reserved+2*fatSecs+rootSecs+dataSecs)*bps)
	// BPB.
	binary.LittleEndian.PutUint16(img[11:], bps)
	img[13] = 1 // sectors per cluster
	binary.LittleEndian.PutUint16(img[14:], reserved)
	img[16] = 2 // FATs
	binary.LittleEndian.PutUint16(img[17:], 16)
	binary.LittleEndian.PutUint16(img[19:], uint16(len(img)/bps))
	img[21] = 0xF8
	binary.LittleEndian.PutUint16(img[22:], fatSecs)
	img[510], img[511] = 0x55, 0xAA
	// FAT (entry 0/1 reserved, 2/3/4 single-cluster chains).
	for _, fatOff := range []int{reserved * bps, (reserved + fatSecs) * bps} {
		binary.LittleEndian.PutUint16(img[fatOff:], 0xFFF8)
		binary.LittleEndian.PutUint16(img[fatOff+2:], 0xFFFF)
		for c := 2; c <= 4; c++ {
			binary.LittleEndian.PutUint16(img[fatOff+c*2:], 0xFFFF)
		}
	}
	rootOff := (reserved + 2*fatSecs) * bps
	dataOff := rootOff + rootSecs*bps
	clusOff := func(c int) int { return dataOff + (c-2)*bps }
	// Root: EFI directory at cluster 2.
	copy(img[rootOff:], fixtureFATDirEntry("EFI        ", 0x10, 2, 0))
	// EFI dir (cluster 2): . .. BOOT at cluster 3.
	e := clusOff(2)
	copy(img[e:], fixtureFATDirEntry(".          ", 0x10, 2, 0))
	copy(img[e+32:], fixtureFATDirEntry("..         ", 0x10, 0, 0))
	copy(img[e+64:], fixtureFATDirEntry("BOOT       ", 0x10, 3, 0))
	// BOOT dir (cluster 3): . .. <boot file at cluster 4>.
	b := clusOff(3)
	copy(img[b:], fixtureFATDirEntry(".          ", 0x10, 3, 0))
	copy(img[b+32:], fixtureFATDirEntry("..         ", 0x10, 2, 0))
	if bootFile != "" {
		copy(img[b+64:], fixtureFATDirEntry(bootFile, 0x20, 4, 16))
		copy(img[clusOff(4):], []byte("MZ fake EFI binary"))
	}
	return img
}

func writeISO(t *testing.T, buf []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "install.iso")
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeBIOSOnlyISO(t *testing.T) {
	buf := isoFixtureBuffer()
	putPVD(buf)
	putBootRecord(buf, fixtureCatalogLBA)
	catalogRecord(buf, 0, validationRecord(0x00))
	catalogRecord(buf, 1, bootRecord(fixtureBIOSLBA, 1))

	info, err := ProbeISO(writeISO(t, buf))
	if err != nil {
		t.Fatalf("ProbeISO: %v", err)
	}
	if info.Firmware != "bios" || info.Arch != "x86_64" {
		t.Errorf("got firmware=%q arch=%q, want bios/x86_64", info.Firmware, info.Arch)
	}
}

func TestProbeEFIX86ISO(t *testing.T) {
	buf := isoFixtureBuffer()
	putPVD(buf)
	putBootRecord(buf, fixtureCatalogLBA)
	catalogRecord(buf, 0, validationRecord(0x00)) // default entry is BIOS
	catalogRecord(buf, 1, bootRecord(fixtureBIOSLBA, 1))
	catalogRecord(buf, 2, sectionHeaderRecord(0xEF, true))
	fat := fatEFIImage("BOOTX64 EFI")
	catalogRecord(buf, 3, bootRecord(fixtureEFILBA, uint16(len(fat)/512)))
	copy(buf[fixtureEFILBA*isoSector:], fat)

	info, err := ProbeISO(writeISO(t, buf))
	if err != nil {
		t.Fatalf("ProbeISO: %v", err)
	}
	if info.Firmware != "efi" || info.Arch != "x86_64" {
		t.Errorf("got firmware=%q arch=%q, want efi/x86_64", info.Firmware, info.Arch)
	}
}

func TestProbeEFIAarch64ISO(t *testing.T) {
	buf := isoFixtureBuffer()
	putPVD(buf)
	putBootRecord(buf, fixtureCatalogLBA)
	catalogRecord(buf, 0, validationRecord(0xEF)) // default entry is EFI
	fat := fatEFIImage("BOOTAA64EFI")
	catalogRecord(buf, 1, bootRecord(fixtureEFILBA, uint16(len(fat)/512)))
	copy(buf[fixtureEFILBA*isoSector:], fat)

	info, err := ProbeISO(writeISO(t, buf))
	if err != nil {
		t.Fatalf("ProbeISO: %v", err)
	}
	if info.Firmware != "efi" || info.Arch != "aarch64" {
		t.Errorf("got firmware=%q arch=%q, want efi/aarch64", info.Firmware, info.Arch)
	}
}

func TestProbeEFIWithoutBootFileIsUnknownArch(t *testing.T) {
	buf := isoFixtureBuffer()
	putPVD(buf)
	putBootRecord(buf, fixtureCatalogLBA)
	catalogRecord(buf, 0, validationRecord(0xEF))
	fat := fatEFIImage("")
	catalogRecord(buf, 1, bootRecord(fixtureEFILBA, uint16(len(fat)/512)))
	copy(buf[fixtureEFILBA*isoSector:], fat)

	info, err := ProbeISO(writeISO(t, buf))
	if err != nil {
		t.Fatalf("ProbeISO: %v", err)
	}
	if info.Firmware != "efi" || info.Arch != "unknown" {
		t.Errorf("got firmware=%q arch=%q, want efi/unknown", info.Firmware, info.Arch)
	}
	if len(info.Warnings) == 0 {
		t.Error("expected a warning about the unknown architecture")
	}
}

func TestProbeIsohybridFallback(t *testing.T) {
	buf := isoFixtureBuffer()
	putPVD(buf)
	putBootRecord(buf, fixtureCatalogLBA)
	putMBRHybrid(buf)
	// Catalog sector stays zeroed: no El Torito entries at all.

	info, err := ProbeISO(writeISO(t, buf))
	if err != nil {
		t.Fatalf("ProbeISO: %v", err)
	}
	if info.Arch != "unknown" {
		t.Errorf("arch = %q, want unknown", info.Arch)
	}
	if !strings.Contains(strings.Join(info.Warnings, " "), "isohybrid") {
		t.Errorf("warnings = %v, want an isohybrid warning", info.Warnings)
	}
}

func TestProbeGarbageRefused(t *testing.T) {
	buf := make([]byte, 100*1024)
	for i := range buf {
		buf[i] = byte(i * 7)
	}
	if _, err := ProbeISO(writeISO(t, buf)); err == nil {
		t.Fatal("garbage file probed as a bootable ISO")
	}
	if _, err := ProbeISO(writeISO(t, []byte("tiny"))); err == nil {
		t.Fatal("tiny file probed as a bootable ISO")
	}
}

func TestCreateSparseDiskAndDetectInstalled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "disk.raw")
	if err := CreateSparseDisk(p, 1<<20); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Size() != 1<<20 {
		t.Fatalf("size = %d, want 1MiB", st.Size())
	}
	if installed, err := DetectInstalled(p); err != nil || installed {
		t.Errorf("fresh disk: installed=%v err=%v, want false/nil", installed, err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("EFI PART"), 512); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if installed, _ := DetectInstalled(p); !installed {
		t.Error("GPT disk not detected as installed")
	}

	p2 := filepath.Join(t.TempDir(), "disk2.raw")
	if err := CreateSparseDisk(p2, 1<<20); err != nil {
		t.Fatal(err)
	}
	f2, _ := os.OpenFile(p2, os.O_WRONLY, 0o644)
	f2.WriteAt([]byte{0x55, 0xAA}, 510)
	f2.Close()
	if installed, _ := DetectInstalled(p2); !installed {
		t.Error("MBR-signature disk not detected as installed")
	}
}

func TestSeedEFIVarsOnlyIfMissing(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "tmpl.fd")
	os.WriteFile(tmpl, []byte("template"), 0o644)
	dest := filepath.Join(dir, "efi-vars.fd")
	if err := SeedEFIVars(tmpl, dest); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "template" {
		t.Fatalf("seeded = %q, want template", b)
	}
	// Persistent across boots: an existing store is never overwritten.
	os.WriteFile(dest, []byte("installed-entries"), 0o644)
	if err := SeedEFIVars(tmpl, dest); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(dest)
	if string(b) != "installed-entries" {
		t.Errorf("existing vars overwritten: %q", b)
	}
}

// --- firmware discovery ---

func withFirmwareDirs(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := qemuFirmwareDirs
	qemuFirmwareDirs = []string{dir}
	t.Cleanup(func() { qemuFirmwareDirs = old })
	t.Setenv("WARMBOX_OVMF_CODE", "")
	t.Setenv("WARMBOX_OVMF_VARS", "")
}

const fwPlainX64 = `{
  "description": "UEFI firmware for x86_64",
  "mapping": {
    "device": "flash",
    "executable": {"filename": "/fw/CODE.fd", "format": "raw"},
    "nvram-template": {"filename": "/fw/VARS.fd", "format": "raw"}
  },
  "targets": [{"architecture": "x86_64", "machines": ["pc-i440fx-*", "pc-q35-*"]}],
  "features": ["acpi-s3"]
}`
const fwSecureX64 = `{
  "description": "UEFI firmware for x86_64, with Secure Boot and SMM",
  "mapping": {
    "device": "flash",
    "executable": {"filename": "/fw/CODE.secboot.fd", "format": "raw"},
    "nvram-template": {"filename": "/fw/VARS.fd", "format": "raw"}
  },
  "targets": [{"architecture": "x86_64", "machines": ["pc-q35-*"]}],
  "features": ["requires-smm", "secure-boot"]
}`
const fwAarch64 = `{
  "description": "UEFI firmware for aarch64",
  "mapping": {
    "device": "flash",
    "executable": {"filename": "/fw/AARCH64_CODE.fd", "format": "raw"},
    "nvram-template": {"filename": "/fw/VARS.fd", "format": "raw"}
  },
  "targets": [{"architecture": "aarch64", "machines": ["virt-*"]}]
}`

func TestDiscoverFirmwarePrefersPlainUnlessSecure(t *testing.T) {
	withFirmwareDirs(t, map[string]string{
		"60-edk2-x86_64.json":        fwPlainX64,
		"50-edk2-x86_64-secure.json": fwSecureX64,
		"60-edk2-aarch64.json":       fwAarch64,
	})

	plain, err := DiscoverQEMUFirmware("x86_64", "q35", false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Code != "/fw/CODE.fd" || plain.Secure || plain.SMM {
		t.Errorf("plain = %+v, want CODE.fd non-secure", plain)
	}
	sec, err := DiscoverQEMUFirmware("amd64", "q35", true)
	if err != nil {
		t.Fatal(err)
	}
	if sec.Code != "/fw/CODE.secboot.fd" || !sec.Secure || !sec.SMM {
		t.Errorf("secure = %+v, want secboot pair with SMM", sec)
	}
	arm, err := DiscoverQEMUFirmware("arm64", "virt", false)
	if err != nil {
		t.Fatal(err)
	}
	if arm.Code != "/fw/AARCH64_CODE.fd" {
		t.Errorf("aarch64 = %+v, want AARCH64_CODE.fd", arm)
	}
	if _, err := DiscoverQEMUFirmware("riscv64", "virt", false); err == nil {
		t.Error("riscv64 firmware accepted though no descriptor matches")
	}
}

func TestDiscoverFirmwareEnvOverride(t *testing.T) {
	withFirmwareDirs(t, map[string]string{"60.json": fwPlainX64})
	t.Setenv("WARMBOX_OVMF_CODE", "/env/code.fd")
	t.Setenv("WARMBOX_OVMF_VARS", "/env/vars.fd")
	pair, err := DiscoverQEMUFirmware("x86_64", "q35", false)
	if err != nil {
		t.Fatal(err)
	}
	if pair.Code != "/env/code.fd" || pair.Vars != "/env/vars.fd" {
		t.Errorf("env override = %+v, want /env paths", pair)
	}
}

// --- QEMU arg shapes ---

func qemuRawSpec() LaunchSpec {
	return LaunchSpec{
		CPUs: 2, MemMiB: 2048, Raw: true, HostVNC: true,
		ISOPath: "/img/install.iso", BootOrder: "d",
		Console: "/tmp/console.log",
		Disks:   []Disk{{Path: "/img/disk.raw"}},
	}
}

func TestQEMURawBIOSArgs(t *testing.T) {
	b := &qemuBackend{accel: "tcg"}
	inst, err := b.Launch(qemuRawSpec())
	if err != nil {
		t.Fatal(err)
	}
	args := inst.Cmd.Args
	joined := strings.Join(args, " ")
	if hasArg(args, "-kernel") || hasArg(args, "-initrd") || hasArg(args, "-append") {
		t.Errorf("firmware/raw boot must omit kernel args: %v", args)
	}
	display := valueAfter(args, "-display")
	if !strings.HasPrefix(display, "vnc=127.0.0.1:") {
		t.Errorf("-display %q, want host vnc", display)
	}
	if got := valueAfter(args, "-boot"); got != "order=d" {
		t.Errorf("-boot %q, want order=d", got)
	}
	// 5900 is the HOST vnc port in raw mode: no guest hostfwd for it.
	netdev := valueAfter(args, "-netdev")
	if !strings.HasPrefix(netdev, "user,id=n0") {
		t.Errorf("netdev %q, want user networking", netdev)
	}
	if strings.Contains(netdev, "-:5900") {
		t.Errorf("raw netdev forwards guest 5900: %q", netdev)
	}
	if !strings.Contains(netdev, "-:7077") || !strings.Contains(netdev, "-:22") {
		t.Errorf("netdev missing agent/ssh forwards: %q", netdev)
	}
	vncPort := strings.TrimPrefix(display, "vnc=127.0.0.1:")
	if inst.Forwards[5900] != "127.0.0.1:"+vncPort {
		t.Errorf("Forwards[5900] = %q, want host vnc 127.0.0.1:%s", inst.Forwards[5900], vncPort)
	}
	if !strings.Contains(joined, "virtio-balloon-pci") {
		t.Error("missing virtio-balloon device")
	}
	if !strings.Contains(joined, "cache=writeback") {
		t.Error("drives must keep cache=writeback")
	}
	if !strings.Contains(joined, "usb-kbd") || !strings.Contains(joined, "usb-tablet") {
		t.Error("host-VNC mode needs usb keyboard/tablet")
	}
	if runtime.GOARCH == "amd64" {
		if !strings.Contains(joined, "ide-cd,drive=cd0") {
			t.Errorf("q35 raw boot needs ide-cd: %v", args)
		}
		if !strings.Contains(joined, "hpet=off") {
			t.Error("q35 machine needs hpet=off")
		}
	} else {
		if !strings.Contains(joined, "usb-storage,drive=cd0") {
			t.Errorf("virt raw boot needs usb-storage: %v", args)
		}
		if !strings.Contains(joined, "qemu-xhci") {
			t.Error("virt raw boot needs qemu-xhci")
		}
	}
	if strings.Contains(valueAfter(args, "-machine"), "mem-merge=on") {
		t.Error("mem-merge must be guarded to kvm/q35 (accel is tcg here)")
	}
}

func TestQEMURawEFIArgs(t *testing.T) {
	b := &qemuBackend{accel: "tcg"}
	spec := qemuRawSpec()
	spec.EFI = true
	spec.BootOrder = "c"
	spec.FirmwareCode = "/fw/CODE.fd"
	spec.FirmwareVars = "/img/efi-vars.fd"
	spec.SecureBoot = true
	inst, err := b.Launch(spec)
	if err != nil {
		t.Fatal(err)
	}
	args := inst.Cmd.Args
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "if=pflash,format=raw,readonly=on,file=/fw/CODE.fd") {
		t.Errorf("CODE pflash missing/wrong: %v", args)
	}
	if !strings.Contains(joined, "if=pflash,format=raw,file=/img/efi-vars.fd") {
		t.Errorf("VARS pflash missing/wrong: %v", args)
	}
	if hasArg(args, "-kernel") {
		t.Error("EFI boot must omit -kernel")
	}
	if runtime.GOARCH == "amd64" {
		if !strings.Contains(valueAfter(args, "-machine"), "smm=on") {
			t.Error("secure firmware on q35 needs smm=on")
		}
	}
	// EFI without a firmware pair is a clear refusal, not a mystery boot.
	bad := spec
	bad.FirmwareCode, bad.FirmwareVars = "", ""
	if _, err := b.Launch(bad); err == nil {
		t.Error("EFI launch without firmware pair accepted")
	}
}

// --- vfkit ---

func TestVfkitRefusesBIOSISOAndStubsEFI(t *testing.T) {
	b := &vfkitBackend{}
	if _, err := b.Launch(LaunchSpec{Raw: true, ISOPath: "/i.iso"}); err == nil ||
		!strings.Contains(err.Error(), "BIOS") {
		t.Fatalf("BIOS iso on vfkit: err = %v, want a BIOS refusal", err)
	}
	inst, err := b.Launch(LaunchSpec{
		CPUs: 2, MemMiB: 2048, Raw: true, EFI: true,
		EFIVars: "/v/efi-vars.fd", ISOPath: "/i.iso",
		Console: "/tmp/console.log",
		Disks:   []Disk{{Path: "/img/disk.raw"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(inst.Cmd.Args, " ")
	if !strings.Contains(joined, "usb-mass-storage") || !strings.Contains(joined, "/i.iso") {
		t.Errorf("vfkit EFI iso missing usb-mass-storage stub: %v", inst.Cmd.Args)
	}
	if !strings.Contains(joined, "virtio-balloon") {
		t.Error("vfkit missing virtio-balloon device")
	}
}

// --- manager: iso start, lock, pool, snapshot, pack ---

// sleepBackend keeps the VM process alive so lock/readiness behaviour is
// deterministic (the shared captureBackend's `true` exits at once).
type sleepBackend struct{ spec LaunchSpec }

func (b *sleepBackend) Name() string           { return "test" }
func (b *sleepBackend) Capabilities() Caps     { return Caps{GUI: true, Snapshot: true, Pause: true} }
func (b *sleepBackend) Pause(*Instance) error  { return nil }
func (b *sleepBackend) Resume(*Instance) error { return nil }
func (b *sleepBackend) GuestHostAddr() string  { return "192.168.64.1" }
func (b *sleepBackend) Launch(spec LaunchSpec) (*Instance, error) {
	b.spec = spec
	return &Instance{Cmd: exec.Command("sleep", "30"), Stderr: NewExcerpt(0)}, nil
}

func namedISOImage(t *testing.T, m *Manager, name, meta string) string {
	t.Helper()
	dir := filepath.Join(m.cfg.ImageDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.iso"), []byte("not a real iso (manager does not probe when meta names firmware)"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CreateSparseDisk(filepath.Join(dir, "disk.raw"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if meta != "" {
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestStartISOAttachesPersistentDiskAndIsReady(t *testing.T) {
	m := testManager(t)
	m.cfg.ShareDir = "/host/share"
	m.cfg.ShareTag = "workspace"
	dir := namedISOImage(t, m, "debian", `{"kind":"iso","arch":"x86_64","firmware":"efi","disk_size_bytes":1048576}`)
	be := &sleepBackend{}
	m.backend = be

	vm, err := m.start(StartSpec{ImageName: "debian"})
	if err != nil {
		t.Fatalf("start iso: %v", err)
	}
	defer m.Destroy(vm.ID)

	if !be.spec.Raw || !be.spec.HostVNC {
		t.Errorf("spec Raw/HostVNC = %v/%v, want true/true", be.spec.Raw, be.spec.HostVNC)
	}
	if be.spec.ISOPath != filepath.Join(dir, "install.iso") {
		t.Errorf("ISOPath = %q, want the image install.iso", be.spec.ISOPath)
	}
	if len(be.spec.Disks) != 1 || be.spec.Disks[0].Path != filepath.Join(dir, "disk.raw") {
		t.Errorf("disks = %+v, want the persistent image disk.raw (no clone)", be.spec.Disks)
	}
	if be.spec.Kernel != "" || be.spec.Cmdline != "" {
		t.Errorf("raw boot must have no kernel/cmdline, got kernel=%q cmdline=%q", be.spec.Kernel, be.spec.Cmdline)
	}
	if len(be.spec.Shares) != 0 {
		t.Errorf("raw boot must skip virtiofs shares, got %+v", be.spec.Shares)
	}
	if be.spec.BootOrder != "d" {
		t.Errorf("fresh disk boot order = %q, want d (installer)", be.spec.BootOrder)
	}
	if !vm.Raw || vm.ImageKind != "iso" || !vm.Info().Raw || vm.Info().ImageKind != "iso" {
		t.Errorf("vm Raw/ImageKind = %v/%q (info %v/%q), want true/iso", vm.Raw, vm.ImageKind, vm.Info().Raw, vm.Info().ImageKind)
	}
	if !vm.wasReady() {
		t.Error("raw VM must be marked ready immediately after process start")
	}

	// Single-writer: a second boot of the same image refuses while held.
	if _, err := m.start(StartSpec{ImageName: "debian"}); err == nil ||
		!strings.Contains(err.Error(), "already in use") {
		t.Errorf("second iso start err = %v, want already-in-use refusal", err)
	}
}

func TestStartISOVolumeRefusedAndBootOrderInstalled(t *testing.T) {
	m := testManager(t)
	dir := namedISOImage(t, m, "debian", `{"kind":"iso","arch":"x86_64","firmware":"efi"}`)
	be := &sleepBackend{}
	m.backend = be

	if _, err := m.start(StartSpec{ImageName: "debian", VolumeImage: "/vol/disk.raw"}); err == nil ||
		!strings.Contains(err.Error(), "volume attach is not supported for iso") {
		t.Fatalf("volume+iso err = %v, want volume refusal", err)
	}

	// Installed disk -> order c; explicit BootPhase install wins over that.
	f, _ := os.OpenFile(filepath.Join(dir, "disk.raw"), os.O_WRONLY, 0o644)
	f.WriteAt([]byte("EFI PART"), 512)
	f.Close()

	vm, err := m.start(StartSpec{ImageName: "debian"})
	if err != nil {
		t.Fatal(err)
	}
	if be.spec.BootOrder != "c" {
		t.Errorf("installed disk boot order = %q, want c", be.spec.BootOrder)
	}
	m.Destroy(vm.ID)

	vm2, err := m.start(StartSpec{ImageName: "debian", BootPhase: "install"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Destroy(vm2.ID)
	if be.spec.BootOrder != "d" {
		t.Errorf("BootPhase=install boot order = %q, want d (override wins)", be.spec.BootOrder)
	}
}

func TestPoolRefusesISODefault(t *testing.T) {
	m := testManager(t)
	namedISOImage(t, m, "debian", `{"kind":"iso","arch":"x86_64","firmware":"bios"}`)
	m.cfg.Image = "debian"
	m.backend = &sleepBackend{}
	p := NewPool(m, 1, 0, io.Discard)
	if _, err := p.bootOne(context.Background(), true); err == nil ||
		!strings.Contains(err.Error(), "warm pool does not boot iso") {
		t.Fatalf("bootOne on iso default err = %v, want pool refusal", err)
	}
}

func TestSnapshotOpsRefuseRaw(t *testing.T) {
	m := testManager(t)
	m.backend = &captureBackend{}
	vm := &VM{
		ID: "raw1", State: StateReady, Raw: true, ImageKind: "iso",
		image: "debian", launch: LaunchSpec{Raw: true},
		ready: make(chan struct{}), done: make(chan struct{}),
	}
	m.vms["raw1"] = vm
	if _, err := m.Checkpoint("raw1", ""); err == nil || !strings.Contains(err.Error(), "raw") {
		t.Errorf("Checkpoint(raw) err = %v, want raw refusal", err)
	}
	if err := m.Hibernate("raw1"); err == nil || !strings.Contains(err.Error(), "raw") {
		t.Errorf("Hibernate(raw) err = %v, want raw refusal", err)
	}
	if _, err := m.Restore("raw1", ""); err == nil || !strings.Contains(err.Error(), "raw") {
		t.Errorf("Restore(raw) err = %v, want raw refusal", err)
	}
}

func TestImageKindISOCheckedBeforeDisk(t *testing.T) {
	m := testManager(t)
	dir := namedISOImage(t, m, "debian", `{"kind":"iso","arch":"aarch64","firmware":"efi"}`)
	if kind, ok := imageKind(dir); !ok || kind != "iso" {
		t.Errorf("imageKind = %q,%v, want iso,true (install.iso beats disk.raw)", kind, ok)
	}
	if kind, ok := m.ImageKind("debian"); !ok || kind != "iso" {
		t.Errorf("manager ImageKind = %q,%v, want iso,true", kind, ok)
	}
	if kind, ok := ImageKind(dir); !ok || kind != "iso" {
		t.Errorf("package ImageKind(dir) = %q,%v, want iso,true", kind, ok)
	}
}

func TestPackRefusesISOAndDropsDeadMembers(t *testing.T) {
	m := testManager(t)
	namedISOImage(t, m, "debian", `{"kind":"iso","arch":"x86_64","firmware":"efi"}`)
	if _, err := Pack(m.cfg.ImageDir, "debian", ""); err == nil ||
		!strings.Contains(err.Error(), "iso") {
		t.Fatalf("Pack(iso) err = %v, want iso refusal", err)
	}
	for _, member := range packMembers {
		if member == "initramfs.zst" || member == "initramfs-virt" {
			t.Errorf("packMembers still contains dead member %q", member)
		}
		if member == "install.iso" {
			t.Error("packMembers must never contain install.iso")
		}
	}
}

func TestOverlayCmdlineIsQuiet(t *testing.T) {
	m := testManager(t)
	namedImage(t, m, "img", "")
	be := &captureBackend{}
	m.backend = be
	if _, err := m.start(StartSpec{ImageName: "img"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(be.spec.Cmdline, "quiet loglevel=3") {
		t.Errorf("overlay cmdline = %q, want quiet loglevel=3 appended", be.spec.Cmdline)
	}
}

func TestImageCacheInvalidation(t *testing.T) {
	m := testManager(t)
	namedImage(t, m, "one", "")
	InvalidateImageCache(m.cfg.ImageDir)
	if got := m.Images(); len(got) != 1 {
		t.Fatalf("Images = %v, want [one]", got)
	}
	namedImage(t, m, "two", "")
	// Within the TTL the listing is served from cache...
	if got := m.Images(); len(got) != 1 {
		t.Logf("uncached listing would already see both images: %v", got)
	}
	// ...until invalidated (as Pull/import do).
	m.InvalidateImageCache()
	if got := m.Images(); len(got) != 2 {
		t.Errorf("after invalidation Images = %v, want 2 images", got)
	}
}

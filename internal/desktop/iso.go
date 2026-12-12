package desktop

// ISO boot support (phase 1): probe an installer ISO, find QEMU firmware
// for it, and seed the per-image EFI variables file that makes installs
// persistent across boots.
//
// A raw ISO image is a directory with install.iso (a bootable CD image
// the user supplied), a sparse writable disk.raw (the install target)
// and meta.json describing kind/arch/firmware. The daemon boots the ISO
// as a CD drive and the disk as the first hard disk; once the installer
// writes a bootloader to disk.raw the boot order flips from CD to disk
// (see DetectInstalled). Nothing here redistributes ISOs: Pack refuses
// this kind explicitly.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ISOInfo is what ProbeISO learned about an installer image.
type ISOInfo struct {
	// Arch is "x86_64", "aarch64" or "unknown" (isohybrid fallback, or an
	// EFI image whose BOOT*.EFI name could not be found).
	Arch string
	// Firmware is "efi" or "bios".
	Firmware string
	// Warnings are non-fatal surprises (unknown arch, isohybrid fallback).
	Warnings []string
	// Size is the ISO file size in bytes.
	Size int64
}

const isoSector = 2048

// ProbeISO inspects a bootable ISO9660 image: sector 16 is the primary
// volume descriptor, sector 17 the boot-record descriptor pointing at
// the El Torito boot catalog (little-endian LBA at offset 71). The
// catalog's validation entry carries the default platform (0x00 = BIOS
// x86, 0xEF = EFI); section headers carry their own platform byte.
// For an EFI entry the load RBA points at a FAT filesystem image whose
// EFI\BOOT\BOOTX64.EFI / BOOTAA64.EFI entry decides the architecture.
//
// Images with no El Torito catalog but an isohybrid MBR (signature
// 0x55AA and a 0xEF partition type) probe as arch=unknown with a
// warning: they are bootable enough to try, but nothing in them says
// which architecture they are for. Anything else is refused.
func ProbeISO(path string) (ISOInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return ISOInfo{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ISOInfo{}, err
	}
	info := ISOInfo{Size: st.Size()}
	if st.Size() < 512 {
		return info, fmt.Errorf("%s: too small to be a bootable ISO (%d bytes)", path, st.Size())
	}

	hybrid := isohybridMBR(f)

	pvd, perr := readSector(f, 16)
	if perr != nil || !isVolumeDescriptor(pvd, 1) {
		if hybrid {
			info.Arch, info.Firmware = "unknown", "bios"
			info.Warnings = append(info.Warnings, "isohybrid MBR found but no ISO9660 primary volume descriptor; architecture unknown")
			return info, nil
		}
		if perr != nil {
			return info, fmt.Errorf("%s: reading primary volume descriptor (sector 16): %w", path, perr)
		}
		return info, fmt.Errorf("%s: not an ISO9660 image (no primary volume descriptor at sector 16)", path)
	}

	br, berr := readSector(f, 17)
	if berr == nil && isVolumeDescriptor(br, 0) && len(br) >= 75 {
		catalogLBA := binary.LittleEndian.Uint32(br[71:75])
		if catalogLBA > 0 {
			if entries, cerr := readBootCatalog(f, int64(catalogLBA)*isoSector); cerr == nil && len(entries) > 0 {
				if got, ok := infoFromBootEntries(f, entries); ok {
					got.Size = info.Size
					return got, nil
				}
			}
		}
	}

	if hybrid {
		info.Arch, info.Firmware = "unknown", "bios"
		info.Warnings = append(info.Warnings, "isohybrid image (MBR signature 0x55AA with a 0xEF partition) and no El Torito boot entries; architecture unknown, assuming BIOS boot")
		return info, nil
	}
	return info, fmt.Errorf("%s: not a bootable ISO (no El Torito boot catalog at sector 17, and no isohybrid MBR)", path)
}

func readSector(f *os.File, n int64) ([]byte, error) {
	buf := make([]byte, isoSector)
	_, err := f.ReadAt(buf, n*isoSector)
	return buf, err
}

func isVolumeDescriptor(sec []byte, typ byte) bool {
	return len(sec) >= 7 && sec[0] == typ && string(sec[1:6]) == "CD001"
}

// isohybridMBR reports the isohybrid fallback shape: valid MBR signature
// and at least one partition typed 0xEF (EFI system partition).
func isohybridMBR(f *os.File) bool {
	var mbr [512]byte
	if _, err := f.ReadAt(mbr[:], 0); err != nil {
		return false
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		return false
	}
	for i := 0; i < 4; i++ {
		if mbr[446+i*16+4] == 0xEF {
			return true
		}
	}
	return false
}

type bootEntry struct {
	platform byte
	loadRBA  uint32
	sectors  uint16 // 512-byte sectors named by the entry
}

// readBootCatalog parses the 32-byte records of an El Torito catalog:
// a validation entry, one default boot entry, then zero or more
// section headers (0x90/0x91) each followed by their section entries.
// A section entry inherits its header's platform; the default entry
// inherits the validation entry's.
func readBootCatalog(f *os.File, offset int64) ([]bootEntry, error) {
	const maxCatalog = 8 * isoSector // entries never legitimately span more
	buf := make([]byte, maxCatalog)
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, err
	}
	buf = buf[:n]
	if len(buf) < 64 {
		return nil, fmt.Errorf("boot catalog too short (%d bytes)", len(buf))
	}
	val := buf[:32]
	if val[0] != 1 || val[30] != 0x55 || val[31] != 0xAA {
		return nil, fmt.Errorf("no El Torito validation entry at catalog offset %d", offset)
	}
	defaultPlatform := val[1]
	var (
		sectionPlatform byte
		inSection       bool
		entries         []bootEntry
	)
	for off := 32; off+32 <= len(buf); off += 32 {
		rec := buf[off : off+32]
		switch {
		case isoAllZero(rec):
			return entries, nil
		case rec[0] == 0x90 || rec[0] == 0x91:
			sectionPlatform, inSection = rec[1], true
		case rec[0] == 0x88: // bootable
			platform := defaultPlatform
			if inSection {
				platform = sectionPlatform
			}
			entries = append(entries, bootEntry{
				platform: platform,
				loadRBA:  binary.LittleEndian.Uint32(rec[8:12]),
				sectors:  binary.LittleEndian.Uint16(rec[6:8]),
			})
		}
	}
	return entries, nil
}

func isoAllZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func infoFromBootEntries(f *os.File, entries []bootEntry) (ISOInfo, bool) {
	var info ISOInfo
	var efiEntries []bootEntry
	hasBIOS := false
	for _, e := range entries {
		switch e.platform {
		case 0xEF:
			efiEntries = append(efiEntries, e)
		case 0x00:
			hasBIOS = true
		}
	}
	if len(efiEntries) > 0 {
		info.Firmware = "efi"
		info.Arch = "unknown"
		for _, e := range efiEntries {
			if arch := scanEFIFilesystem(f, int64(e.loadRBA)*isoSector, e); arch != "" {
				info.Arch = arch
				break
			}
		}
		if info.Arch == "unknown" {
			info.Warnings = append(info.Warnings, "EFI El Torito entry found but neither BOOTX64.EFI nor BOOTAA64.EFI was found in its FAT image; architecture unknown")
		}
		return info, true
	}
	if hasBIOS {
		info.Firmware = "bios"
		// El Torito platform 0x00 is 80x86 by definition.
		info.Arch = "x86_64"
		return info, true
	}
	return info, false
}

// scanEFIFilesystem looks for EFI\BOOT\BOOTX64.EFI / BOOTAA64.EFI inside
// the FAT image at offset. Primary path walks the FAT BPB directory
// tree; if that finds nothing, a bounded raw scan of the boot image
// extent for the 8.3 names covers images whose FAT layout the walker
// does not understand.
func scanEFIFilesystem(f *os.File, offset int64, e bootEntry) string {
	if arch := fatFindBootArch(f, offset); arch != "" {
		return arch
	}
	extent := int64(64) << 20
	if e.sectors > 0 {
		extent = int64(e.sectors) * 512
	}
	if arch := rawScanBootNames(f, offset, extent); arch != "" {
		return arch
	}
	return ""
}

func rawScanBootNames(f *os.File, offset, extent int64) string {
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	if offset+extent > st.Size() {
		extent = st.Size() - offset
	}
	if extent <= 0 {
		return ""
	}
	buf := make([]byte, extent)
	if _, err := f.ReadAt(buf, offset); err != nil && err != io.EOF {
		return ""
	}
	s := string(buf)
	switch {
	// 8.3 directory entries: "BOOTX64 EFI" / "BOOTAA64EFI".
	case strings.Contains(s, "BOOTX64 EFI") || strings.Contains(s, "BOOTX64.EFI"):
		return "x86_64"
	case strings.Contains(s, "BOOTAA64EFI") || strings.Contains(s, "BOOTAA64.EFI"):
		return "aarch64"
	}
	return ""
}

// --- FAT (12/16/32) directory walk for EFI\BOOT\BOOT*.EFI ---

type fatFS struct {
	f           *os.File
	base        int64
	bytesPerSec int
	secPerClus  int
	reserved    int
	numFATs     int
	secPerFAT   int64
	rootEntries int
	fatBits     int // 12, 16 or 32
	rootClus    uint32
	totalSecs   int64
}

func parseBPB(f *os.File, base int64) (*fatFS, error) {
	bs := make([]byte, 512)
	if _, err := f.ReadAt(bs, base); err != nil {
		return nil, err
	}
	if len(bs) < 90 || bs[510] != 0x55 || bs[511] != 0xAA {
		// Some small FAT images carry the signature at the end of the
		// (possibly larger) boot sector; 512 bytes is what every
		// volume we care about uses.
		return nil, fmt.Errorf("no FAT BPB signature at offset %d", base)
	}
	bps := int(binary.LittleEndian.Uint16(bs[11:13]))
	spc := int(bs[13])
	if bps == 0 || spc == 0 {
		return nil, fmt.Errorf("implausible FAT BPB at offset %d", base)
	}
	fs := &fatFS{
		f: f, base: base,
		bytesPerSec: bps,
		secPerClus:  spc,
		reserved:    int(binary.LittleEndian.Uint16(bs[14:16])),
		numFATs:     int(bs[16]),
		rootEntries: int(binary.LittleEndian.Uint16(bs[17:19])),
		secPerFAT:   int64(binary.LittleEndian.Uint16(bs[22:24])),
		fatBits:     16,
	}
	total16 := int64(binary.LittleEndian.Uint16(bs[19:21]))
	total32 := int64(binary.LittleEndian.Uint32(bs[32:36]))
	if total16 != 0 {
		fs.totalSecs = total16
	} else {
		fs.totalSecs = total32
	}
	if fs.secPerFAT == 0 {
		// FAT32 layout.
		fs.fatBits = 32
		fs.secPerFAT = int64(binary.LittleEndian.Uint32(bs[36:40]))
		fs.rootClus = binary.LittleEndian.Uint32(bs[44:48])
		fs.rootEntries = 0
	} else if fs.totalSecs > 0 {
		// Count data clusters to distinguish FAT12 from FAT16.
		rootSecs := int64(fs.rootEntries*32+fs.bytesPerSec-1) / int64(fs.bytesPerSec)
		dataSecs := fs.totalSecs - int64(fs.reserved) - int64(fs.numFATs)*fs.secPerFAT - rootSecs
		clusters := dataSecs / int64(spc)
		if clusters < 4085 {
			fs.fatBits = 12
		}
	}
	if fs.secPerFAT == 0 || fs.numFATs == 0 {
		return nil, fmt.Errorf("implausible FAT BPB at offset %d", base)
	}
	return fs, nil
}

func (fs *fatFS) dataStart() int64 {
	rootSecs := int64(fs.rootEntries*32+fs.bytesPerSec-1) / int64(fs.bytesPerSec)
	return fs.base + int64(fs.reserved+fs.numFATs*int(fs.secPerFAT))*int64(fs.bytesPerSec) + rootSecs*int64(fs.bytesPerSec)
}

func (fs *fatFS) clusterOffset(c uint32) int64 {
	return fs.dataStart() + int64(c-2)*int64(fs.secPerClus)*int64(fs.bytesPerSec)
}

func (fs *fatFS) nextCluster(c uint32) (uint32, bool) {
	fatOff := fs.base + int64(fs.reserved)*int64(fs.bytesPerSec)
	var raw [4]byte
	switch fs.fatBits {
	case 12:
		off := fatOff + int64(c) + int64(c)/2
		if _, err := fs.f.ReadAt(raw[:3], off); err != nil {
			return 0, false
		}
		v := uint32(raw[0]) | uint32(raw[1])<<8
		if c%2 == 1 {
			v >>= 4
		}
		v &= 0xFFF
		return v, v >= 2 && v < 0xFF8
	case 16:
		var b [2]byte
		if _, err := fs.f.ReadAt(b[:], fatOff+int64(c)*2); err != nil {
			return 0, false
		}
		v := uint32(binary.LittleEndian.Uint16(b[:]))
		return v, v >= 2 && v < 0xFFF8
	default:
		if _, err := fs.f.ReadAt(raw[:], fatOff+int64(c)*4); err != nil {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(raw[:]) & 0x0FFFFFFF
		return v, v >= 2 && v < 0x0FFFFFF8
	}
}

type fatDirEntry struct {
	name  string // rendered 8.3, e.g. "BOOTX64.EFI"
	isDir bool
	clus  uint32
}

// readDirEntries reads one directory: either a cluster chain, or the
// fixed FAT12/16 root region when clus == 0.
func (fs *fatFS) readDirEntries(clus uint32) ([]fatDirEntry, error) {
	var raw []byte
	if clus == 0 {
		rootOff := fs.base + int64(fs.reserved+fs.numFATs*int(fs.secPerFAT))*int64(fs.bytesPerSec)
		raw = make([]byte, fs.rootEntries*32)
		if _, err := fs.f.ReadAt(raw, rootOff); err != nil && err != io.EOF {
			return nil, err
		}
	} else {
		seen := map[uint32]bool{}
		for c := clus; c >= 2 && !seen[c]; {
			seen[c] = true
			off := fs.clusterOffset(c)
			buf := make([]byte, fs.secPerClus*fs.bytesPerSec)
			n, err := fs.f.ReadAt(buf, off)
			if err != nil && err != io.EOF {
				return nil, err
			}
			raw = append(raw, buf[:n]...)
			next, ok := fs.nextCluster(c)
			if !ok {
				break
			}
			c = next
		}
	}
	var out []fatDirEntry
	for i := 0; i+32 <= len(raw); i += 32 {
		e := raw[i : i+32]
		if e[0] == 0x00 {
			break // end of directory
		}
		if e[0] == 0xE5 || e[11] == 0x0F { // deleted / LFN fragment
			continue
		}
		name := fatName(e[:11])
		clusLow := uint32(binary.LittleEndian.Uint16(e[26:28]))
		clusHigh := uint32(binary.LittleEndian.Uint16(e[20:22])) << 16
		out = append(out, fatDirEntry{name: name, isDir: e[11]&0x10 != 0, clus: clusHigh | clusLow})
	}
	return out, nil
}

func fatName(raw []byte) string {
	base := strings.TrimRight(string(raw[:8]), " ")
	ext := strings.TrimRight(string(raw[8:11]), " ")
	if ext == "" {
		return base
	}
	return base + "." + ext
}

func fatFindBootArch(f *os.File, base int64) string {
	fs, err := parseBPB(f, base)
	if err != nil {
		return ""
	}
	rootClus := uint32(0)
	if fs.fatBits == 32 {
		rootClus = fs.rootClus
	}
	// Walk EFI\BOOT looking for BOOTX64.EFI / BOOTAA64.EFI. Breadth is
	// irrelevant here; depth is capped so a hostile image cannot loop.
	type node struct {
		clus  uint32
		depth int
		path  string
	}
	queue := []node{{clus: rootClus}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > 4 {
			continue
		}
		entries, err := fs.readDirEntries(cur.clus)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := e.name
			if cur.path != "" {
				p = cur.path + "\\" + e.name
			}
			switch strings.ToUpper(p) {
			case `EFI\BOOT\BOOTX64.EFI`:
				return "x86_64"
			case `EFI\BOOT\BOOTAA64.EFI`:
				return "aarch64"
			}
			if e.isDir && e.name != "." && e.name != ".." && e.clus >= 2 {
				queue = append(queue, node{clus: e.clus, depth: cur.depth + 1, path: p})
			}
		}
	}
	return ""
}

// --- sparse install disk ---

// CreateSparseDisk creates (or truncates) a sparse raw disk image of
// size bytes at path. Truncate materialises no blocks on filesystems
// that support sparseness, so a 20 GiB install target costs nothing
// until the installer writes to it.
func CreateSparseDisk(path string, size int64) error {
	if size <= 0 {
		return fmt.Errorf("disk size must be positive, got %d", size)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// DetectInstalled reports whether a raw install disk already holds an
// installed system: a GPT header ("EFI PART" at LBA 1) or an MBR
// signature (0x55AA at the end of sector 0). A fresh sparse disk
// reads as not-installed, which is how the boot order decides between
// "boot the installer CD" (d) and "boot the hard disk" (c).
func DetectInstalled(diskPath string) (bool, error) {
	f, err := os.Open(diskPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var sector0 [512]byte
	if _, err := f.ReadAt(sector0[:], 0); err != nil && err != io.EOF {
		return false, err
	}
	if sector0[510] == 0x55 && sector0[511] == 0xAA {
		return true, nil
	}
	var lba1 [512]byte
	if _, err := f.ReadAt(lba1[:], 512); err != nil && err != io.EOF {
		return false, err
	}
	return string(lba1[:8]) == "EFI PART", nil
}

// --- QEMU firmware discovery ---

// FirmwarePair is a QEMU pflash CODE/VARS pair found on this host.
type FirmwarePair struct {
	Code   string
	Vars   string // template to seed the per-image variable store from
	Secure bool   // secure-boot build (needs SMM on q35)
	SMM    bool
	Source string // json file it came from, or "env"
}

// qemuFirmwareDirs are scanned for *.json firmware descriptors, in
// order. A variable so tests can point discovery at a fixture tree.
var qemuFirmwareDirs = []string{
	"/usr/share/qemu/firmware",
	"/opt/homebrew/share/qemu/firmware",
	"/usr/local/share/qemu/firmware",
}

type fwFile struct {
	Filename string `json:"filename"`
}

type fwMapping struct {
	Code         fwFile  `json:"executable"`
	NVRam        *fwFile `json:"nvram-template"`
	Mapping      *fwFile `json:"mapping"`
	MappingInner *fwFile `json:"mapping-file"`
}

func (m *fwMapping) pair() (string, string) {
	if m == nil {
		return "", ""
	}
	code := m.Code.Filename
	vars := ""
	if m.NVRam != nil {
		vars = m.NVRam.Filename
	} else if m.Mapping != nil {
		vars = m.Mapping.Filename
	}
	return code, vars
}

type fwTarget struct {
	Architecture string     `json:"architecture"`
	Machines     []string   `json:"machines"`
	Machine      string     `json:"machine"`
	Mapping      *fwMapping `json:"mapping"`
	Firmware     *fwMapping `json:"firmware"`
}

type fwDescriptor struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Features    []string   `json:"features"`
	Mapping     *fwMapping `json:"mapping"`
	Firmware    *fwMapping `json:"firmware"`
	Targets     []fwTarget `json:"targets"`
}

func (d *fwDescriptor) secure() bool {
	hay := strings.ToLower(d.Name + " " + d.Description)
	for _, feat := range d.Features {
		if feat == "secure-boot" || feat == "requires-smm" {
			return true
		}
		hay += " " + strings.ToLower(feat)
	}
	code, vars := "", ""
	if d.Mapping != nil {
		code, vars = d.Mapping.pair()
	} else if d.Firmware != nil {
		code, vars = d.Firmware.pair()
	}
	hay += " " + strings.ToLower(code) + " " + strings.ToLower(vars)
	return strings.Contains(hay, "secboot") || strings.Contains(hay, "secure")
}

func (d *fwDescriptor) pairFor(target fwTarget) (string, string) {
	if target.Mapping != nil {
		if c, v := target.Mapping.pair(); c != "" {
			return c, v
		}
	}
	if target.Firmware != nil {
		if c, v := target.Firmware.pair(); c != "" {
			return c, v
		}
	}
	if d.Mapping != nil {
		return d.Mapping.pair()
	}
	if d.Firmware != nil {
		return d.Firmware.pair()
	}
	return "", ""
}

// matches reports whether this descriptor serves arch on machine.
// QEMU descriptors name machines as globs ("pc-q35-*", "virt-*"); the
// machine we pass is the short form ("q35", "virt"), so a trailing
// "-*" is stripped and "-<machine>" suffixes count as a match.
func (d *fwDescriptor) matches(arch, machine string) (code, vars string, ok bool) {
	wantArch := NormalizeArch(arch)
	for _, t := range d.Targets {
		if NormalizeArch(t.Architecture) != wantArch {
			continue
		}
		patterns := append([]string{}, t.Machines...)
		if t.Machine != "" {
			patterns = append(patterns, t.Machine)
		}
		matched := len(patterns) == 0
		for _, p := range patterns {
			if firmwareMachineMatches(p, machine) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		c, v := d.pairFor(t)
		if c != "" && v != "" {
			return c, v, true
		}
	}
	return "", "", false
}

func firmwareMachineMatches(pattern, machine string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	p := strings.TrimSuffix(pattern, "-*")
	p = strings.TrimSuffix(p, "*")
	switch {
	case p == machine:
		return true
	case p == "pc-"+machine:
		return true
	case strings.HasSuffix(p, "-"+machine):
		return true
	case strings.HasPrefix(machine, p):
		return true
	}
	return false
}

// NormalizeArch maps Go architecture spellings onto the ones QEMU
// firmware descriptors and ISO probes use.
func NormalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return strings.ToLower(strings.TrimSpace(arch))
	}
}

// QEMUMachineForArch returns the QEMU machine type for a guest arch on
// this daemon's backends: q35 on x86_64, virt on aarch64.
func QEMUMachineForArch(arch string) string {
	if NormalizeArch(arch) == "aarch64" {
		return "virt"
	}
	return "q35"
}

// DiscoverQEMUFirmware finds the pflash CODE/VARS pair for arch/machine
// by scanning the standard firmware descriptor directories. The plain
// pair wins; a secure-boot pair is only selected when secureBoot is
// set (and then the caller must enable SMM on q35). WARMBOX_OVMF_CODE
// and WARMBOX_OVMF_VARS override discovery per-file when set.
func DiscoverQEMUFirmware(arch, machine string, secureBoot bool) (FirmwarePair, error) {
	if machine == "" {
		machine = QEMUMachineForArch(arch)
	}
	arch = NormalizeArch(arch)

	var (
		plain  *FirmwarePair
		secure *FirmwarePair
	)
	dirs := append([]string{}, qemuFirmwareDirs...)
	sort.Strings(dirs)
	// Scan in directory order, but keep the first hit per class so the
	// result is stable across runs.
	for _, dir := range qemuFirmwareDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			path := filepath.Join(dir, name)
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var d fwDescriptor
			if err := json.Unmarshal(b, &d); err != nil {
				continue
			}
			code, vars, ok := d.matches(arch, machine)
			if !ok {
				continue
			}
			pair := FirmwarePair{Code: code, Vars: vars, Secure: d.secure(), Source: path}
			pair.SMM = pair.Secure && arch == "x86_64"
			if pair.Secure {
				if secure == nil {
					cp := pair
					secure = &cp
				}
			} else if plain == nil {
				cp := pair
				plain = &cp
			}
		}
	}

	var chosen *FirmwarePair
	if secureBoot {
		chosen = secure
	} else {
		chosen = plain
	}

	codeEnv := os.Getenv("WARMBOX_OVMF_CODE")
	varsEnv := os.Getenv("WARMBOX_OVMF_VARS")
	if chosen == nil && codeEnv == "" && varsEnv == "" {
		kind := "plain"
		if secureBoot {
			kind = "secure-boot"
		}
		return FirmwarePair{}, fmt.Errorf("no QEMU %s firmware descriptor for architecture %s machine %s under %s (install OVMF/AAVMF or set WARMBOX_OVMF_CODE and WARMBOX_OVMF_VARS)",
			kind, arch, machine, strings.Join(qemuFirmwareDirs, ", "))
	}
	if chosen == nil {
		chosen = &FirmwarePair{Secure: secureBoot, SMM: secureBoot && arch == "x86_64", Source: "env"}
	}
	if codeEnv != "" {
		chosen.Code = codeEnv
	}
	if varsEnv != "" {
		chosen.Vars = varsEnv
	}
	if chosen.Code == "" || chosen.Vars == "" {
		return FirmwarePair{}, fmt.Errorf("incomplete QEMU firmware for %s/%s: code %q vars %q (set WARMBOX_OVMF_CODE and WARMBOX_OVMF_VARS, or install OVMF)",
			arch, machine, chosen.Code, chosen.Vars)
	}
	return *chosen, nil
}

// SeedEFIVars copies a firmware VARS template to dest only when dest
// does not already exist. The variable store is per-image and
// persistent across boots, so a guest's boot entries survive the
// installer exiting; re-seeding an existing store would erase them.
func SeedEFIVars(template, dest string) error {
	if dest == "" {
		return fmt.Errorf("seed efi vars: empty destination")
	}
	if fileExists(dest) {
		return nil
	}
	if template == "" {
		return fmt.Errorf("seed efi vars: no vars template for %s", dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := CopyFile(template, tmp); err != nil {
		return fmt.Errorf("seed efi vars from %s: %w", template, err)
	}
	if fileExists(dest) { // raced with another seeder: ours loses quietly
		_ = os.Remove(tmp)
		return nil
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

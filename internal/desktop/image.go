package desktop

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultImage is the image a daemon boots when a caller names none and the
// daemon was started without --image. It is an ordinary named image built from
// deploy/images/xfce.yaml — there is no separate built-in slot.
const DefaultImage = "xfce"

// ImageMeta optionally overrides boot parameters for a named image. It lives
// at <ImageDir>/<name>/meta.json, and is generated from the image config in
// deploy/images/ — never hand-edited, or the two drift.
type ImageMeta struct {
	GPU    string `json:"gpu,omitempty"`     // virtio-gpu size, e.g. "800x600"
	MemMiB uint   `json:"mem_mib,omitempty"` // memory per VM
	CPUs   uint   `json:"cpus,omitempty"`    // vCPUs per VM
	Input  bool   `json:"input,omitempty"`   // attach virtio keyboard/pointing
	// Headless marks an image with no screen: the guest skips Xvnc and the
	// desktop session and reports ready off the agent port instead of the VNC
	// port. The guest knows it from a file baked into the image; this is how
	// the daemon and dashboard learn the same thing.
	Headless bool `json:"headless,omitempty"`
	// AgentAPI is the guest-agent contract the image was built against. Zero
	// means the image predates the field, which reads as "no claim".
	AgentAPI int `json:"agent_api,omitempty"`
	// Kind is how the image boots: "iso" (installer ISO + install disk),
	// "efi" (disk.raw via firmware) or "overlay" (kernel + squashfs).
	// The files on disk are authoritative; this field reports what the
	// daemon resolved. Zero means "not recorded" on old images.
	Kind string `json:"kind,omitempty"`
	// Arch is the guest architecture the image was built/probed for:
	// "x86_64", "aarch64" or "unknown" (isohybrid ISOs).
	Arch string `json:"arch,omitempty"`
	// Firmware is "efi" or "bios" for iso images; "" for overlay.
	Firmware string `json:"firmware,omitempty"`
	// SecureBoot asks for a secure-boot firmware pair (QEMU SMM on q35).
	SecureBoot bool `json:"secure_boot,omitempty"`
	// Boot is an explicit boot order: "c" (hard disk) or "d" (CD).
	// Empty means auto-detect (see DetectInstalled).
	Boot string `json:"boot,omitempty"`
	// DiskSizeBytes is the install disk size for iso images.
	DiskSizeBytes int64 `json:"disk_size_bytes,omitempty"`
}

// AgentAPI is the guest-agent contract this daemon speaks. An image built
// against a newer one may use requests this daemon cannot make, so the daemon
// warns rather than failing obscurely at the first call.
const AgentAPI = 1

// resolved describes how to boot a named image. An image is an ISO
// installer (install.iso + a persistent disk.raw install target), a full
// EFI disk (disk.raw, booted via firmware, cloned per-VM), or an overlay
// image (vmlinux + rootfs.squashfs + initramfs-overlay, shared read-only
// with a writable upper).
type resolved struct {
	name   string
	kind   string // "iso" | "efi" | "overlay"
	disk   string // efi + iso (iso: the persistent install target)
	vars   string // efi + iso (optional; iso: per-image persistent store)
	kernel string // overlay
	initrd string // overlay (boot initramfs)
	squash string // overlay (read-only base)
	// iso kind only:
	iso        string // <dir>/install.iso
	firmware   string // "efi" | "bios" | "" (probed at boot when empty)
	arch       string // "x86_64" | "aarch64" | "unknown" | ""
	diskSize   int64  // install disk size in bytes (0 = default)
	secureBoot bool
	meta       ImageMeta
}

// isAlias reports whether a name stands for "whatever this daemon's default
// image is" rather than naming an image itself. "default" stays accepted so
// scripts written against the old built-in naming keep working.
func isAlias(name string) bool { return name == "" || name == "default" }

// CanonicalImage resolves a requested name against the daemon's configured
// default: an alias means the default, and a daemon with no configured default
// means DefaultImage. Returns a name that Images() lists.
func CanonicalImage(name, daemonDefault string) string {
	if !isAlias(name) {
		return name
	}
	if daemonDefault != "" {
		return daemonDefault
	}
	return DefaultImage
}

// DefaultFor is the image this daemon boots when a caller names none.
func DefaultFor(daemonDefault string) string { return CanonicalImage("", daemonDefault) }

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// imageKind reports how a directory's image boots, if it is one at all.
// install.iso is checked BEFORE disk.raw: an iso image also carries a
// disk.raw (its install target), and reading that first would boot the
// empty target as an EFI disk instead of the installer.
func imageKind(dir string) (string, bool) {
	if fileExists(filepath.Join(dir, "install.iso")) {
		return "iso", true
	}
	if fileExists(filepath.Join(dir, "disk.raw")) {
		return "efi", true
	}
	if fileExists(filepath.Join(dir, "vmlinux")) &&
		fileExists(filepath.Join(dir, "rootfs.squashfs")) &&
		fileExists(filepath.Join(dir, "initramfs-overlay")) {
		return "overlay", true
	}
	return "", false
}

// ImageKind reports how a named image boots ("iso", "efi" or "overlay"),
// for callers that only have a name. name is resolved against the
// default image directory ($WARMBOX_HOME/images, else
// DefaultConfig().ImageDir); a name that is already a directory path is
// inspected directly. The manager's ImageKind method is authoritative
// inside the daemon, where the image directory is configured rather
// than guessed.
func ImageKind(name string) (string, bool) {
	dir := name
	if st, err := os.Stat(name); err != nil || !st.IsDir() {
		dir = filepath.Join(imageDirDefault(), name)
	}
	return imageKind(dir)
}

// ImageKindIn is ImageKind against an explicit image directory.
func ImageKindIn(imageDir, name string) (string, bool) {
	return imageKind(filepath.Join(imageDir, name))
}

// ImageKind reports how a named image under this manager's image
// directory boots. This is the form the API server uses to refuse raw
// (iso) operations: kind, ok := mgr.ImageKind(name); kind == "iso".
func (m *Manager) ImageKind(name string) (string, bool) {
	if m == nil || m.cfg == nil {
		return "", false
	}
	name = CanonicalImage(name, m.cfg.Image)
	return imageKind(filepath.Join(m.cfg.ImageDir, name))
}

func imageDirDefault() string {
	if home := os.Getenv("WARMBOX_HOME"); home != "" {
		return filepath.Join(home, "images")
	}
	return DefaultConfig().ImageDir
}

// --- short-TTL image list cache ---
//
// Images()/ImageMetas() are polled by the dashboard, and each call used
// to stat every image directory and re-read every meta.json. The cache
// bounds that to one scan per imageCacheTTL (3s) per image directory.
// It is package-level (keyed by directory) so Pull can invalidate it;
// there is no cross-process invalidation — a `warmbox image import`
// run by the CLI lands in a different process, and the daemon picks it
// up within one TTL. Call InvalidateImageCache after any same-process
// mutation (pull/import/delete) that must be visible at once.
const imageCacheTTL = 3 * time.Second

type imageCacheEntry struct {
	names []string
	metas map[string]ImageMeta // nil until computed for these names
	at    time.Time
}

var (
	imageCacheMu sync.Mutex
	imageCache   = map[string]*imageCacheEntry{}
)

// InvalidateImageCache drops the cached listing for imageDir (or every
// directory when imageDir is empty). Pull calls it on success.
func InvalidateImageCache(imageDir string) {
	imageCacheMu.Lock()
	defer imageCacheMu.Unlock()
	if imageDir == "" {
		clear(imageCache)
		return
	}
	delete(imageCache, imageDir)
}

// InvalidateImageCache drops this manager's cached image listing.
func (m *Manager) InvalidateImageCache() {
	if m == nil || m.cfg == nil {
		return
	}
	InvalidateImageCache(m.cfg.ImageDir)
}

func cachedImageNames(imageDir string) []string {
	imageCacheMu.Lock()
	defer imageCacheMu.Unlock()
	if e, ok := imageCache[imageDir]; ok && time.Since(e.at) < imageCacheTTL {
		return append([]string{}, e.names...)
	}
	names := listImagesIn(imageDir)
	imageCache[imageDir] = &imageCacheEntry{names: names, at: time.Now()}
	return append([]string{}, names...)
}

func listImagesIn(imageDir string) []string {
	entries, err := os.ReadDir(imageDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, ok := imageKind(filepath.Join(imageDir, e.Name())); ok {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// Images lists the images the daemon can boot.
func (m *Manager) Images() []string {
	if m == nil || m.cfg == nil {
		return nil
	}
	return cachedImageNames(m.cfg.ImageDir)
}

// ImagesIn lists the bootable images in an image directory: every subdirectory
// that holds a complete image. It is the same rule the daemon applies at run
// time, for callers that do not have a Manager yet.
func ImagesIn(imageDir string) []string { return cachedImageNames(imageDir) }

// ImageMetas reports each bootable image's meta.json overrides, keyed by the
// name Images reports. An image whose meta.json cannot be read is left out
// rather than reported as headless by accident. This is how the API tells the
// dashboard which images have no screen.
func (m *Manager) ImageMetas() map[string]ImageMeta {
	if m == nil || m.cfg == nil {
		return nil
	}
	dir := m.cfg.ImageDir
	imageCacheMu.Lock()
	if e, ok := imageCache[dir]; ok && e.metas != nil && time.Since(e.at) < imageCacheTTL {
		out := make(map[string]ImageMeta, len(e.metas))
		for k, v := range e.metas {
			out[k] = v
		}
		imageCacheMu.Unlock()
		return out
	}
	imageCacheMu.Unlock()

	names := m.Images()
	out := make(map[string]ImageMeta, len(names))
	for _, name := range names {
		r, err := m.resolveImage(name)
		if err != nil {
			continue
		}
		out[name] = r.meta
	}

	imageCacheMu.Lock()
	if e, ok := imageCache[dir]; ok && time.Since(e.at) < imageCacheTTL {
		stored := make(map[string]ImageMeta, len(out))
		for k, v := range out {
			stored[k] = v
		}
		e.metas = stored
	}
	imageCacheMu.Unlock()
	return out
}

// ValidImageName rejects anything that could step outside the images directory
// (or name a file rather than a directory). Exported because the image registry
// validates config names with the same rule the daemon applies at run time.
func ValidImageName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// resolveImage returns how to boot a named image, plus any per-image overrides.
func (m *Manager) resolveImage(name string) (resolved, error) {
	if !ValidImageName(name) {
		return resolved{}, fmt.Errorf("invalid image name %q", name)
	}
	dir := filepath.Join(m.cfg.ImageDir, name)
	// Belt and braces: whatever the name, the directory we read from must stay
	// inside ImageDir. A request-supplied name is not a path.
	if rel, err := filepath.Rel(m.cfg.ImageDir, dir); err != nil ||
		rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return resolved{}, fmt.Errorf("invalid image name %q", name)
	}
	kind, ok := imageKind(dir)
	if !ok {
		return resolved{}, fmt.Errorf("unknown image %q", name)
	}
	r := resolved{name: name, kind: kind}
	if b, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
		_ = json.Unmarshal(b, &r.meta)
	}
	if r.meta.Kind == "" {
		r.meta.Kind = kind
	}
	switch kind {
	case "iso":
		r.iso = filepath.Join(dir, "install.iso")
		r.disk = filepath.Join(dir, "disk.raw")
		if v := filepath.Join(dir, "efi-vars.fd"); fileExists(v) {
			r.vars = v
		}
		r.firmware = normalizeFirmware(r.meta.Firmware)
		r.arch = NormalizeArch(r.meta.Arch)
		r.diskSize = r.meta.DiskSizeBytes
		r.secureBoot = r.meta.SecureBoot
	case "efi":
		r.disk = filepath.Join(dir, "disk.raw")
		if v := filepath.Join(dir, "efi-vars.fd"); fileExists(v) {
			r.vars = v
		}
		r.firmware = "efi"
		r.arch = NormalizeArch(r.meta.Arch)
		r.secureBoot = r.meta.SecureBoot
	case "overlay":
		r.kernel = filepath.Join(dir, "vmlinux")
		r.initrd = filepath.Join(dir, "initramfs-overlay")
		r.squash = filepath.Join(dir, "rootfs.squashfs")
		r.arch = NormalizeArch(r.meta.Arch)
	}
	return r, nil
}

// normalizeFirmware maps meta.json spellings onto "efi"/"bios"/"".
func normalizeFirmware(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "efi", "uefi":
		return "efi"
	case "bios", "legacy":
		return "bios"
	default:
		return ""
	}
}

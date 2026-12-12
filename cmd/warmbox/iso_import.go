package main

// `warmbox image import <file-or-url> --name N [--disk-size 20G]
// [--firmware auto|efi|bios] [--sha256 HEX]` — install a user-supplied
// installer ISO as a bootable "iso" image: install.iso plus a sparse
// disk.raw install target and meta.json under <images>/<name>/.
//
// Registration (integrator, in cmd/warmbox/main.go — this file must not
// edit main.go):
//
//	In cmdImage's switch, add:
//
//	    case "import":
//	        cmdImageImport(args[1:])
//
//	In the Usage string in cmdImage's error path, change to
//	"Usage: warmbox image <build|pack|pull|list|import>", and in
//	usage() add:
//
//	  warmbox image import <file|url> --name NAME
//	                            Import an installer ISO as a bootable image
//	                            (--disk-size 20G, --firmware auto|efi|bios,
//	                            --sha256 HEX)

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"warmbox/internal/desktop"
)

// cmdImageImport is the `warmbox image import` subcommand.
func cmdImageImport(args []string) {
	fs := flag.NewFlagSet("image import", flag.ExitOnError)
	name := fs.String("name", "", "image name to install under (required)")
	diskSizeFlag := fs.String("disk-size", "20G", "install disk size, e.g. 20G (minimum 8G)")
	firmwareFlag := fs.String("firmware", "auto", "firmware: auto|efi|bios (default auto = probe)")
	shaFlag := fs.String("sha256", "", "expected sha256 of the ISO (verified when given)")
	rest := parseArgsAnywhere(fs, args)
	if len(rest) != 1 {
		fatal("Usage: warmbox image import <file|url> --name NAME [--disk-size 20G] [--firmware auto|efi|bios] [--sha256 HEX]")
	}
	if *name == "" {
		fatal("image import: --name is required")
	}
	if !desktop.ValidImageName(*name) {
		fatal("image import: invalid image name %q", *name)
	}
	src := rest[0]

	diskSize, err := isoImportParseSize(*diskSizeFlag)
	if err != nil {
		fatal("image import: --disk-size: %v", err)
	}
	const minDisk = int64(8) << 30
	if diskSize < minDisk {
		fatal("image import: --disk-size %s is below the 8G minimum", *diskSizeFlag)
	}
	firmwareWanted := strings.ToLower(strings.TrimSpace(*firmwareFlag))
	switch firmwareWanted {
	case "auto", "efi", "bios":
	default:
		fatal("image import: --firmware must be auto, efi or bios, got %q", *firmwareFlag)
	}

	imageDir := isoImportImageDir()
	destDir := filepath.Join(imageDir, *name)
	if _, err := os.Stat(destDir); err == nil {
		fatal("image import: image %q already exists at %s (remove it first)", *name, destDir)
	}
	if err := os.MkdirAll(imageDir, 0o755); err != nil {
		fatal("image import: %v", err)
	}

	// Stage everything in a sibling temp directory on the same
	// filesystem, then install with a single rename of that directory.
	staging, err := os.MkdirTemp(imageDir, "."+*name+".import-")
	if err != nil {
		fatal("image import: %v", err)
	}
	defer os.RemoveAll(staging)
	stagedISO := filepath.Join(staging, "install.iso")

	remote := strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://")
	if remote {
		if err := desktop.Download(src, stagedISO, *shaFlag, os.Stderr, nil); err != nil {
			fatal("image import: downloading %s: %v", src, err)
		}
	} else {
		if err := isoImportCopy(src, stagedISO); err != nil {
			fatal("image import: %v", err)
		}
		if *shaFlag != "" {
			got, err := desktop.SHA256File(stagedISO)
			if err != nil {
				fatal("image import: %v", err)
			}
			if !strings.EqualFold(got, *shaFlag) {
				fatal("image import: checksum mismatch:\n  got  %s\n  want %s", got, *shaFlag)
			}
		}
	}

	probe, err := desktop.ProbeISO(stagedISO)
	if err != nil {
		fatal("image import: %v", err)
	}
	for _, w := range probe.Warnings {
		fmt.Fprintf(os.Stderr, "image import: warning: %s\n", w)
	}

	firmware := probe.Firmware
	if firmwareWanted != "auto" {
		if probe.Firmware != firmwareWanted && probe.Arch != "unknown" {
			fatal("image import: --firmware %s does not match the probed firmware %s of %s", firmwareWanted, probe.Firmware, src)
		}
		firmware = firmwareWanted
	}

	// Cross-architecture is a hard refusal: this host cannot run the
	// other architecture's installer (darwin/arm64 refuses x86_64).
	hostArch := desktop.NormalizeArch(runtime.GOARCH)
	if probe.Arch != "" && probe.Arch != "unknown" && probe.Arch != hostArch {
		fatal("image import: ISO is for %s but this host is %s (cross-architecture images are not supported)", probe.Arch, hostArch)
	}
	if probe.Arch == "unknown" {
		fmt.Fprintf(os.Stderr, "image import: warning: could not determine ISO architecture; assuming it matches this host (%s)\n", hostArch)
	}

	st, err := os.Stat(stagedISO)
	if err != nil {
		fatal("image import: %v", err)
	}
	isoImportCheckFreeSpace(imageDir, st.Size()+(512<<20))

	if err := desktop.CreateSparseDisk(filepath.Join(staging, "disk.raw"), diskSize); err != nil {
		fatal("image import: creating install disk: %v", err)
	}
	meta := desktop.ImageMeta{
		Kind:          "iso",
		Arch:          probe.Arch,
		Firmware:      firmware,
		DiskSizeBytes: diskSize,
	}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		fatal("image import: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staging, "meta.json"), append(metaJSON, '\n'), 0o644); err != nil {
		fatal("image import: %v", err)
	}

	if err := os.Rename(staging, destDir); err != nil {
		fatal("image import: installing into %s: %v", destDir, err)
	}
	desktop.InvalidateImageCache(imageDir)
	fmt.Fprintf(os.Stderr, "imported %s as image %q (%s, firmware %s, disk %s)\n", src, *name, probe.Arch, firmware, *diskSizeFlag)
	fmt.Fprintf(os.Stderr, "  install: warmbox create --image %s\n", *name)
}

// isoImportImageDir matches the other image commands (desktop.DefaultConfig),
// with $WARMBOX_HOME honoured when set.
func isoImportImageDir() string {
	if home := os.Getenv("WARMBOX_HOME"); home != "" {
		return filepath.Join(home, "images")
	}
	return desktop.DefaultConfig().ImageDir
}

func isoImportCopy(src, dst string) error {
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

// isoImportParseSize parses "20G", "512M", or a plain byte count,
// mirroring the API server's parseSize.
func isoImportParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	up := strings.ToUpper(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(up, "T"):
		mult, s = 1<<40, s[:len(s)-1]
	case strings.HasSuffix(up, "G"):
		mult, s = 1<<30, s[:len(s)-1]
	case strings.HasSuffix(up, "M"):
		mult, s = 1<<20, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}

// isoImportCheckFreeSpace refuses when the image directory's
// filesystem cannot hold the staged ISO plus a 512 MiB margin (the
// install disk itself is sparse, so it is not counted). A failed
// statfs downgrades to a warning rather than blocking the import.
func isoImportCheckFreeSpace(dir string, need int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		fmt.Fprintf(os.Stderr, "image import: warning: could not check free space (%v)\n", err)
		return
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	if free < need {
		fatal("image import: not enough free space in %s: need %d bytes (ISO + 512MiB), have %d", dir, need, free)
	}
}

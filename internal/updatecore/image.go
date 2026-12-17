package updatecore

// Release image extraction (PLAN.md §3.17, M10): the release .img.zst is
// the canonical boot payload. It is decoded to a sparse scratch file and
// read with go-diskfs (MBR/GPT + FAT32); the kernel and the managed
// per-flavor files are extracted to scratch for staging.

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/klauspost/compress/zstd"
)

const maxDecompressedImageBytes = int64(2 << 30) // 2 GiB guard

// payloadFile is one managed boot-partition file extracted from the
// release image. Src is a scratch file; Rel is the target path relative
// to the boot partition root.
type payloadFile struct {
	Rel  string
	Src  string
	Size int64
}

// extractedImage is the kernel plus managed payload extracted from a
// release .img at scratch.
type extractedImage struct {
	KernelPath string
	KernelSize int64
	KernelRel  string
	Files      []payloadFile
}

// ImageArtifactName is the release artifact filename consumed by the
// updater (PLAN.md §3.17, M10): the compressed boot image.
func ImageArtifactName(ts, arch string) string {
	return "simplek8s." + ts + "." + arch + ".img.zst"
}

// extractImage decompresses imgSrc (.img.zst) to a sparse image in
// workDir and extracts the kernel plus the managed files for flavor.
// Only files present in the image are returned; an absent optional file
// is not an error and does not remove existing partition files. The
// kernel itself is required.
func extractImage(imgSrc, workDir, version, flavor string) (*extractedImage, error) {
	rawImage := filepath.Join(workDir, "release.img")
	if err := decompressImageSparse(imgSrc, rawImage); err != nil {
		return nil, fmt.Errorf("decompress image: %w", err)
	}
	defer os.Remove(rawImage)

	d, err := diskfs.Open(rawImage, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return nil, fmt.Errorf("open image: %w", err)
	}
	defer d.Close()

	kernelRel := path.Join("simplek8s", kernelStoredName(version, flavor))
	fs, err := findBootFilesystem(d, kernelRel)
	if err != nil {
		return nil, err
	}
	defer fs.Close()

	scratch := filepath.Join(workDir, "extracted")
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		return nil, err
	}

	out := &extractedImage{KernelRel: kernelRel}
	kernelSrc, kernelSize, err := extractFATFile(fs, kernelRel, scratch)
	if err != nil {
		return nil, fmt.Errorf("kernel %s: %w", kernelRel, err)
	}
	out.KernelPath = kernelSrc
	out.KernelSize = kernelSize

	for _, rel := range managedExtraFiles(flavor) {
		if err := appendIfPresent(fs, scratch, rel, &out.Files); err != nil {
			return nil, err
		}
	}
	if flavor != "x86-64" {
		overlays, err := listFATDir(fs, "overlays")
		if err != nil {
			return nil, fmt.Errorf("overlays: %w", err)
		}
		for _, rel := range overlays {
			if err := appendIfPresent(fs, scratch, rel, &out.Files); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// managedExtraFiles is the fixed-path allowlist per flavor (PLAN.md
// §3.17): only files in this list are synced; operator configs
// (config.txt, cmdline.txt, simplek8s.yaml, GRUB configs) are never
// copied. Installed GRUB/shim/MBR binaries are intentionally not on the
// list (M10 leaves the installed bootloader untouched); MOK.cer is
// synced independently.
func managedExtraFiles(flavor string) []string {
	if flavor == "x86-64" {
		return []string{"intel-ucode.img", "amd-ucode.img", "EFI/BOOT/MOK.cer"}
	}
	return []string{
		"bootcode.bin",
		"start.elf",
		"fixup.dat",
		"start4.elf",
		"fixup4.dat",
		"bcm2711-rpi-4-b.dtb",
		"bcm2712-rpi-5-b.dtb",
	}
}

// findBootFilesystem looks for a FAT filesystem in the image holding
// kernelRel (normally partition 1, the boot partition). It tries every
// partition reported by the table and falls back to a whole-disk FAT.
func findBootFilesystem(d *disk.Disk, kernelRel string) (filesystem.FileSystem, error) {
	if pt, err := d.GetPartitionTable(); err == nil && pt != nil {
		for _, p := range pt.GetPartitions() {
			fs, err := d.GetFilesystem(p.GetIndex())
			if err != nil {
				continue
			}
			if fs.Type() != filesystem.TypeFat32 && fs.Type() != filesystem.TypeFat16 && fs.Type() != filesystem.TypeFat12 {
				fs.Close()
				continue
			}
			if _, err := fs.Stat(kernelRel); err == nil {
				return fs, nil
			}
			fs.Close()
		}
	}
	if fs, err := d.GetFilesystem(0); err == nil {
		if _, err := fs.Stat(kernelRel); err == nil {
			return fs, nil
		}
		fs.Close()
	}
	return nil, fmt.Errorf("boot filesystem containing %s not found in image", kernelRel)
}

func appendIfPresent(fs filesystem.FileSystem, scratch, rel string, out *[]payloadFile) error {
	if _, err := fs.Stat(rel); err != nil {
		return nil
	}
	src, size, err := extractFATFile(fs, rel, scratch)
	if err != nil {
		return fmt.Errorf("file %s: %w", rel, err)
	}
	*out = append(*out, payloadFile{Rel: rel, Src: src, Size: size})
	return nil
}

func extractFATFile(fs filesystem.FileSystem, rel, scratch string) (string, int64, error) {
	if !safeRelPath(rel) {
		return "", 0, fmt.Errorf("unsafe path %q", rel)
	}
	f, err := fs.OpenFile(rel, os.O_RDONLY)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	dst := filepath.Join(scratch, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", 0, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(out, f)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	return dst, n, nil
}

// listFATDir recursively lists regular files under rel (relative names,
// slash-separated). A missing directory yields an empty list.
func listFATDir(fs filesystem.FileSystem, rel string) ([]string, error) {
	var out []string
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := fs.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if name == "" || name == "." || name == ".." {
				continue
			}
			if !safeRelPath(path.Join(dir, name)) {
				return fmt.Errorf("unsafe entry %q", path.Join(dir, name))
			}
			child := path.Join(dir, name)
			if e.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			out = append(out, child)
		}
		return nil
	}
	if _, err := fs.Stat(rel); err != nil {
		return nil, nil
	}
	if err := walk(rel); err != nil {
		return nil, err
	}
	return out, nil
}

func safeRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	clean := path.Clean(rel)
	return clean == rel && clean != ".." && !strings.HasPrefix(clean, "../")
}

// decompressImageSparse zstd-decodes src into dst, skipping all-zero
// chunks as holes so a mostly-empty 512 MiB FAT image takes only its
// real content in scratch and tmpfs.
func decompressImageSparse(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dec, err := zstd.NewReader(in)
	if err != nil {
		return fmt.Errorf("zstd reader: %w", err)
	}
	defer dec.Close()

	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	buf := make([]byte, 1<<20)
	var total int64
	for {
		n, rerr := dec.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if isAllZero(chunk) {
				if _, err := out.Seek(int64(n), io.SeekCurrent); err != nil {
					return err
				}
			} else if _, err := out.Write(chunk); err != nil {
				return err
			}
			total += int64(n)
			if total > maxDecompressedImageBytes {
				return fmt.Errorf("image exceeds %d bytes", maxDecompressedImageBytes)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("zstd decompress: %w", rerr)
		}
	}
	if err := out.Truncate(total); err != nil {
		return err
	}
	return out.Sync()
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

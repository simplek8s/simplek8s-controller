package updatecore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractImageX8664ManagedPayload(t *testing.T) {
	const (
		ts      = "202601010000"
		flavor  = "x86-64"
		kernel  = "simplek8s/simplek8s.202601010000.x86-64.efi"
		kernelC = "kernel-bytes"
	)
	raw := buildBootImage(t, map[string][]byte{
		kernel:                             []byte(kernelC),
		"intel-ucode.img":                  []byte("intel"),
		"amd-ucode.img":                    []byte("amd"),
		"EFI/BOOT/MOK.cer":                 []byte("mok"),
		"EFI/BOOT/grubx64.efi":             []byte("grub"),
		"EFI/BOOT/BOOTX64.EFI":             []byte("shim"),
		"grub/grub.cfg":                    []byte("config"),
		"simplek8s/simplek8s.yaml":         []byte("operator"),
		"simplek8s/simplek8s.yaml.example": []byte("example"),
	})
	work := t.TempDir()
	imgZst := filepath.Join(work, "img.zst")
	if err := os.WriteFile(imgZst, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	extracted, err := extractImage(imgZst, work, ts, flavor)
	if err != nil {
		t.Fatal(err)
	}
	if extracted.KernelRel != kernel {
		t.Fatalf("KernelRel = %q", extracted.KernelRel)
	}
	gotKernel, err := os.ReadFile(extracted.KernelPath)
	if err != nil || string(gotKernel) != kernelC {
		t.Fatalf("kernel = %q, err=%v", gotKernel, err)
	}
	got := map[string]string{}
	for _, f := range extracted.Files {
		b, err := os.ReadFile(f.Src)
		if err != nil {
			t.Fatal(err)
		}
		got[f.Rel] = string(b)
	}
	for rel, want := range map[string]string{
		"intel-ucode.img":  "intel",
		"amd-ucode.img":    "amd",
		"EFI/BOOT/MOK.cer": "mok",
	} {
		if got[rel] != want {
			t.Errorf("payload %s = %q, want %q", rel, got[rel], want)
		}
	}
	// GRUB/shim binaries and configs are not managed (M10): absent.
	for _, rel := range []string{
		"EFI/BOOT/grubx64.efi", "EFI/BOOT/BOOTX64.EFI", "grub/grub.cfg",
		"simplek8s/simplek8s.yaml",
	} {
		if _, ok := got[rel]; ok {
			t.Errorf("unexpected managed file %s", rel)
		}
	}
}

func TestExtractImageOptionalAbsentAndRpiOverlays(t *testing.T) {
	const (
		ts     = "202601010000"
		flavor = "rpi4"
		kernel = "simplek8s/simplek8s.202601010000.rpi4.efi"
	)
	raw := buildBootImage(t, map[string][]byte{
		kernel:                          []byte("rpi-kernel"),
		"bootcode.bin":                  []byte("bootcode"),
		"start4.elf":                    []byte("start4"),
		"fixup4.dat":                    []byte("fixup4"),
		"bcm2711-rpi-4-b.dtb":           []byte("dtb"),
		"overlays/vc4-kms-v3d.dtbo":     []byte("overlay1"),
		"overlays/rpi-poe-plus.dtbo":    []byte("overlay2"),
		"overlays/operator-custom.dtbo": []byte("custom"),
		"config.txt":                    []byte("config"),
		"cmdline.txt":                   []byte("cmdline"),
		"simplek8s.yaml":                []byte("yaml"),
	})
	work := t.TempDir()
	imgZst := filepath.Join(work, "img.zst")
	if err := os.WriteFile(imgZst, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	extracted, err := extractImage(imgZst, work, ts, flavor)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range extracted.Files {
		got[f.Rel] = true
	}
	for _, want := range []string{
		"bootcode.bin", "start4.elf", "fixup4.dat", "bcm2711-rpi-4-b.dtb",
		"overlays/vc4-kms-v3d.dtbo", "overlays/rpi-poe-plus.dtbo",
		"overlays/operator-custom.dtbo",
	} {
		if !got[want] {
			t.Errorf("missing extracted %s", want)
		}
	}
	for _, skipped := range []string{"config.txt", "cmdline.txt", "simplek8s.yaml"} {
		if got[skipped] {
			t.Errorf("operator file %s must not be extracted as managed", skipped)
		}
	}

	// x86 image without microcode/mok: only the kernel, no error.
	rawX := buildBootImage(t, map[string][]byte{
		"simplek8s/simplek8s.202601010000.x86-64.efi": []byte("k"),
	})
	imgX := filepath.Join(work, "x86.img.zst")
	if err := os.WriteFile(imgX, zstdCompress(t, rawX), 0o644); err != nil {
		t.Fatal(err)
	}
	ex, err := extractImage(imgX, t.TempDir(), ts, "x86-64")
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.Files) != 0 {
		t.Fatalf("unexpected optional files: %+v", ex.Files)
	}
}

func TestExtractImageMissingKernelFails(t *testing.T) {
	raw := buildBootImage(t, map[string][]byte{"intel-ucode.img": []byte("intel")})
	work := t.TempDir()
	imgZst := filepath.Join(work, "img.zst")
	if err := os.WriteFile(imgZst, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractImage(imgZst, work, "202601010000", "x86-64"); err == nil {
		t.Fatal("extractImage = no error without kernel")
	}
}

func TestDecompressImageSparse(t *testing.T) {
	raw := make([]byte, 1<<20)
	copy(raw[512:], []byte("data"))
	raw = append(raw, make([]byte, 2<<20)...)
	work := t.TempDir()
	src := filepath.Join(work, "in.zst")
	dst := filepath.Join(work, "out.img")
	if err := os.WriteFile(src, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := decompressImageSparse(src, dst); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != int64(len(raw)) {
		t.Fatalf("size = %d, want %d", st.Size(), len(raw))
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got[512:516]) != "data" {
		t.Fatalf("payload mismatch at 512: %q", got[512:516])
	}
}

func TestExtractImageGPTBootFilesystem(t *testing.T) {
	const (
		ts     = "202601010000"
		flavor = "rpi5"
	)
	raw := buildGPTBootImage(t, map[string][]byte{
		"simplek8s/simplek8s.202601010000.rpi5.efi": []byte("rpi5-kernel"),
		"bootcode.bin":              []byte("bootcode"),
		"bcm2712-rpi-5-b.dtb":       []byte("dtb"),
		"overlays/vc4-kms-v3d.dtbo": []byte("overlay"),
	})
	work := t.TempDir()
	imgZst := filepath.Join(work, "img.zst")
	if err := os.WriteFile(imgZst, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	ex, err := extractImage(imgZst, work, ts, flavor)
	if err != nil {
		t.Fatal(err)
	}
	if ex.KernelSize == 0 || len(ex.Files) != 3 {
		t.Fatalf("extracted = %+v", ex)
	}
}

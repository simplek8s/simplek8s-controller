package updatecore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKernelNaming(t *testing.T) {
	if got := kernelStoredName("202601010000", "x86-64"); got != "simplek8s.202601010000.x86-64.efi" {
		t.Fatalf("kernelStoredName = %q", got)
	}
	if got := ImageArtifactName("202601010000", "x86-64"); got != "simplek8s.202601010000.x86-64.img.zst" {
		t.Fatalf("ImageArtifactName = %q", got)
	}
	if ts, ok := versionFromStoredKernel("simplek8s.202601010000.x86-64.efi"); !ok || ts != "202601010000" {
		t.Fatalf("versionFromStoredKernel = %q, %v", ts, ok)
	}
	if _, ok := versionFromStoredKernel("simplek8s.202601010000.x86-64.img"); ok {
		t.Fatal("versionFromStoredKernel matched a non-kernel file")
	}
}

func TestListPartitionVersions(t *testing.T) {
	root := t.TempDir()
	dir := "simplek8s"
	for _, ts := range []string{"202601010000", "202603010000", "202602010000"} {
		writeRel(t, root, dir+"/"+kernelStoredName(ts, "x86-64"), "k")
	}
	writeRel(t, root, dir+"/info.json", "{}") // non-kernel, ignored
	got, err := listPartitionVersions(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"202601010000", "202602010000", "202603010000"}
	if len(got) != len(want) {
		t.Fatalf("listPartitionVersions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("listPartitionVersions = %v, want %v", got, want)
		}
	}
}

func TestProtectedSetIncludesRunningVersionAndDefault(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, syslinuxConfigRel, "DEFAULT simplek8s.202602010000.x86-64\n\nLABEL simplek8s.202602010000.x86-64\n KERNEL /simplek8s/simplek8s.202602010000.x86-64.efi\n")
	req := StageRequest{
		Version:    "202603010000",
		Running:    "202601010000",
		Bootloader: BootloaderSyslinux,
	}
	p := protectedSet(req, root)
	for _, ts := range []string{"202601010000", "202602010000", "202603010000"} {
		if !p[ts] {
			t.Fatalf("protectedSet missing %v: %v", ts, p)
		}
	}
}

func TestProtectedSetIncludesProtect(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, syslinuxConfigRel, "DEFAULT simplek8s.202602010000.x86-64\n\nLABEL simplek8s.202602010000.x86-64\n KERNEL /simplek8s/simplek8s.202602010000.x86-64.efi\n")
	req := StageRequest{
		Version:    "202603010000",
		Running:    "202602010000",
		Bootloader: BootloaderSyslinux,
		Protect:    []string{"202601010000", ""},
	}
	p := protectedSet(req, root)
	for _, ts := range []string{"202601010000", "202602010000", "202603010000"} {
		if !p[ts] {
			t.Fatalf("protectedSet missing %v: %v", ts, p)
		}
	}
	if p[""] {
		t.Fatal("empty Protect entry must be ignored")
	}
}

// serveImage builds a boot image with the kernel plus extra files and
// serves its zstd form as the release image artifact.
func serveImage(t *testing.T, ts, arch string, extra map[string][]byte) (srv *httptest.Server, artifact, checksum, kernel string) {
	t.Helper()
	kernel = "kernel-image-bytes"
	files := map[string][]byte{
		"simplek8s/" + kernelStoredName(ts, arch): []byte(kernel),
	}
	for rel, data := range extra {
		files[rel] = data
	}
	raw := buildBootImage(t, files)
	zst := zstdCompress(t, raw)
	artifact = ImageArtifactName(ts, arch)
	sum := sha256Hex(zst)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+artifact {
			w.Write(zst)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, artifact, sum, kernel
}

func sha256Hex(b []byte) string {
	sum := sha256Sum(b)
	return hexEncode(sum[:])
}

// small aliases to avoid extra imports in every fixture call.
func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }
func hexEncode(b []byte) string   { return hex.EncodeToString(b) }

// TestStagePartitionEndToEnd runs the full staging flow against an
// httptest release image: download+verify, image extraction, kernel +
// managed payload write, bootloader entry, and idempotency.
func TestStagePartitionEndToEnd(t *testing.T) {
	const (
		ts   = "202601010000"
		arch = "x86-64"
	)
	srv, artifact, checksum, kernel := serveImage(t, ts, arch, map[string][]byte{
		"intel-ucode.img":  []byte("new-intel"),
		"amd-ucode.img":    []byte("new-amd"),
		"EFI/BOOT/MOK.cer": []byte("new-mok"),
	})
	partRoot := t.TempDir()
	writeRel(t, partRoot, syslinuxConfigRel, "TIMEOUT 20\nDEFAULT old\n")
	// Operator/installed files that must not be overwritten.
	writeRel(t, partRoot, "EFI/BOOT/grubx64.efi", "keep-grub")
	writeRel(t, partRoot, "simplek8s/simplek8s.yaml", "keep-yaml")
	dir := "simplek8s"
	workDir := t.TempDir()

	req := StageRequest{
		Version:      ts,
		Arch:         arch,
		Checksum:     checksum,
		ArtifactFile: artifact,
		RepoBase:     srv.URL,
		Preserve:     2,
		Running:      "",
		Bootloader:   BootloaderSyslinux,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, workDir); err != nil {
		t.Fatal(err)
	}

	storedPath := filepath.Join(partRoot, dir, kernelStoredName(ts, arch))
	got, err := os.ReadFile(storedPath)
	if err != nil {
		t.Fatalf("stored kernel missing: %v", err)
	}
	if string(got) != kernel {
		t.Fatalf("stored kernel content = %q, want %q", got, kernel)
	}
	for rel, want := range map[string]string{
		"intel-ucode.img":  "new-intel",
		"amd-ucode.img":    "new-amd",
		"EFI/BOOT/MOK.cer": "new-mok",
	} {
		b, err := os.ReadFile(filepath.Join(partRoot, rel))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q, err=%v; want %q", rel, b, err, want)
		}
	}
	if got := readRel(t, partRoot, "EFI/BOOT/grubx64.efi"); got != "keep-grub" {
		t.Fatalf("grub binary must not be touched: %q", got)
	}
	if got := readRel(t, partRoot, "simplek8s/simplek8s.yaml"); got != "keep-yaml" {
		t.Fatalf("operator yaml must not be touched: %q", got)
	}

	wantKernel := "/" + filepath.Join(dir, kernelStoredName(ts, arch))
	if def := GetBootloaderDefault(BootloaderSyslinux, partRoot); def != wantKernel {
		t.Fatalf("bootloader default = %q, want %q", def, wantKernel)
	}
	cfg := readRel(t, partRoot, syslinuxConfigRel)
	if !strings.Contains(cfg, " INITRD /intel-ucode.img,/amd-ucode.img\n") {
		t.Fatalf("new syslinux entry missing combined INITRD line:\n%s", cfg)
	}
	if n := strings.Count(cfg, "INITRD"); n != 1 {
		t.Fatalf("INITRD line count = %d, want 1:\n%s", n, cfg)
	}

	// Scratch files are cleaned up.
	if e, _ := os.ReadDir(workDir); len(e) != 0 {
		t.Fatalf("scratch dir not cleaned: %v", e)
	}

	// Idempotency: staging the same version again is a no-op success.
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, workDir); err != nil {
		t.Fatalf("second stagePartition: %v", err)
	}
}

func TestStagePartitionGrubEndToEnd(t *testing.T) {
	const (
		ts   = "202601010000"
		arch = "x86-64"
	)
	srv, artifact, checksum, kernel := serveImage(t, ts, arch, map[string][]byte{
		"intel-ucode.img": []byte("intel"),
		"amd-ucode.img":   []byte("amd"),
	})
	partRoot := t.TempDir()
	writeRel(t, partRoot, grubConfigRel, "set default=old\nset timeout=5\n")
	dir := "simplek8s"
	workDir := t.TempDir()

	req := StageRequest{
		Version:      ts,
		Arch:         arch,
		Checksum:     checksum,
		ArtifactFile: artifact,
		RepoBase:     srv.URL,
		Preserve:     2,
		Running:      "",
		Bootloader:   BootloaderGrub,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, workDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(partRoot, dir, kernelStoredName(ts, arch)))
	if err != nil || string(got) != kernel {
		t.Fatalf("stored kernel = %q, err=%v", got, err)
	}
	wantKernel := "/" + filepath.Join(dir, kernelStoredName(ts, arch))
	if def := GetBootloaderDefault(BootloaderGrub, partRoot); def != wantKernel {
		t.Fatalf("bootloader default = %q, want %q", def, wantKernel)
	}
	cfg := readRel(t, partRoot, grubConfigRel)
	if !strings.Contains(cfg, "\tinitrd /intel-ucode.img /amd-ucode.img\n") {
		t.Fatalf("new grub entry missing initrd line:\n%s", cfg)
	}
	for _, f := range []string{"intel-ucode.img", "amd-ucode.img"} {
		if !fileExists(filepath.Join(partRoot, f)) {
			t.Fatalf("microcode file %s missing after staging", f)
		}
	}
}

func TestStagePayloadPresenceBasedAndIdempotent(t *testing.T) {
	const (
		ts   = "202601010000"
		arch = "x86-64"
	)
	partRoot := t.TempDir()
	writeRel(t, partRoot, grubConfigRel, "set default=old\nset timeout=5\n")
	dir := "simplek8s"
	workDir := t.TempDir()
	// Existing microcode from an earlier dev release. A stable image
	// without microcode must not delete it; grub.cfg entry still uses it.
	writeRel(t, partRoot, "intel-ucode.img", "old-intel")
	writeRel(t, partRoot, dir+"/"+kernelStoredName(ts, arch), "kernel-image-bytes")

	srv, artifact, checksum, _ := serveImage(t, ts, arch, nil)
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: checksum, ArtifactFile: artifact,
		RepoBase: srv.URL, Preserve: 2, Bootloader: BootloaderGrub,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, workDir); err != nil {
		t.Fatal(err)
	}
	if got := readRel(t, partRoot, "intel-ucode.img"); got != "old-intel" {
		t.Fatalf("absent microcode must not delete existing: %q", got)
	}
	cfg := readRel(t, partRoot, grubConfigRel)
	if !strings.Contains(cfg, "\tinitrd /intel-ucode.img\n") {
		t.Fatalf("entry should reference existing microcode only:\n%s", cfg)
	}

	// Re-stage with a new payload even though the kernel already exists:
	// payload files must still be synced (no early skip).
	srv2, artifact2, checksum2, _ := serveImage(t, ts, arch, map[string][]byte{
		"intel-ucode.img":  []byte("new-intel"),
		"EFI/BOOT/MOK.cer": []byte("new-mok"),
	})
	req2 := req
	req2.Checksum = checksum2
	req2.ArtifactFile = artifact2
	req2.RepoBase = srv2.URL
	if err := stagePartition(context.Background(), srv2.Client(), discardLogger{}, req2, partRoot, dir, workDir); err != nil {
		t.Fatal(err)
	}
	if got := readRel(t, partRoot, "intel-ucode.img"); got != "new-intel" {
		t.Fatalf("microcode not updated on re-stage: %q", got)
	}
	if got := readRel(t, partRoot, "EFI/BOOT/MOK.cer"); got != "new-mok" {
		t.Fatalf("MOK.cer not synced: %q", got)
	}
}

func TestStagePartitionChecksumMismatchFails(t *testing.T) {
	const (
		ts   = "202601010000"
		arch = "x86-64"
	)
	artifact := ImageArtifactName(ts, arch)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zstdCompress(t, buildBootImage(t, map[string][]byte{
			"simplek8s/" + kernelStoredName(ts, arch): []byte("kernel"),
		})))
	}))
	defer srv.Close()

	partRoot := t.TempDir()
	writeRel(t, partRoot, syslinuxConfigRel, "DEFAULT old\n")
	dir := "simplek8s"

	req := StageRequest{
		Version:      ts,
		Arch:         arch,
		Checksum:     "wrong",
		ArtifactFile: artifact,
		RepoBase:     srv.URL,
		Bootloader:   BootloaderSyslinux,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, t.TempDir()); err == nil {
		t.Fatal("stagePartition = no error on checksum mismatch")
	}
	if fileExists(filepath.Join(partRoot, dir, kernelStoredName(ts, arch))) {
		t.Fatal("kernel was written despite checksum mismatch")
	}
}

func TestStageInvalidImageFailsBeforeWriting(t *testing.T) {
	const ts, arch = "202601010000", "x86-64"
	bad := zstdCompress(t, []byte("not an image"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bad)
	}))
	defer srv.Close()
	partRoot := t.TempDir()
	writeRel(t, partRoot, grubConfigRel, "set default=old\n")
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: sha256Hex(bad),
		ArtifactFile: ImageArtifactName(ts, arch), RepoBase: srv.URL,
		Bootloader: BootloaderGrub,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, "simplek8s", t.TempDir()); err == nil {
		t.Fatal("stagePartition = no error for invalid image")
	}
	if _, err := os.Stat(filepath.Join(partRoot, "simplek8s")); !os.IsNotExist(err) {
		t.Fatal("invalid image wrote to the partition")
	}
}

func TestStagePartitionPurgeKeepsForeignFlavor(t *testing.T) {
	const (
		running = "202603030000"
		newV    = "202604040404"
		arch    = "x86-64"
	)
	srv, artifact, checksum, _ := serveImage(t, newV, arch, nil)
	partRoot := t.TempDir()
	dir := "simplek8s"
	for _, f := range []string{
		"simplek8s.202601010000.x86-64.efi",
		"simplek8s.202602020000.x86-64.efi",
		"simplek8s.202605050505.rpi4.efi", // foreign AND newest
		"simplek8s." + running + ".x86-64.efi",
	} {
		writeRel(t, partRoot, filepath.Join(dir, f), "old-kernel")
	}
	writeRel(t, partRoot, syslinuxConfigRel,
		"DEFAULT simplek8s."+running+".x86-64\n\nLABEL simplek8s.202601010000.x86-64\n KERNEL /simplek8s/simplek8s.202601010000.x86-64.efi\n")
	workDir := t.TempDir()

	total, free, _, err := PathInfo(partRoot)
	if err != nil {
		t.Fatal(err)
	}
	maxUsage := int(100 - (100*(free+1))/total)
	if maxUsage <= 2 || maxUsage >= 100 {
		t.Skipf("cannot force purge on this filesystem (total=%d free=%d)", total, free)
	}
	maxUsage -= 2

	req := StageRequest{
		Version:         newV,
		Arch:            arch,
		Checksum:        checksum,
		ArtifactFile:    artifact,
		RepoBase:        srv.URL,
		Preserve:        0,
		MaxPercentUsage: maxUsage,
		Running:         running,
		Bootloader:      BootloaderSyslinux,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, workDir); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"simplek8s.202605050505.rpi4.efi",
		"simplek8s." + running + ".x86-64.efi",
		"simplek8s." + newV + ".x86-64.efi",
	} {
		if !fileExists(filepath.Join(partRoot, dir, f)) {
			t.Errorf("file %s missing, want present", f)
		}
	}
	if fileExists(filepath.Join(partRoot, dir, "simplek8s.202601010000.x86-64.efi")) {
		t.Error("unprotected old x86-64 file must be purged")
	}
}

func TestStagePartitionRpiEndToEnd(t *testing.T) {
	const (
		ts     = "202601010000"
		flavor = "rpi4"
	)
	files := map[string][]byte{
		"simplek8s/" + kernelStoredName(ts, flavor): []byte("rpi-kernel"),
		"bootcode.bin":                 []byte("new-bootcode"),
		"start4.elf":                   []byte("new-start4"),
		"fixup4.dat":                   []byte("new-fixup4"),
		"bcm2711-rpi-4-b.dtb":          []byte("new-dtb"),
		"overlays/vc4-kms-v3d.dtbo":    []byte("new-overlay"),
		"overlays/operator-extra.dtbo": []byte("new-operator-overlay"),
		"config.txt":                   []byte("IMAGE CONFIG MUST NOT BE COPIED"),
		"cmdline.txt":                  []byte("IMAGE CMDLINE MUST NOT BE COPIED"),
		"simplek8s.yaml":               []byte("IMAGE YAML MUST NOT BE COPIED"),
	}
	raw := buildBootImage(t, files)
	zst := zstdCompress(t, raw)
	artifact := ImageArtifactName(ts, flavor)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+artifact {
			w.Write(zst)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	partRoot := t.TempDir()
	writeRel(t, partRoot, rpiConfigRel, "boot_delay=1\nkernel=old.kernel\n")
	writeRel(t, partRoot, "cmdline.txt", "operator-cmdline")
	writeRel(t, partRoot, "simplek8s.yaml", "operator-yaml")
	writeRel(t, partRoot, "overlays/operator-extra.dtbo", "old-operator")
	writeRel(t, partRoot, "overlays/only-operator.dtbo", "keep-me")
	dir := "simplek8s"
	req := StageRequest{
		Version: ts, Arch: flavor, Checksum: sha256Hex(zst), ArtifactFile: artifact,
		RepoBase: srv.URL, Preserve: 2, Bootloader: BootloaderRpi,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, dir, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{
		"bootcode.bin":                 "new-bootcode",
		"start4.elf":                   "new-start4",
		"fixup4.dat":                   "new-fixup4",
		"bcm2711-rpi-4-b.dtb":          "new-dtb",
		"overlays/vc4-kms-v3d.dtbo":    "new-overlay",
		"overlays/operator-extra.dtbo": "new-operator-overlay",
		"overlays/only-operator.dtbo":  "keep-me",
		"cmdline.txt":                  "operator-cmdline",
		"simplek8s.yaml":               "operator-yaml",
	} {
		if got := readRel(t, partRoot, rel); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	cfg := readRel(t, partRoot, rpiConfigRel)
	if !strings.Contains(cfg, "kernel=/simplek8s/"+kernelStoredName(ts, flavor)) {
		t.Fatalf("config.txt kernel line not updated:\n%s", cfg)
	}
	if !strings.Contains(cfg, "boot_delay=1") {
		t.Fatalf("config.txt operator line lost:\n%s", cfg)
	}
}

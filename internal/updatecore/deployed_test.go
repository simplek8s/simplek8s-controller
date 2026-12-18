package updatecore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeployedMarkerRoundTrip(t *testing.T) {
	partRoot := t.TempDir()
	if sum, err := readDeployedChecksum(partRoot); err != nil || sum != "" {
		t.Fatalf("absent marker = (%q, %v), want (\"\", nil)", sum, err)
	}
	req := StageRequest{Version: "202601010000", Arch: "x86-64", Checksum: "abc123"}
	if err := writeDeployedMarker(partRoot, req); err != nil {
		t.Fatal(err)
	}
	if sum, err := readDeployedChecksum(partRoot); err != nil || sum != "abc123" {
		t.Fatalf("marker = (%q, %v), want (abc123, nil)", sum, err)
	}
	if err := os.WriteFile(deployedMarkerPath(partRoot), []byte("malformed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if sum, err := readDeployedChecksum(partRoot); err != nil || sum != "" {
		t.Fatalf("malformed marker = (%q, %v), want (\"\", nil)", sum, err)
	}
}

func TestStageDeployedMarkerSkipsPayloadSyncAndRepoints(t *testing.T) {
	const ts, arch = "202601010000", "x86-64"
	partRoot := t.TempDir()
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: "abc123",
		ArtifactFile: ImageArtifactName(ts, arch),
		RepoBase:     "http://127.0.0.1:1",
		Bootloader:   BootloaderGrub,
	}
	writeRel(t, partRoot, grubConfigRel, "set default=old\nset timeout=5\n")
	storedRel := filepath.Join("simplek8s", kernelStoredName(ts, arch))
	writeRel(t, partRoot, storedRel, "already-staged")
	writeRel(t, partRoot, "intel-ucode.img", "intel")
	writeRel(t, partRoot, "amd-ucode.img", "amd")
	if err := writeDeployedMarker(partRoot, req); err != nil {
		t.Fatal(err)
	}
	if err := stagePartition(context.Background(), nil, discardLogger{}, req, partRoot, "simplek8s", t.TempDir()); err != nil {
		t.Fatalf("stagePartition = %v, want skip without network", err)
	}
	if got := readRel(t, partRoot, storedRel); got != "already-staged" {
		t.Fatalf("staged kernel changed: %q", got)
	}
	wantDefault := "/" + storedRel
	if got := GetBootloaderDefault(BootloaderGrub, partRoot); got != wantDefault {
		t.Fatalf("default = %q, want %q (repoint after --next-kernel=false)", got, wantDefault)
	}
	cfg := readRel(t, partRoot, grubConfigRel)
	if !strings.Contains(cfg, "\tinitrd /intel-ucode.img /amd-ucode.img\n") {
		t.Fatalf("grub entry missing early microcode initrd:\n%s", cfg)
	}
}

func TestStageFailedPayloadInvalidatesMarker(t *testing.T) {
	const ts, arch = "202601010000", "x86-64"
	srv, artifact, checksum, _ := serveImage(t, ts, arch, map[string][]byte{
		"intel-ucode.img": []byte("new-intel"),
	})
	partRoot := t.TempDir()
	writeRel(t, partRoot, grubConfigRel, "set default=old\nset timeout=5\n")
	writeRel(t, partRoot, deployedMarkerName, "old x86-64 deadbeef\n")
	// Block the payload write after the kernel has already been written.
	if err := os.MkdirAll(filepath.Join(partRoot, "intel-ucode.img"), 0o755); err != nil {
		t.Fatal(err)
	}
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: checksum, ArtifactFile: artifact,
		RepoBase: srv.URL, Preserve: 2, Bootloader: BootloaderGrub,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, "simplek8s", t.TempDir()); err == nil {
		t.Fatal("stagePartition = no error with blocked payload write")
	}
	if _, err := os.Stat(deployedMarkerPath(partRoot)); !os.IsNotExist(err) {
		t.Fatalf("deployed marker survived a failed stage: err=%v", err)
	}
	if err := os.RemoveAll(filepath.Join(partRoot, "intel-ucode.img")); err != nil {
		t.Fatal(err)
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, partRoot, "simplek8s", t.TempDir()); err != nil {
		t.Fatalf("retry stagePartition: %v", err)
	}
	if got := readRel(t, partRoot, "intel-ucode.img"); got != "new-intel" {
		t.Fatalf("payload = %q, want new-intel", got)
	}
	if got, err := readDeployedChecksum(partRoot); err != nil || got != checksum {
		t.Fatalf("marker = (%q, %v), want (%s, nil)", got, err, checksum)
	}
}

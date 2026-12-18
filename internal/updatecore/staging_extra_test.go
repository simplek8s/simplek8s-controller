package updatecore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestStageDryRunBranches(t *testing.T) {
	// Fresh partition: kernel dir absent and NoRepoint with payload.
	part := t.TempDir()
	req := StageRequest{
		Version: "202601010000", Arch: "x86-64", Bootloader: BootloaderSyslinux,
		NoRepoint: true, Preserve: 2,
	}
	if err := stageDryRun(discardLogger{}, req, part, "simplek8s", "stored", 100, []payloadFile{{Rel: "x", Size: 10}}); err != nil {
		t.Fatalf("fresh dry run: %v", err)
	}

	// Non-dry-run style branch with actual kernels and a forced room purge.
	writeRel(t, part, "simplek8s/"+kernelStoredName("202501010000", "x86-64"), "old")
	_, free, _, err := PathInfo(part)
	if err != nil {
		t.Fatal(err)
	}
	req.NoRepoint = false
	if err := stageDryRun(discardLogger{}, req, part, "simplek8s", "stored", int64(free)+1024, nil); err != nil {
		t.Fatalf("room dry run: %v", err)
	}
}

func TestStageDryRunPathAndListingErrors(t *testing.T) {
	if err := stageDryRun(discardLogger{}, StageRequest{}, filepath.Join(t.TempDir(), "missing"), "simplek8s", "s", 1, nil); err == nil {
		t.Fatal("want PathInfo error")
	}
	part := t.TempDir()
	if err := os.WriteFile(filepath.Join(part, "simplek8s"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := stageDryRun(discardLogger{}, StageRequest{}, part, "simplek8s", "s", 1, nil); err == nil {
		t.Fatal("want listKernels error for non-directory kernel dir")
	}
}

func TestEnsureStagingCapacityBranches(t *testing.T) {
	if err := ensureStagingCapacity(filepath.Join(t.TempDir(), "missing"), "simplek8s", "x86-64", "v", nil, 1); err == nil {
		t.Fatal("want PathInfo error")
	}

	part := t.TempDir()
	_, free, _, err := PathInfo(part)
	if err != nil {
		t.Fatal(err)
	}
	need := int64(free) + 1
	// Kernel dir absent: listKernels fails inside the capacity path.
	if err := ensureStagingCapacity(part, "simplek8s", "x86-64", "v", nil, need); err == nil {
		t.Fatal("want listKernels error")
	}

	// Deleting all kernels is still not enough: fails closed.
	writeRel(t, part, "simplek8s/"+kernelStoredName("202501010000", "x86-64"), "old")
	if err := ensureStagingCapacity(part, "simplek8s", "x86-64", "v", nil, int64(free)+(1<<40)); err == nil {
		t.Fatal("want not-enough-space error")
	}
}

func TestEnsureStagingCapacityPurgesForRoom(t *testing.T) {
	part := t.TempDir()
	big := make([]byte, 1<<20)
	writeRel(t, part, "simplek8s/"+kernelStoredName("202501010000", "x86-64"), string(big))
	_, free, _, err := PathInfo(part)
	if err != nil {
		t.Fatal(err)
	}
	need := int64(free) + 512*1024
	if err := ensureStagingCapacity(part, "simplek8s", "x86-64", "v", map[string]bool{}, need); err != nil {
		t.Fatalf("capacity purge: %v", err)
	}
	if fileExists(filepath.Join(part, "simplek8s", kernelStoredName("202501010000", "x86-64"))) {
		t.Fatal("old kernel should have been purged for room")
	}
}

func TestMarkerAndStageAlreadyDeployedErrors(t *testing.T) {
	part := t.TempDir()
	marker := deployedMarkerPath(part)
	if err := os.Mkdir(marker, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := stageAlreadyDeployed(part, filepath.Join(part, "k"), StageRequest{}); err == nil {
		t.Fatal("want deployed marker read error")
	}
	if err := os.WriteFile(filepath.Join(marker, "child"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := invalidateDeployedMarker(part); err == nil {
		t.Fatal("want deployed marker remove error")
	}
	if _, err := stageAlreadyDeployed(part, filepath.Join(part, "k"), StageRequest{}); err == nil {
		t.Fatal("want marker read error for directory")
	}
}

func TestDownloadAndExtractReleaseDefaultArtifactAndCleanup(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	req := StageRequest{Version: "202601010000", Arch: "x86-64", RepoBase: srv.URL, Checksum: "bad"}
	if _, _, err := downloadAndExtractRelease(context.Background(), srv.Client(), discardLogger{}, req, "stored", t.TempDir()); err == nil {
		t.Fatal("want download failure with default artifact name")
	}

	const ts, arch = "202601010000", "x86-64"
	rsrv, artifact, checksum, _ := serveImage(t, ts, arch, map[string][]byte{
		"intel-ucode.img": []byte("intel"),
	})
	work := t.TempDir()
	req = StageRequest{
		Version: ts, Arch: arch, Checksum: checksum, ArtifactFile: artifact,
		RepoBase: rsrv.URL,
	}
	img, cleanup, err := downloadAndExtractRelease(context.Background(), rsrv.Client(), discardLogger{}, req, "stored", work)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if img == nil || cleanup == nil || len(img.Files) != 1 {
		t.Fatalf("img = %+v", img)
	}
	cleanup()
	if fileExists(filepath.Join(work, artifact)) || fileExists(filepath.Join(work, "extracted")) {
		t.Fatal("cleanup did not remove scratch files")
	}
}

func TestWriteStagedPayloadErrorsAndSetStagedDefault(t *testing.T) {
	part := t.TempDir()
	if err := os.WriteFile(filepath.Join(part, "simplek8s"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	img := &extractedImage{KernelPath: "/tmp/k"}
	if err := writeStagedPayload(part, "simplek8s", "stored", filepath.Join(part, "simplek8s", "stored"), img, discardLogger{}, "v"); err == nil {
		t.Fatal("want kernel dir mkdir error")
	}

	part2 := t.TempDir()
	img = &extractedImage{KernelPath: filepath.Join(part2, "missing-kernel")}
	if err := writeStagedPayload(part2, "simplek8s", "stored", filepath.Join(part2, "simplek8s", "stored"), img, discardLogger{}, "v"); err == nil {
		t.Fatal("want kernel copy error")
	}

	part3 := t.TempDir()
	ksrc := filepath.Join(t.TempDir(), "kernel")
	if err := os.WriteFile(ksrc, []byte("kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(part3, "blocker"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	img = &extractedImage{
		KernelPath: ksrc,
		Files:      []payloadFile{{Rel: "blocker/x", Src: ksrc, Size: 1}},
	}
	if err := writeStagedPayload(part3, "simplek8s", "stored", filepath.Join(part3, "simplek8s", "stored"), img, discardLogger{}, "v"); err == nil {
		t.Fatal("want payload mkdir error")
	}

	part4 := t.TempDir()
	img = &extractedImage{
		KernelPath: ksrc,
		Files:      []payloadFile{{Rel: "ok/x", Src: filepath.Join(part4, "missing-src"), Size: 1}},
	}
	if err := writeStagedPayload(part4, "simplek8s", "stored", filepath.Join(part4, "simplek8s", "stored"), img, discardLogger{}, "v"); err == nil {
		t.Fatal("want payload copy error")
	}

	if got := totalPayloadSize(&extractedImage{KernelSize: 3, Files: []payloadFile{{Size: 4}}}); got != 7 {
		t.Fatalf("totalPayloadSize = %d, want 7", got)
	}
	if err := setStagedDefault(StageRequest{Bootloader: BootloaderGrub}, t.TempDir(), "simplek8s", "stored", discardLogger{}); err == nil {
		t.Fatal("want bootloader error with missing config")
	}
	if err := setStagedDefault(StageRequest{NoRepoint: true}, t.TempDir(), "simplek8s", "stored", discardLogger{}); err != nil {
		t.Fatalf("NoRepoint: %v", err)
	}
}

func TestListPartitionVersionsAndPreviewErrors(t *testing.T) {
	if _, err := listPartitionVersions(t.TempDir(), "missing"); err == nil {
		t.Fatal("want listPartitionVersions error")
	}
	if _, err := PreviewPurge(discardLogger{}, filepath.Join(t.TempDir(), "missing"), "simplek8s", "x86-64", 1, 50, "", BootloaderAuto); err == nil {
		t.Fatal("want PreviewPurge PathInfo error")
	}
	empty := t.TempDir()
	if got, err := PreviewPurge(discardLogger{}, empty, "missing", "x86-64", 1, 50, "", BootloaderAuto); err != nil || len(got) != 0 {
		t.Fatalf("PreviewPurge missing dir = %v, %v", got, err)
	}
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "simplek8s"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewPurge(discardLogger{}, blocked, "simplek8s", "x86-64", 1, 50, "", BootloaderAuto); err == nil {
		t.Fatal("want PreviewPurge listKernels error")
	}
}

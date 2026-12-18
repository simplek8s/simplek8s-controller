package updatecore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestIsKnownFlavorAndPathInfoErrors(t *testing.T) {
	for _, f := range []string{"x86-64", "arm64", "rpi4", "rpi5"} {
		if !IsKnownFlavor(f) {
			t.Errorf("IsKnownFlavor(%q) = false", f)
		}
	}
	if IsKnownFlavor("future") || IsKnownFlavor("") {
		t.Fatal("unknown flavor must not be known")
	}
	if _, _, _, err := PathInfo(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("want PathInfo error")
	}
}

func TestApplyPurgeAndPurgeAndPruneErrors(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, "simplek8s/"+kernelStoredName("202601010000", "x86-64"), "k")
	// Replace the kernel with a non-empty directory so os.Remove fails.
	kpath := filepath.Join(root, "simplek8s", kernelStoredName("202601010000", "x86-64"))
	if err := os.Remove(kpath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(kpath, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := applyPurge(root, "simplek8s", []string{kernelStoredName("202601010000", "x86-64")}); err == nil {
		t.Fatal("want applyPurge error for non-empty directory")
	}

	if _, err := purgeAndPrune(discardLogger{}, filepath.Join(t.TempDir(), "missing"), "simplek8s", "x86-64", 0, 0, nil); err == nil {
		t.Fatal("want purgeAndPrune PathInfo error")
	}
	notDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notDir, "simplek8s"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := purgeAndPrune(discardLogger{}, notDir, "simplek8s", "x86-64", 0, 0, nil); err == nil {
		t.Fatal("want purgeAndPrune list error for non-directory")
	}
}

func TestFSHelperErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := statSize(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("want statSize error")
	}
	if err := copyFile(filepath.Join(dir, "missing"), filepath.Join(dir, "dst")); err == nil {
		t.Fatal("want copyFile src error")
	}
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, dir); err == nil {
		t.Fatal("want copyFile dst error")
	}
	srcdir := filepath.Join(dir, "srcdir")
	if err := os.Mkdir(srcdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(srcdir, filepath.Join(dir, "out")); err == nil {
		t.Fatal("want copyFile io.Copy error from directory")
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport failed")
}

func TestDownloadAndVerifyErrorBranches(t *testing.T) {
	ctx := context.Background()
	dst := filepath.Join(t.TempDir(), "dst")
	if err := downloadAndVerify(ctx, http.DefaultClient, "://bad", "x", dst); err == nil {
		t.Fatal("want request construction error")
	}
	fc := &http.Client{Transport: failingTransport{}}
	if err := downloadAndVerify(ctx, fc, "http://example.invalid/art", "x", dst); err == nil {
		t.Fatal("want transport error")
	}

	body := []byte("artifact")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()
	sum := sha256Hex(body)
	if err := downloadAndVerify(ctx, srv.Client(), srv.URL+"/art", sum, filepath.Join(t.TempDir(), "missing", "dst")); err == nil {
		t.Fatal("want CreateTemp error for missing destination directory")
	}
	dstDir := filepath.Join(t.TempDir(), "dstdir")
	if err := os.Mkdir(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := downloadAndVerify(ctx, srv.Client(), srv.URL+"/art", sum, dstDir); err == nil {
		t.Fatal("want rename error when destination is a directory")
	}
}

func TestLoadKeyringParseError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.gpg")
	if err := os.WriteFile(p, []byte("not a keyring at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyring(p); err == nil {
		t.Fatal("want LoadKeyring parse error")
	}
}

func TestStagePartitionMarkerAndDefaultErrors(t *testing.T) {
	const ts, arch = "202601010000", "x86-64"
	srv, artifact, checksum, _ := serveImage(t, ts, arch, nil)

	// Deployed marker read error is returned from stagePartition.
	part := t.TempDir()
	if err := os.Mkdir(deployedMarkerPath(part), 0o755); err != nil {
		t.Fatal(err)
	}
	req := StageRequest{
		Version: ts, Arch: arch, Checksum: checksum, ArtifactFile: artifact,
		RepoBase: srv.URL, Bootloader: BootloaderGrub,
	}
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, part, "simplek8s", t.TempDir()); err == nil {
		t.Fatal("want marker read error")
	}

	// Marker removal failure after download/extract (partition read-only).
	ro := t.TempDir()
	writeRel(t, ro, deployedMarkerName, "old x86-64 other\n")
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, ro, "simplek8s", t.TempDir()); err == nil {
		t.Fatal("want marker remove error on read-only partition")
	}

	// Bootloader write failure after payload write.
	noCfg := t.TempDir()
	if err := stagePartition(context.Background(), srv.Client(), discardLogger{}, req, noCfg, "simplek8s", t.TempDir()); err == nil {
		t.Fatal("want bootloader error with missing grub config")
	}
}

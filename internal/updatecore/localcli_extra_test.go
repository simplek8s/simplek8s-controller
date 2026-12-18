package updatecore

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

func TestLocalCLIExportedHelpers(t *testing.T) {
	if got := StoredKernelName("202601010000", "x86-64"); got != "simplek8s.202601010000.x86-64.efi" {
		t.Fatalf("StoredKernelName = %q", got)
	}
	root := t.TempDir()
	writeRel(t, root, "simplek8s/"+kernelStoredName("202601010000", "x86-64"), "k")
	if got, err := ListPartitionVersions(root, "simplek8s"); err != nil || len(got) != 1 || got[0] != "202601010000" {
		t.Fatalf("ListPartitionVersions = %v, %v", got, err)
	}
	if got, err := ListPartitionKernels(root, "simplek8s"); err != nil || len(got) != 1 || got[0] != kernelStoredName("202601010000", "x86-64") {
		t.Fatalf("ListPartitionKernels = %v, %v", got, err)
	}
	if _, err := ListPartitionKernels(t.TempDir(), "missing"); err == nil {
		t.Fatal("want ListPartitionKernels error")
	}
}

func TestLoadKeyringBytesEmptyVariants(t *testing.T) {
	if _, err := LoadKeyringBytes([]byte{}); err == nil {
		t.Fatal("empty bytes must fail")
	}
	// A valid armored envelope with no packets yields an empty keyring.
	var buf bytes.Buffer
	a, err := armor.Encode(&buf, "PGP PUBLIC KEY BLOCK", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyringBytes(buf.Bytes()); err == nil {
		t.Fatal("empty armored keyring must fail")
	}
}

func TestStagePartitionExportedWrapper(t *testing.T) {
	const ts, arch = "202601010000", "x86-64"
	part := t.TempDir()
	req := StageRequest{Version: ts, Arch: arch, Checksum: "abc", Bootloader: BootloaderGrub}
	writeRel(t, part, grubConfigRel, "set default=old\n")
	writeRel(t, part, "simplek8s/"+kernelStoredName(ts, arch), "kernel")
	if err := os.WriteFile(deployedMarkerPath(part), []byte(ts+" "+arch+" abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := StagePartition(context.Background(), nil, discardLogger{}, req, part, "simplek8s", t.TempDir()); err != nil {
		t.Fatalf("StagePartition wrapper: %v", err)
	}
}

func TestLockFileErrorsAndStoreLocks(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LockFile(filepath.Join(blocker, "update.lock"), true); err == nil {
		t.Fatal("want lock dir error")
	}
	dirLock := filepath.Join(base, "lockdir")
	if err := os.Mkdir(dirLock, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LockFile(dirLock, false); err == nil {
		t.Fatal("want lock file error for directory")
	}

	s := NewPhysicalStore(PhysicalStoreConfig{DevRoot: base, MountRoot: base, LockPath: filepath.Join(base, "store.lock")})
	un, err := s.LockShared()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LockExcl(); !errors.Is(err, ErrBootBusy) {
		t.Fatalf("excl while shared = %v, want ErrBootBusy", err)
	}
	un()
	un, err = s.LockExcl()
	if err != nil {
		t.Fatal(err)
	}
	un()
}

func TestFetchVerifiedIndexPaths(t *testing.T) {
	ctx := context.Background()
	k := newTestKey(t, true)
	files := map[string][]byte{"info.json": []byte("{}")}
	key := newTestKey(t, true)
	srv := releaseRepo(t, key, true, files)

	// nil client and /dev/null keyring skip verification.
	if _, err := FetchVerifiedIndex(ctx, nil, discardLogger{}, srv.URL+"/", "/dev/null", nil); err != nil {
		t.Fatalf("/dev/null keyring: %v", err)
	}
	// Empty keyring path falls back to the embedded bytes; malformed bytes reject.
	if _, err := FetchVerifiedIndex(ctx, srv.Client(), discardLogger{}, srv.URL, "", []byte("garbage")); !errors.Is(err, ErrIndexRejected) {
		t.Fatalf("bad embedded keyring = %v, want ErrIndexRejected", err)
	}
	// Missing signature is a transport-style fetch error.
	mux := http.NewServeMux()
	mux.HandleFunc("/"+IndexFile, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) })
	badSig := httptest.NewServer(mux)
	defer badSig.Close()
	if _, err := FetchVerifiedIndex(ctx, badSig.Client(), discardLogger{}, badSig.URL, "/dev/null", nil); err == nil || errors.Is(err, ErrIndexRejected) {
		t.Fatalf("missing signature = %v", err)
	}
	// Unparseable index (oversized scanner line) rejects.
	huge := strings.Repeat("a", 2<<20) + "\n"
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/"+IndexFile, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(huge)) })
	mux2.HandleFunc("/"+IndexSignature, func(w http.ResponseWriter, r *http.Request) { w.Write(k.sign(t, []byte("x"), true)) })
	hugeSrv := httptest.NewServer(mux2)
	defer hugeSrv.Close()
	if _, err := FetchVerifiedIndex(ctx, hugeSrv.Client(), discardLogger{}, hugeSrv.URL, "/dev/null", nil); !errors.Is(err, ErrIndexRejected) {
		t.Fatalf("huge index = %v, want ErrIndexRejected", err)
	}
}

func TestFetchBytesAndHTTPGetErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.Write([]byte("data"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	got, err := FetchBytes(context.Background(), srv.Client(), srv.URL+"/ok")
	if err != nil || string(got) != "data" {
		t.Fatalf("FetchBytes = %q, %v", got, err)
	}
	if _, err := FetchBytes(context.Background(), srv.Client(), "://bad url"); err == nil {
		t.Fatal("want request construction error")
	}
	if _, err := FetchBytes(context.Background(), srv.Client(), srv.URL+"/missing"); err == nil {
		t.Fatal("want HTTP status error")
	}
}

func TestParseIndexHugeLineError(t *testing.T) {
	if _, err := ParseIndex([]byte(strings.Repeat("a", 2<<20) + "\n")); err == nil {
		t.Fatal("want ParseIndex scanner error")
	}
}

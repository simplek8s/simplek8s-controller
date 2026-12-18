package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// signedTestIndex creates a throwaway signing key, installs its public
// bytes as the embedded keyring, and serves a signed SHA256SUMS index.
func signedTestIndex(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	entity, err := openpgp.NewEntity("nodectl test", "signing", "test@simplek8s.test", &packet.Config{RSABits: 2048})
	if err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	if err := entity.Serialize(&pub); err != nil {
		t.Fatal(err)
	}
	oldRing := embeddedPubring
	embeddedPubring = pub.Bytes()
	t.Cleanup(func() { embeddedPubring = oldRing })

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var index bytes.Buffer
	for _, name := range names {
		fmt.Fprintf(&index, "%s  %s\n", files[name], name)
	}
	var sig bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sig, entity, bytes.NewReader(index.Bytes()), nil); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(index.Bytes())
	})
	mux.HandleFunc("/SHA256SUMS.gpg", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(sig.Bytes())
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCachedIndexSignedFetch(t *testing.T) {
	sum := strings.Repeat("c", 64)
	srv := signedTestIndex(t, map[string]string{"simplek8s.202609061935.x86-64.img.zst": sum})
	withFreshReleaseIndex(t)
	ctx := context.Background()
	sums, err := cachedIndex(ctx, testLog(), srv.URL)
	if err != nil || sums["simplek8s.202609061935.x86-64.img.zst"] != sum {
		t.Fatalf("cachedIndex miss = (%v,%v)", sums, err)
	}
	// Second call hits the cache without refetching.
	srv.Close()
	sums, err = cachedIndex(ctx, testLog(), srv.URL)
	if err != nil || sums["simplek8s.202609061935.x86-64.img.zst"] != sum {
		t.Fatalf("cachedIndex hit = (%v,%v)", sums, err)
	}
}

func TestAutoSelfupdateAttemptSigned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root would write the host state path")
	}
	ownSHA, err := ownBinarySHA()
	if err != nil {
		t.Fatal(err)
	}
	arch, ok := updatecore.NodectlArch(runtime.GOARCH)
	if !ok {
		t.Skip("unsupported arch")
	}
	oldURL := defaultCLIRepoURL
	t.Cleanup(func() { defaultCLIRepoURL = oldURL })
	file := "nodectl.202609061935." + arch

	srv := signedTestIndex(t, map[string]string{file: ownSHA})
	defaultCLIRepoURL = srv.URL
	if err := autoSelfupdateAttempt(testLog()); err != nil {
		t.Fatalf("current auto attempt = %v", err)
	}

	// No indexed release for this arch reports an error.
	other := signedTestIndex(t, map[string]string{"nodectl.202609061935.foreign": ownSHA})
	defaultCLIRepoURL = other.URL
	if err := autoSelfupdateAttempt(testLog()); err == nil || !strings.Contains(err.Error(), "no indexed nodectl release") {
		t.Fatalf("missing arch err = %v", err)
	}

	// A stamped local build newer than the index skips the download.
	newer := signedTestIndex(t, map[string]string{file: strings.Repeat("d", 64)})
	defaultCLIRepoURL = newer.URL
	oldTS := releaseTS
	releaseTS = "999912312359"
	t.Cleanup(func() { releaseTS = oldTS })
	if err := autoSelfupdateAttempt(testLog()); err != nil {
		t.Fatalf("local newer attempt = %v", err)
	}
}

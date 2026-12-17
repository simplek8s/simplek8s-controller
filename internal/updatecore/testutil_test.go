package updatecore

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/diskfs/go-diskfs/partition/mbr"
	"github.com/klauspost/compress/zstd"
)

// zstdCompress returns the zstd-encoded form of in.
func zstdCompress(t *testing.T, in []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(in); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// testKey is a throwaway GPG identity: the private entity (for signing)
// plus a keyring file (armored by default) that the feature verifies
// against.
type testKey struct {
	entity   *openpgp.Entity
	keyring  string    // path to the keyring file
	signTime time.Time // zero => sign now
}

func newTestKey(t *testing.T, armored bool) *testKey {
	t.Helper()
	e, err := openpgp.NewEntity("simplek8s test", "release signing key", "release@simplek8s.test",
		&packet.Config{RSABits: 2048})
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	k := &testKey{entity: e, keyring: filepath.Join(t.TempDir(), "pubring.gpg")}
	k.writeKeyring(t, armored)
	return k
}

// newExpiredTestKey creates a key whose signing key expired an hour
// ago. It signs at a time when the key was still valid, reproducing the
// deployed-tool case: an embedded keyring that outlived its expiry.
func newExpiredTestKey(t *testing.T, armored bool) *testKey {
	t.Helper()
	created := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	cfg := func(lifetime uint32) *packet.Config {
		return &packet.Config{
			RSABits:         2048,
			Time:            func() time.Time { return created },
			KeyLifetimeSecs: lifetime,
		}
	}
	// Primary key never expires; the signing subkey (like the real
	// release key) was valid when it signed but is expired now.
	e, err := openpgp.NewEntity("simplek8s test", "expired release signing key", "release@simplek8s.test", cfg(0))
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	if err := e.AddSigningSubkey(cfg(60 * 60)); err != nil {
		t.Fatalf("AddSigningSubkey: %v", err)
	}
	k := &testKey{entity: e, keyring: filepath.Join(t.TempDir(), "pubring.gpg"), signTime: created.Add(30 * time.Minute)}
	k.writeKeyring(t, armored)
	return k
}

// writeKeyring serializes the public part of the key to k.keyring.
func (k *testKey) writeKeyring(t *testing.T, armored bool) {
	t.Helper()
	path := k.keyring
	w, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if armored {
		a, err := armor.Encode(w, "PGP PUBLIC KEY BLOCK", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := k.entity.Serialize(a); err != nil {
			t.Fatal(err)
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := k.entity.Serialize(w); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// sign returns a detached signature over data (armored or binary).
func (k *testKey) sign(t *testing.T, data []byte, armored bool) []byte {
	t.Helper()
	var cfg *packet.Config
	if !k.signTime.IsZero() {
		cfg = &packet.Config{Time: func() time.Time { return k.signTime }}
	}
	var buf bytes.Buffer
	var err error
	if armored {
		err = openpgp.ArmoredDetachSign(&buf, k.entity, bytes.NewReader(data), cfg)
	} else {
		err = openpgp.DetachSign(&buf, k.entity, bytes.NewReader(data), cfg)
	}
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return buf.Bytes()
}

// sha256line renders one SHA256SUMS line for payload.
func sha256line(payload []byte, name string) string {
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x  %s", sum, name)
}

// releaseRepo serves a signed release index: SHA256SUMS + SHA256SUMS.gpg
// (armored). files maps filename -> payload (any bytes).
func releaseRepo(t *testing.T, key *testKey, armoredSig bool, files map[string][]byte) *httptest.Server {
	t.Helper()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var index bytes.Buffer
	for _, n := range names {
		index.WriteString(sha256line(files[n], n) + "\n")
	}
	sig := key.sign(t, index.Bytes(), armoredSig)
	mux := http.NewServeMux()
	mux.HandleFunc("/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		w.Write(index.Bytes())
	})
	mux.HandleFunc("/SHA256SUMS.gpg", func(w http.ResponseWriter, r *http.Request) {
		w.Write(sig)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// kernelIndex is a realistic index: two x86-64 image releases and one
// aarch64 (.img.zst), plus non-image and legacy .kernel/.efi files that
// must be ignored (M10: release images are the only update artifact).
func kernelIndex() map[string][]byte {
	return map[string][]byte{
		"simplek8s.202601010000.x86-64.img.zst":    []byte("old-kernel"),
		"simplek8s.202608291203.x86-64.img.zst":    []byte("new-kernel"),
		"simplek8s.202605050000.aarch64.img.zst":   []byte("arm-kernel"),
		"simplek8s.202608291203.x86-64.efi.zst":    []byte("legacy-efi"), // no longer consumed
		"simplek8s.202608291203.x86-64.kernel.zst": []byte("legacy"),     // legacy .kernel: ignored
		"info.json": []byte("{}"),
	}
}

// buildBootImage creates a small MBR+FAT32 .img containing files
// (slash-separated paths relative to the boot partition root). Only for
// tests: the production image is much larger but has the same contract.
func buildBootImage(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	const (
		sectorSize = 512
		startLBA   = 2048 // 1 MiB, same as buildroot's x86 boot partition
		size       = 8 << 20
	)
	imgPath := filepath.Join(t.TempDir(), "release.img")
	d, err := diskfs.Create(imgPath, size, diskfs.SectorSizeDefault)
	if err != nil {
		t.Fatalf("diskfs.Create: %v", err)
	}
	parts := uint32(size/sectorSize - startLBA)
	p := &mbr.Partition{Index: 1, Bootable: true, Type: mbr.EFISystem, Start: startLBA, Size: parts}
	if err := d.Partition(&mbr.Table{Partitions: []*mbr.Partition{p}}); err != nil {
		t.Fatalf("Partition: %v", err)
	}
	d.Close()
	d, err = diskfs.Open(imgPath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	fs, err := d.CreateFilesystem(disk.FilesystemSpec{Partition: 1, FSType: filesystem.TypeFat32, VolumeLabel: "EFI"})
	if err != nil {
		t.Fatalf("CreateFilesystem: %v", err)
	}
	for rel, data := range files {
		rel = strings.TrimPrefix(rel, "/")
		dir := pathDir(rel)
		if dir != "" && dir != "." {
			mkdirFAT(t, fs, dir)
		}
		f, err := fs.OpenFile("/"+rel, os.O_CREATE|os.O_RDWR|os.O_TRUNC)
		if err != nil {
			t.Fatalf("OpenFile %s: %v", rel, err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", rel, err)
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatalf("fs.Close: %v", err)
	}
	d.Close()
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func pathDir(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) <= 1 {
		return ""
	}
	return strings.Join(parts[:len(parts)-1], "/")
}

func mkdirFAT(t *testing.T, fs filesystem.FileSystem, dir string) {
	t.Helper()
	parts := strings.Split(dir, "/")
	cur := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		if _, err := fs.Stat("/" + cur); err == nil {
			continue
		}
		if err := fs.Mkdir("/" + cur); err != nil {
			t.Fatalf("Mkdir %s: %v", cur, err)
		}
	}
}

// buildGPTBootImage is the GPT/hybrid counterpart of buildBootImage
// (rpi images use a hybrid GPT table).
func buildGPTBootImage(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	const (
		sectorSize = 512
		startLBA   = 2048
		size       = 8 << 20
	)
	imgPath := filepath.Join(t.TempDir(), "release-gpt.img")
	d, err := diskfs.Create(imgPath, size, diskfs.SectorSizeDefault)
	if err != nil {
		t.Fatalf("diskfs.Create: %v", err)
	}
	partSize := uint64(size - startLBA*sectorSize)
	pt := &gpt.Table{
		ProtectiveMBR: true,
		Partitions: []*gpt.Partition{
			{Index: 1, Type: gpt.EFISystemPartition, Start: startLBA, End: startLBA + partSize/sectorSize - 1, Size: partSize, Name: "boot"},
		},
	}
	if err := d.Partition(pt); err != nil {
		t.Fatalf("Partition: %v", err)
	}
	d.Close()
	d, err = diskfs.Open(imgPath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	fs, err := d.CreateFilesystem(disk.FilesystemSpec{Partition: 1, FSType: filesystem.TypeFat32, VolumeLabel: "boot"})
	if err != nil {
		t.Fatalf("CreateFilesystem: %v", err)
	}
	for rel, data := range files {
		rel = strings.TrimPrefix(rel, "/")
		dir := pathDir(rel)
		if dir != "" && dir != "." {
			mkdirFAT(t, fs, dir)
		}
		f, err := fs.OpenFile(rel, os.O_CREATE|os.O_RDWR|os.O_TRUNC)
		if err != nil {
			t.Fatalf("OpenFile %s: %v", rel, err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		f.Close()
	}
	fs.Close()
	d.Close()
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

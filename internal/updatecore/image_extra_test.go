package updatecore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/diskfs/go-diskfs/filesystem"
)

func TestSafeRelPathBranches(t *testing.T) {
	cases := []struct {
		rel  string
		want bool
	}{
		{"", false},
		{"/abs", false},
		{`bad\path`, false},
		{"a/../b", false},
		{"..", false},
		{"../x", false},
		{"a/b", true},
		{"overlays/x.dtbo", true},
	}
	for _, tc := range cases {
		if got := safeRelPath(tc.rel); got != tc.want {
			t.Errorf("safeRelPath(%q) = %v, want %v", tc.rel, got, tc.want)
		}
	}
}

func TestDecompressImageSparseErrors(t *testing.T) {
	dir := t.TempDir()
	if err := decompressImageSparse(filepath.Join(dir, "missing"), filepath.Join(dir, "out")); err == nil {
		t.Fatal("want open error for missing source")
	}
	bad := filepath.Join(dir, "bad.zst")
	if err := os.WriteFile(bad, []byte("not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := decompressImageSparse(bad, filepath.Join(dir, "out2")); err == nil {
		t.Fatal("want zstd decode error")
	}
	src := filepath.Join(dir, "ok.zst")
	if err := os.WriteFile(src, zstdCompress(t, []byte("payload")), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(dir, "dst-as-dir")
	if err := os.Mkdir(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := decompressImageSparse(src, dstDir); err == nil {
		t.Fatal("want dst open error when dst is directory")
	}
}

func TestExtractImageErrorBranches(t *testing.T) {
	work := t.TempDir()
	bad := filepath.Join(work, "bad.zst")
	if err := os.WriteFile(bad, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractImage(bad, work, "202601010000", "x86-64"); err == nil {
		t.Fatal("want decompress error")
	}

	raw := buildBootImage(t, map[string][]byte{
		"simplek8s/" + kernelStoredName("202601010000", "x86-64"): []byte("k"),
	})
	img := filepath.Join(work, "img.zst")
	if err := os.WriteFile(img, zstdCompress(t, raw), 0o644); err != nil {
		t.Fatal(err)
	}
	work2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(work2, "extracted"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extractImage(img, work2, "202601010000", "x86-64"); err == nil {
		t.Fatal("want scratch mkdir error when extracted is a file")
	}
}

type fakeInfo struct{ name string }

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return 0 }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return nil }

type fakeDirEntry struct {
	name string
	dir  bool
}

func (e fakeDirEntry) Name() string { return e.name }
func (e fakeDirEntry) IsDir() bool  { return e.dir }
func (e fakeDirEntry) Type() fs.FileMode {
	if e.dir {
		return fs.ModeDir
	}
	return 0
}
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return fakeInfo{name: e.name}, nil }

type fakeFS struct {
	filesystem.FileSystem
	statErr   map[string]error
	readErr   map[string]error
	dirs      map[string][]fs.DirEntry
	openErr   error
	statExist map[string]bool
}

func (f *fakeFS) Stat(name string) (fs.FileInfo, error) {
	if err := f.statErr[name]; err != nil {
		return nil, err
	}
	if f.statExist != nil && !f.statExist[name] {
		return nil, fs.ErrNotExist
	}
	return fakeInfo{name: name}, nil
}

func (f *fakeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := f.readErr[name]; err != nil {
		return nil, err
	}
	return f.dirs[name], nil
}

func (f *fakeFS) OpenFile(pathname string, flag int) (filesystem.File, error) {
	if f.openErr != nil {
		return nil, f.openErr
	}
	return nil, errors.New("unexpected open")
}

func TestListFATDirBranches(t *testing.T) {
	// Missing directory yields nil list.
	missing := &fakeFS{statExist: map[string]bool{"overlays": false}}
	if got, err := listFATDir(missing, "overlays"); err != nil || len(got) != 0 {
		t.Fatalf("missing dir = %v, %v", got, err)
	}

	// ReadDir error propagates.
	readFail := &fakeFS{
		statExist: map[string]bool{"overlays": true},
		readErr:   map[string]error{"overlays": errors.New("read failed")},
	}
	if _, err := listFATDir(readFail, "overlays"); err == nil {
		t.Fatal("want ReadDir error")
	}

	// Unsafe child name is rejected.
	unsafe := &fakeFS{
		statExist: map[string]bool{"overlays": true},
		dirs: map[string][]fs.DirEntry{
			"overlays": {fakeDirEntry{name: `bad\name`}},
		},
	}
	if _, err := listFATDir(unsafe, "overlays"); err == nil {
		t.Fatal("want unsafe entry error")
	}

	// Recursive walk returns nested regular files.
	nested := &fakeFS{
		statExist: map[string]bool{"overlays": true, "overlays/sub": true},
		dirs: map[string][]fs.DirEntry{
			"overlays":     {fakeDirEntry{name: "sub", dir: true}, fakeDirEntry{name: "a.dtbo"}},
			"overlays/sub": {fakeDirEntry{name: "b.dtbo"}},
		},
	}
	got, err := listFATDir(nested, "overlays")
	if err != nil {
		t.Fatalf("nested walk: %v", err)
	}
	if len(got) != 2 || got[0] != "overlays/sub/b.dtbo" || got[1] != "overlays/a.dtbo" {
		t.Fatalf("nested walk = %v", got)
	}
}

func TestExtractAndAppendFATFileErrors(t *testing.T) {
	scratch := t.TempDir()
	if _, _, err := extractFATFile(nil, "/absolute", scratch); err == nil {
		t.Fatal("want unsafe path error")
	}
	f := &fakeFS{openErr: errors.New("open failed")}
	if _, _, err := extractFATFile(f, "file.bin", scratch); err == nil {
		t.Fatal("want OpenFile error")
	}

	var out []payloadFile
	exists := &fakeFS{statExist: map[string]bool{"/unsafe": true}}
	if err := appendIfPresent(exists, scratch, "/unsafe", &out); err == nil {
		t.Fatal("want appendIfPresent extraction error")
	}
	missing := &fakeFS{statExist: map[string]bool{"missing": false}}
	if err := appendIfPresent(missing, scratch, "missing", &out); err != nil {
		t.Fatalf("missing optional file must be skipped: %v", err)
	}
}

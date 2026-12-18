package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withFreshReleaseIndex(t *testing.T) {
	t.Helper()
	old := releaseIndex
	releaseIndex = &indexCache{ttl: 5 * time.Minute, by: map[string]indexEntry{}}
	t.Cleanup(func() { releaseIndex = old })
}

func withDiskSeams(t *testing.T, sysBlock, mountinfo string) {
	t.Helper()
	oldSys, oldMount := wizardSysBlock, wizardMountinfo
	wizardSysBlock, wizardMountinfo = sysBlock, mountinfo
	t.Cleanup(func() { wizardSysBlock, wizardMountinfo = oldSys, oldMount })
}

func TestCachedIndexHitAndErrors(t *testing.T) {
	ctx := context.Background()
	log := testLog()
	withFreshReleaseIndex(t)
	releaseIndex.by["http://cache.test"] = indexEntry{at: time.Now(), sums: map[string]string{"f": "abc"}}
	sums, err := cachedIndex(ctx, log, "http://cache.test")
	if err != nil || sums["f"] != "abc" {
		t.Fatalf("cache hit = (%v,%v)", sums, err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer bad.Close()
	releaseIndex.by["http://stale.test"] = indexEntry{at: time.Now().Add(-time.Hour), sums: map[string]string{"old": "x"}}
	if _, err := cachedIndex(ctx, log, bad.URL); err == nil {
		t.Fatal("cache miss against 404 must fail")
	}
	if _, err := cachedIndex(ctx, log, "http://stale.test"); err == nil {
		t.Fatal("stale entry must be refetched and fail")
	}
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("garbage"))
	}))
	defer reject.Close()
	if _, err := cachedIndex(ctx, log, reject.URL); err == nil || !strings.Contains(indexFailureMessage(err), "rejected") {
		t.Fatalf("rejected index err = %v", err)
	}
}

func TestWizardFlavorAndNetworkHandler(t *testing.T) {
	flavor, ok := wizardFlavor()
	if ok && flavor == "" {
		t.Fatal("wizardFlavor returned empty ok flavor")
	}
	_ = defaultEgressIP()
	w := httptest.NewRecorder()
	networkHandler(testLog())(w, httptest.NewRequest("GET", "/api/network", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"primaryIP"`) {
		t.Fatalf("network = %d %s", w.Code, w.Body.String())
	}
}

func TestVersionsHandler(t *testing.T) {
	flavor, ok := wizardFlavor()
	if !ok {
		t.Skip("install flavor unavailable for host arch")
	}
	withFreshReleaseIndex(t)
	custom := "https://versions.example.test/base/"
	base := repoBase(custom)
	files := map[string]string{
		"simplek8s.202601010000." + flavor + ".img.zst": "aa",
		"simplek8s.202609061935." + flavor + ".img.zst": "bb",
		"simplek8s.202612010000.rpi5.img.zst":           "cc",
		"other.txt":                                     "dd",
	}
	releaseIndex.by[base] = indexEntry{at: time.Now(), sums: files}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/versions?channel="+url.QueryEscape(custom), nil)
	versionsHandler(testLog())(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("versions = %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Flavor   string        `json:"flavor"`
		Releases []versionInfo `json:"releases"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Flavor != flavor || len(got.Releases) != 2 || got.Releases[0].TS != "202609061935" || got.Releases[1].TS != "202601010000" {
		t.Fatalf("versions body = %+v", got)
	}
	// Default channel (empty) uses the stable base.
	releaseIndex.by[defaultRepoURL] = indexEntry{at: time.Now(), sums: files}
	w = httptest.NewRecorder()
	versionsHandler(testLog())(w, httptest.NewRequest("GET", "/api/versions", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"flavor":"`+flavor+`"`) {
		t.Fatalf("default channel = %d %s", w.Code, w.Body.String())
	}
	// Empty matching list renders [] not null.
	empty := map[string]string{"other.txt": "dd"}
	releaseIndex.by[base] = indexEntry{at: time.Now(), sums: empty}
	w = httptest.NewRecorder()
	versionsHandler(testLog())(w, httptest.NewRequest("GET", "/api/versions?channel="+url.QueryEscape(custom), nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"releases":[]`) {
		t.Fatalf("empty versions = %d %s", w.Code, w.Body.String())
	}
}

func TestVersionsHandlerErrors(t *testing.T) {
	withFreshReleaseIndex(t)
	withFreshReleaseIndex(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer bad.Close()
	w := httptest.NewRecorder()
	versionsHandler(testLog())(w, httptest.NewRequest("GET", "/api/versions?channel="+url.QueryEscape(bad.URL), nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "unreachable") {
		t.Fatalf("unreachable versions = %d %s", w.Code, w.Body.String())
	}
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("bad"))
	}))
	defer reject.Close()
	w = httptest.NewRecorder()
	versionsHandler(testLog())(w, httptest.NewRequest("GET", "/api/versions?channel="+url.QueryEscape(reject.URL), nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "rejected") {
		t.Fatalf("rejected versions = %d %s", w.Code, w.Body.String())
	}
}

func TestDiskModelExtraBranches(t *testing.T) {
	sys := t.TempDir()
	withDiskSeams(t, sys, filepath.Join(t.TempDir(), "mountinfo"))
	if got := diskModel("missing"); got != "" {
		t.Fatalf("missing model = %q", got)
	}
	dev := filepath.Join(sys, "vda", "device")
	if err := os.MkdirAll(dev, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := diskModel("vda"); got != "" {
		t.Fatalf("empty device = %q", got)
	}
	writeTestFile(t, filepath.Join(dev, "vendor"), "ACME Corp \n")
	if got := diskModel("vda"); got != "ACME Corp" {
		t.Fatalf("vendor = %q", got)
	}
	writeTestFile(t, filepath.Join(dev, "vendor"), "   \n")
	if got := diskModel("vda"); got != "" {
		t.Fatalf("blank vendor = %q", got)
	}
	writeTestFile(t, filepath.Join(dev, "model"), "   \n")
	if got := diskModel("vda"); got != "" {
		t.Fatalf("blank model = %q", got)
	}
	writeTestFile(t, filepath.Join(dev, "model"), "Disk\n")
	if got := diskModel("vda"); got != "Disk" {
		t.Fatalf("model without rev = %q", got)
	}
	writeTestFile(t, filepath.Join(dev, "rev"), "  \n")
	if got := diskModel("vda"); got != "Disk" {
		t.Fatalf("model with blank rev = %q", got)
	}
	if !virtualDisk("fd0") {
		t.Fatal("fd0 should be virtual")
	}
}

func TestRootDiskBase(t *testing.T) {
	sys := t.TempDir()
	mi := filepath.Join(t.TempDir(), "mountinfo")
	withDiskSeams(t, sys, filepath.Join(t.TempDir(), "absent"))
	if got := rootDiskBase(); got != "" {
		t.Fatalf("missing mountinfo root = %q", got)
	}
	writeTestFile(t, mi, "short line\n22 1 1:3 / / rw - devtmpfs null rw\n")
	if err := os.MkdirAll(filepath.Join(sys, "null"), 0o755); err != nil {
		t.Fatal(err)
	}
	withDiskSeams(t, sys, mi)
	if got := rootDiskBase(); got != "null" {
		t.Fatalf("rootDiskBase = %q, want null", got)
	}
	writeTestFile(t, mi, "22 1 9:9 / / rw - ext4 /dev/x rw\n")
	if got := rootDiskBase(); got != "" {
		t.Fatalf("unmatched root = %q", got)
	}
}

func setupDiskListing(t *testing.T) (string, string) {
	t.Helper()
	sys := t.TempDir()
	mi := filepath.Join(t.TempDir(), "mountinfo")
	mountinfo := "22 1 1:3 / / rw - devtmpfs null rw\n" +
		"/dev/mounted1 /var ext4 rw 0 0\n"
	writeTestFile(t, mi, mountinfo)
	for _, base := range []string{"null", "loop0", "small", "mounted", "good", "nosize"} {
		if base == "loop0" {
			if err := os.MkdirAll(filepath.Join(sys, base), 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Join(sys, base, "device"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(sys, "notdir"), "file")
	writeTestFile(t, filepath.Join(sys, "null", "size"), "4194304\n")
	writeTestFile(t, filepath.Join(sys, "small", "size"), "1024\n")
	writeTestFile(t, filepath.Join(sys, "mounted", "size"), "4194304\n")
	writeTestFile(t, filepath.Join(sys, "good", "size"), "4194304\n")
	writeTestFile(t, filepath.Join(sys, "good", "device", "model"), "Test Disk\n")
	withDiskSeams(t, sys, mi)
	return sys, mi
}

func checkDiskListingBlocked(t *testing.T, byName map[string]diskInfo) {
	t.Helper()
	if d := byName["null"]; !d.Boot || d.Selectable || d.Reason != "running boot device" {
		t.Errorf("boot disk = %+v", d)
	}
	if d := byName["small"]; d.Selectable || d.Reason != "smaller than 1GiB" {
		t.Errorf("small disk = %+v", d)
	}
	if d := byName["mounted"]; !d.Mounted || d.Selectable || d.Reason != "has mounted filesystems" {
		t.Errorf("mounted disk = %+v", d)
	}
}

func checkDiskListingGood(t *testing.T, byName map[string]diskInfo) {
	t.Helper()
	if d := byName["good"]; !d.Selectable || d.Mounted || d.Boot || d.Model != "Test Disk" || d.SizeBytes != 4194304*512 {
		t.Errorf("good disk = %+v", d)
	}
	if _, ok := byName["loop0"]; ok {
		t.Error("virtual disk listed")
	}
}

func TestDisksHandlerListing(t *testing.T) {
	_, mi := setupDiskListing(t)
	_ = mi
	w := httptest.NewRecorder()
	disksHandler(testLog())(w, httptest.NewRequest("GET", "/api/disks", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("disks = %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Disks []diskInfo `json:"disks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]diskInfo{}
	for _, d := range got.Disks {
		byName[d.Name] = d
	}
	if len(got.Disks) != 4 {
		t.Fatalf("disks = %+v", got.Disks)
	}
	checkDiskListingBlocked(t, byName)
	checkDiskListingGood(t, byName)
}

func TestDisksHandlerListMissingSysfs(t *testing.T) {
	_, mi := setupDiskListing(t)
	withDiskSeams(t, filepath.Join(t.TempDir(), "missing"), mi)
	w := httptest.NewRecorder()
	disksHandler(testLog())(w, httptest.NewRequest("GET", "/api/disks", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("missing sysfs = %d", w.Code)
	}
}

func TestMountinfoRootDevExtra(t *testing.T) {
	if _, _, ok := mountinfoRootDev("a b c\nx y z q w r\n"); ok {
		t.Fatal("short/non-root mountinfo must not match")
	}
	_, _, ok := mountinfoRootDev("22 1 8:1 / /mnt rw - ext4 /dev/sda1 rw\n")
	if ok {
		t.Fatal("non-root mount point must not match")
	}
}

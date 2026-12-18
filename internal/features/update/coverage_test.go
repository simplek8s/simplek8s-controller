package update

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

type covStore struct {
	*fakeStore
	kernelsErr    error
	versionsErr   error
	deployedErr   error
	ensureErr     error
	ensureRepoint bool
	ensureSuccess bool
	ensureCalls   int
}

func (s *covStore) Versions(ctx context.Context) ([]string, error) {
	if s.versionsErr != nil {
		return nil, s.versionsErr
	}
	return s.fakeStore.Versions(ctx)
}

func (s *covStore) Kernels(ctx context.Context) ([]string, error) {
	if s.kernelsErr != nil {
		return nil, s.kernelsErr
	}
	return s.fakeStore.Kernels(ctx)
}

func (s *covStore) Deployed(ctx context.Context) (string, error) {
	if s.deployedErr != nil {
		return "", s.deployedErr
	}
	return s.fakeStore.Deployed(ctx)
}

func (s *covStore) EnsureBootGoal(ctx context.Context, version, arch string) (bool, error) {
	s.mu.Lock()
	s.ensureCalls++
	err, success, rep := s.ensureErr, s.ensureSuccess, s.ensureRepoint
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	if success {
		return rep, nil
	}
	return s.fakeStore.EnsureBootGoal(ctx, version, arch)
}

func wrapStore(h *updateHarness) *covStore {
	cs := &covStore{fakeStore: h.store}
	h.f.cfg.Store = cs
	return cs
}

func mkNode(name, kernelVersion string, anns map[string]string) *kube.Node {
	n := &kube.Node{}
	n.Metadata.Name = name
	n.Metadata.ResourceVersion = "1"
	n.Metadata.Annotations = anns
	n.Status.NodeInfo.KernelVersion = kernelVersion
	n.Status.NodeInfo.Architecture = "amd64"
	return n
}

func TestNewConfigDefaults(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-202601010000 (amd64)", nil, nil)
	f := New(h.eng, Config{})
	if f.cfg.Features == nil || f.cfg.Now == nil || f.cfg.Log == nil {
		t.Fatal("New must fill default callbacks")
	}
	if f.cfg.EmbeddedKeyring != updatecore.EmbeddedKeyringPath || f.cfg.CustomKeyring != updatecore.CustomKeyringPath {
		t.Fatalf("keyring defaults = %q, %q", f.cfg.EmbeddedKeyring, f.cfg.CustomKeyring)
	}
	if f.cfg.HTTPClient == nil {
		t.Fatal("HTTPClient default missing")
	}
	if f.cfg.Features().UpdateURL == "" {
		t.Fatal("default feature config unavailable")
	}
}

func TestCheckIndexValidationAndKeyringErrors(t *testing.T) {
	k := newTestKey(t, true)
	hugeFiles := map[string][]byte{strings.Repeat("a", 2<<20): []byte("x")}
	srv := releaseRepo(t, k, true, hugeFiles)
	f := testFeature(t, k)
	if _, err := f.Check(context.Background(), testNode("amd64", "k"), srv.URL, "x86-64"); err == nil {
		t.Fatal("want ParseIndex error for oversized index")
	}

	// Signature fetch failure.
	mux := http.NewServeMux()
	mux.HandleFunc("/"+updatecore.IndexFile, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("sha  file\n"))
	})
	sigSrv := httptest.NewServer(mux)
	defer sigSrv.Close()
	if _, err := f.Check(context.Background(), testNode("amd64", "k"), sigSrv.URL, "x86-64"); err == nil {
		t.Fatal("want signature fetch error")
	}

	// Both keyrings missing: ResolveKeyring fails.
	srv2 := releaseRepo(t, k, true, kernelIndex())
	noKeys := &Feature{
		cfg: Config{
			EmbeddedKeyring: filepath.Join(t.TempDir(), "missing-embedded"),
			CustomKeyring:   filepath.Join(t.TempDir(), "missing-custom"),
		},
		http: http.DefaultClient,
	}
	if _, err := noKeys.Check(context.Background(), testNode("amd64", "k"), srv2.URL, "x86-64"); err == nil {
		t.Fatal("want ResolveKeyring error")
	}

	// Existing but invalid custom keyring: LoadKeyring fails.
	badKey := filepath.Join(t.TempDir(), "bad.gpg")
	if err := os.WriteFile(badKey, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	badFeature := &Feature{
		cfg: Config{
			EmbeddedKeyring: k.keyring,
			CustomKeyring:   badKey,
		},
		http: http.DefaultClient,
	}
	if _, err := badFeature.Check(context.Background(), testNode("amd64", "k"), srv2.URL, "x86-64"); err == nil {
		t.Fatal("want LoadKeyring error")
	}
}

func TestFlavorOfNilStoreScanErrorAndUnresolvableTwice(t *testing.T) {
	noStore := &Feature{cfg: Config{}}
	if _, ok := noStore.flavorOf(context.Background()); ok {
		t.Fatal("nil store must not resolve flavor")
	}

	h := newUpdateHarness(t, "6.18.48-simplek8s-202601010000 (amd64)", nil, nil)
	cs := wrapStore(h)
	cs.kernelsErr = errors.New("scan failed")
	if _, ok := h.f.flavorOf(context.Background()); ok {
		t.Fatal("scan error must not resolve flavor")
	}
	cs.kernelsErr = nil
	// Empty partition: first call warns, second logs at Debug.
	if _, ok := h.f.flavorOf(context.Background()); ok {
		t.Fatal("empty partition must not resolve flavor")
	}
	if _, ok := h.f.flavorOf(context.Background()); ok {
		t.Fatal("empty partition still unresolvable")
	}
}

func TestSupersedeBlockedReasons(t *testing.T) {
	ui := nodestate.ParseUpdate(map[string]string{nodestate.AnnNextKernel: "banana"})
	if got := supersedeBlocked(mkNode("w1", "", nil), CheckResult{}, ui, "x86-64"); got != "malformed goal" {
		t.Fatalf("malformed reason = %q", got)
	}
	managed := nodestate.ParseUpdate(map[string]string{
		nodestate.AnnNextKernel: "202601010000",
		nodestate.AnnGoalMarker: "202601010000",
	})
	res := CheckResult{Sums: map[string]string{"other": "x"}, Latest: "202602020000"}
	if got := supersedeBlocked(mkNode("w1", "", nil), res, managed, "x86-64"); got != "no verified artifact for flavor" {
		t.Fatalf("missing artifact reason = %q", got)
	}
	res.Sums[updatecore.ImageArtifactName("202602020000", "x86-64")] = "sum"
	node := mkNode("w1", "", map[string]string{nodestate.AnnState: nodestate.StateValue(nodestate.Completed, time.Now())})
	if got := supersedeBlocked(node, res, managed, "x86-64"); got != "resting state" {
		t.Fatalf("state reason = %q", got)
	}
}

func TestSupersedeAndStageOneErrors(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: "202601010000",
			nodestate.AnnGoalMarker: "202601010000",
		},
		[]string{"202501010000", "202601010000"})
	h.repo.set(t, threeReleaseIndex())
	ctx := context.Background()
	node := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", map[string]string{
		nodestate.AnnNextKernel: "202601010000",
		nodestate.AnnGoalMarker: "202601010000",
	})
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	arch := "x86-64"
	res := CheckResult{
		URL: h.repo.URL(), Arch: arch, Latest: tsNewest, Available: true,
		Sums: h.repo.filesChecksums(),
	}
	fc := h.f.cfg.Features()
	syncedFalse := func(string) bool { return false }

	// stageOne missing checksum.
	missing := res
	missing.Sums = map[string]string{}
	if h.f.stageOne(ctx, node, fc, missing, tsNewest) {
		t.Fatal("stageOne without checksum must fail")
	}

	// supersede stage failure.
	h.store.setStageErr(errors.New("stage failed"))
	if h.f.supersede(ctx, node, fc, res, ui, arch, syncedFalse) {
		t.Fatal("supersede must fail when staging fails")
	}
	h.store.setStageErr(nil)

	// supersede EnsureBootGoal failure after successful stage.
	cs := wrapStore(h)
	cs.ensureErr = errors.New("repoint failed")
	if h.f.supersede(ctx, node, fc, res, ui, arch, syncedFalse) {
		t.Fatal("supersede must fail when EnsureBootGoal fails")
	}
	cs.ensureErr = nil

	// supersede patch failure (missing fresh node) logs and returns false.
	badNode := mkNode("missing", "6.18.48-simplek8s-202501010000 (amd64)", node.Metadata.Annotations)
	if h.f.supersede(ctx, badNode, fc, res, ui, arch, syncedFalse) {
		t.Fatal("supersede must fail when patch cannot land")
	}
}

func (r *countingRepo) filesChecksums() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.files))
	for name, b := range r.files {
		out[name] = releaseChecksum(b)
	}
	return out
}

func TestSupersedeLaggingRepoAndReconvergenceErrors(t *testing.T) {
	h := newUpdateHarness(t, "6.18.48-simplek8s-202501010000 (amd64)",
		map[string]string{
			nodestate.AnnNextKernel: "202601010000",
			nodestate.AnnGoalMarker: "202601010000",
		},
		[]string{"202501010000", "202601010000"})
	ctx := context.Background()
	node := mkNode("w1", "6.18.48-simplek8s-202501010000 (amd64)", map[string]string{
		nodestate.AnnNextKernel: "202601010000",
		nodestate.AnnGoalMarker: "202601010000",
	})
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	// Latest not newer than the held goal: supersede declines and logs.
	res := CheckResult{Latest: "202512010000", Arch: "x86-64", Available: true, URL: h.repo.URL()}
	if h.f.supersede(ctx, node, h.f.cfg.Features(), res, ui, "x86-64", func(string) bool { return false }) {
		t.Fatal("lagging repo must not supersede")
	}

	// stageHeldGoal: EnsureBootGoal generic error branch.
	cs := wrapStore(h)
	h.store.set("202501010000", "202601010000", "202602020000")
	uiNext := nodestate.ParseUpdate(map[string]string{nodestate.AnnNextKernel: "202601010000"})
	res2 := CheckResult{Latest: "202602020000", Arch: "x86-64", URL: h.repo.URL(), Sums: map[string]string{}}
	cs.ensureErr = errors.New("ensure failed")
	if h.f.stageHeldGoal(ctx, node, h.f.cfg.Features(), res2, uiNext, "x86-64", map[string]bool{"202501010000": true, "202601010000": true, "202602020000": true}, func(string) bool { return false }) {
		t.Fatal("held goal with ensure error must not reconverge")
	}

	// ErrGoalAbsent branch.
	cs.ensureErr = updatecore.ErrGoalAbsent
	if h.f.stageHeldGoal(ctx, node, h.f.cfg.Features(), res2, uiNext, "x86-64", map[string]bool{"202501010000": true, "202601010000": true, "202602020000": true}, func(string) bool { return false }) {
		t.Fatal("held goal absent must not reconverge")
	}

	// No repoint needed branch.
	cs.ensureErr = nil
	cs.ensureSuccess = true
	cs.ensureRepoint = false
	if h.f.stageHeldGoal(ctx, node, h.f.cfg.Features(), res2, uiNext, "x86-64", map[string]bool{"202501010000": true, "202601010000": true, "202602020000": true}, func(string) bool { return false }) {
		t.Fatal("no repoint must report no change")
	}
}

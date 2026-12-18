// Package update implements the distro-update feature (PLAN-M2): the
// per-node release check (verified index), next-kernel bootstrap and
// anchoring, defensive re-staging detection, and the update events.
// Physical staging (mount, download, extract, bootloader) is M3; the
// local boot store is injected so the logic is testable standalone.
package update

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/cron"
	"github.com/simplek8s/simplek8s-controller/internal/engine"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
	updatecore "github.com/simplek8s/simplek8s-controller/internal/updatecore"
)

// BootStore lists the release versions present on this node's boot
// partition (<boot>/simplek8s/) and stages a release onto it. The
// physical store does device discovery + mount; tests use fakes.
type BootStore interface {
	Versions(ctx context.Context) ([]string, error)
	Stage(ctx context.Context, req updatecore.StageRequest) error
	// Kernels lists staged kernel basenames (with flavor part), for
	// flavor resolution (PLAN-M5 §3.1). Foreign (non-matching) files
	// are omitted.
	Kernels(ctx context.Context) ([]string, error)
	// EnsureBootGoal verifies version's kernel file is present on the
	// boot partition and ensures the bootloader DEFAULT points at it —
	// mount, compare, re-point if needed, sync, unmount — in one
	// session (PLAN.md §3.4 ordering invariant, §3.7). ErrGoalAbsent
	// (nothing written) when the file is missing. It reports whether
	// it re-pointed: re-arm rides transitions only (decision 34).
	EnsureBootGoal(ctx context.Context, version, arch string) (repointed bool, err error)
	// Deployed reports the image checksum recorded by the last complete
	// payload sync on the boot partition ("" when unsynced/absent).
	Deployed(ctx context.Context) (checksum string, err error)
}

// Config carries the update feature's settings. Feature tuning
// (updates.* keys) comes from the per-cycle feature Config snapshot
// (PLAN-M2 3.2).
type Config struct {
	// NodeName is the node this pod is bound to.
	NodeName string
	// EventNamespace for Events (node events live in "default").
	EventNamespace string
	// Features returns the current feature config snapshot.
	Features func() config.Config
	// Keyring paths (fixed defaults, injectable for tests).
	EmbeddedKeyring string
	CustomKeyring   string
	// Store lists the versions on this node's boot partition.
	Store BootStore
	// HTTPClient for release-repo fetches.
	HTTPClient *http.Client
	// PlanConfigMapNamespace/PlanConfigMapName locates a leftover
	// M2 plan ConfigMap for the self-cleaning migration delete
	// (PLAN.md §3.4 decision 15). Empty disables the cleanup.
	PlanConfigMapNamespace string
	PlanConfigMapName      string
	Now                    func() time.Time
	Log                    *slog.Logger
}

// Feature is the distro-update feature: the per-node release check,
// staging, pod-side reboot enqueue, and leader-side per-node
// verification (PLAN.md §3.4).
type Feature struct {
	kube *kube.Client
	leas *engine.Leaser
	cfg  Config
	log  *slog.Logger
	http *http.Client

	mu         sync.Mutex
	notified   map[string]bool // rate-limited event flags
	availSeen  map[string]bool // versions for which UpdateAvailable fired
	skipLogged bool            // master-switch skip already logged at Info (edge-triggered rate limit)
	// deferLogged rate-limits the "newest release deferred" Info log
	// once per (latest, goal, reason) (PLAN.md §3.8, decision 35).
	deferLogged map[string]bool
	// lastGoal/goalKnown is the last next-kernel value the bootloader
	// was reconciled to (§3.7 change detection, in-memory).
	lastGoal  string
	goalKnown bool
	// flavor/flavorKnown is the resolved board flavor (PLAN-M5 §3.1),
	// cached per pod lifetime. A mid-life mix is Warn-logged, not
	// adopted (mixWarned).
	flavor       string
	flavorKnown  bool
	mixWarned    bool
	flavorWarned bool
	// nonQuiescent tracks nodes last seen non-quiescent (node -> goal)
	// for the UpdateApplied transition edge (§3.4 verification).
	nonQuiescent map[string]string
	// wasLeader tracks the last locally observed leadership belief for
	// the migration-cleanup acquisition edge (decision 15). Updated on
	// every local cycle (leader or not); read on the leader path.
	// plansCleaned remembers the done cleanup for the pod lifetime;
	// startCleaned the pod-start one-shot.
	wasLeader    bool
	plansCleaned bool
	startCleaned bool
}

// New builds the feature and registers its local task with the engine.
func New(e *engine.Engine, cfg Config) *Feature {
	if cfg.Features == nil {
		cfg.Features = func() config.Config { return config.Defaults() }
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.EmbeddedKeyring == "" {
		cfg.EmbeddedKeyring = updatecore.EmbeddedKeyringPath
	}
	if cfg.CustomKeyring == "" {
		cfg.CustomKeyring = updatecore.CustomKeyringPath
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	f := &Feature{
		kube:         e.Kube(),
		leas:         e.Leaser(),
		cfg:          cfg,
		log:          cfg.Log,
		http:         cfg.HTTPClient,
		notified:     map[string]bool{},
		availSeen:    map[string]bool{},
		nonQuiescent: map[string]string{},
		deferLogged:  map[string]bool{},
	}
	e.Register(f)               // leader-only: per-node verification
	e.RegisterLocal(f.RunLocal) // every pod: check + stage + enqueue
	return f
}

// RunLocal implements engine.LocalFunc (every pod, own node).
func (f *Feature) RunLocal(ctx context.Context) {
	// Leadership belief for the migration-cleanup acquisition edge,
	// plus the pod-start one-shot (decision 15, decision 26).
	f.mu.Lock()
	f.wasLeader = f.leas.Leader()
	start := !f.startCleaned
	f.startCleaned = true
	f.mu.Unlock()
	if start {
		f.cleanLeftoverEligible(ctx)
	}
	node, err := f.kube.GetNode(ctx, f.cfg.NodeName)
	if err != nil {
		f.log.Debug("update: own node not found", "err", err)
		return
	}
	fc := f.cfg.Features()
	now := f.cfg.Now()

	dirty := f.bootstrap(ctx, node)
	flavor, ok := f.flavorOf(ctx)
	if !ok {
		f.log.Debug("update: board flavor unresolved; skipping update work")
		return
	}
	if f.reconcileBootloader(ctx, node, dirty) {
		dirty = true
	}
	if dirty {
		// Bootstrap/reconcile patched the node: re-read so the
		// check claim and staging decide on a fresh view (in
		// particular, a just-anchored goal counts as held below).
		if fresh, err := f.kube.GetNode(ctx, f.cfg.NodeName); err == nil {
			node = fresh
		} else {
			f.log.Debug("update: own node re-read failed", "err", err)
		}
	}

	// Master switch (PLAN.md §3.4): update work runs only while a
	// window is open. Closed (or empty) windows skip the check/stage
	// below with no HTTP fetch and no partition mount — but never the
	// enqueue at the end (it has its own reboots-window gate).
	if cron.WindowsOpen(fc.UpdateWindows, fc.UpdateWindowGrace, now) {
		// One check per occurrence (PLAN.md §3.4, decision 21): the
		// newest occurrence at or before now, claimed with a
		// conditional RMW BEFORE fetching so pod restarts never
		// re-fetch a claimed occurrence. The claim persists in the
		// update-last-check annotation; an unparseable stored value
		// reads as absent. A covered occurrence skips the
		// check/stage only — eligibility may still need enqueueing.
		if occ, ok := cron.NewestOccurrence(fc.UpdateWindows, now); ok && f.claimCheck(ctx, node, occ) {
			f.mu.Lock()
			f.skipLogged = false
			f.mu.Unlock()

			// The check runs first: staging needs the verified
			// index (checksums).
			if res, err := f.doCheck(ctx, node, fc, flavor); err == nil {
				if f.maybeStage(ctx, node, fc, res) {
					dirty = true
				}
			} // check failure: no state change (event already fired)
		}
	} else {
		f.logWindowSkip()
	}
	if dirty {
		// Earlier steps patched the node: re-read before
		// evaluating enqueue eligibility on a fresh view.
		if fresh, err := f.kube.GetNode(ctx, f.cfg.NodeName); err == nil {
			node = fresh
		} else {
			f.log.Debug("update: own node re-read failed", "err", err)
			return
		}
	}
	// Pod-side reboot enqueue (PLAN.md §3.4, decision 31).
	f.maybeEnqueue(ctx, node, fc, now)
}

// logWindowSkip logs a skipped cycle at Info on the closed edge and at
// Debug afterwards (the PLAN.md §3.4 rate-limited log: no per-cycle
// Info spam while a window stays closed for hours).
func (f *Feature) logWindowSkip() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.skipLogged {
		f.skipLogged = true
		f.log.Info("update: window closed or empty; skipping check")
		return
	}
	f.log.Debug("update: window closed or empty; skipping check")
}

// claimCheck claims occurrence occ for this node: it returns false
// when the stored claim already covers occ (same occurrence, or a
// concurrent claim won the race), true when this pod owns the check.
func (f *Feature) claimCheck(ctx context.Context, node *kube.Node, occ time.Time) bool {
	if raw, ok := node.Metadata.Annotations[nodestate.AnnUpdateLastCheck]; ok {
		if t, err := time.Parse(time.RFC3339, raw); err == nil && !t.Before(occ) {
			return false
		}
	}
	err := nodestate.PatchTransition(ctx, f.kube, node.Metadata.Name, 3, nodestate.UpdateLastCheckBuild(occ))
	if err != nil {
		if err != nodestate.ErrAbort {
			f.log.Warn("update: check claim failed", "occurrence", occ.UTC().Format(time.RFC3339), "err", err)
		}
		return false
	}
	return true
}

// --- Bootstrap (PLAN-M2 3.5): annotation absent, local pod -----------

// bootstrap anchors next-kernel when absent: (1) running version
// present locally -> running; (2) running not present -> newest local;
// (3) nothing local -> no annotation, retry next cycle. It runs in
// every update mode (node state, not "updates").
func (f *Feature) bootstrap(ctx context.Context, node *kube.Node) bool {
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	if ui.NextKernelPresent {
		return false
	}
	if f.cfg.Store == nil {
		return false
	}
	local, err := f.cfg.Store.Versions(ctx)
	if err != nil {
		f.log.Debug("update: local version scan failed", "err", err)
		return false
	}
	if len(local) == 0 {
		return false // case 3: retry next cycle
	}
	running := updatecore.RunningVersion(node.Status.NodeInfo.KernelVersion)
	target := ""
	for _, v := range local {
		if v == running {
			target = v
			break
		}
	}
	if target == "" {
		for _, v := range local {
			if target == "" || updatecore.NewerTS(v, target) {
				target = v
			}
		}
	}
	if err := nodestate.PatchTransition(ctx, f.kube, node.Metadata.Name, 3,
		nodestate.NextKernelBuild(target, nodestate.PrecondAbsent)); err != nil {
		if err != nodestate.ErrAbort {
			f.log.Warn("update: bootstrap anchor failed", "version", target, "err", err)
		}
		return false
	}
	f.log.Info("update: bootstrapped next-kernel", "version", target)
	return true
}

// --- Staging (PLAN-M2 3.7) --------------------------------------------

// maybeStage ensures the versions this node needs are on its boot
// partition, using the verified index from a successful check. It (1)
// defensively re-stages the anchored version if its files are missing
// (no annotation change: the anchor already holds it) — unless the
// verified index no longer contains it, in which case the goal is
// corrected to the safe state instead (§3.10 path 2); and (2) stages
// the newest available release and, on success, anchors next-kernel :=
// V. It reports whether it wrote anything (anchor, re-arm, or
// correction: callers treat the cycle view as stale).
func (f *Feature) maybeStage(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult) bool {
	if f.cfg.Store == nil || res.Arch == "" {
		return false
	}
	arch := res.Arch
	localSet, deployed, ok := f.scanBootState(ctx, arch)
	if !ok {
		return false
	}
	running := updatecore.RunningVersion(node.Status.NodeInfo.KernelVersion)
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	synced := func(v string) bool {
		if !localSet[v] || deployed == "" {
			return false
		}
		sum, ok := res.Sums[updatecore.ImageArtifactName(v, arch)]
		return ok && sum != "" && deployed == sum
	}

	dirty, corrected := f.stageAnchoredGoal(ctx, node, fc, res, ui, running, arch, localSet, synced)
	if corrected {
		return dirty
	}
	if d, done := f.adoptStagedLatest(ctx, node, res, ui, running, arch, synced); done {
		return dirty || d
	}
	return f.stageNewestRelease(ctx, node, fc, res, ui, running, arch, localSet, dirty, synced)
}

// scanBootState scans the local boot partition, reports the scan-error edge,
// and returns the own-flavor local kernel set and the deployed marker.
func (f *Feature) scanBootState(ctx context.Context, arch string) (map[string]bool, string, bool) {
	local, err := f.cfg.Store.Kernels(ctx)
	deployed := ""
	if err == nil {
		deployed, err = f.cfg.Store.Deployed(ctx)
	}
	f.mu.Lock()
	if err != nil {
		f.noteScanErrorLocked(f.cfg.NodeName, true, err)
	} else {
		f.noteScanErrorLocked(f.cfg.NodeName, false, nil)
	}
	f.mu.Unlock()
	if err != nil {
		return nil, "", false
	}
	// Own-flavor files only (PLAN-M5 §3.4): foreign flavors are never
	// staged, purged around, or treated as present.
	localSet := make(map[string]bool, len(local))
	for _, name := range local {
		if ts, fa, ok := updatecore.ParseStoredKernel(name); ok && fa == arch {
			localSet[ts] = true
		}
	}
	return localSet, deployed, true
}

// stageAnchoredGoal handles an anchored goal whose version is missing locally
// or present without a matching deployed marker (part of (1) in maybeStage).
func (f *Feature) stageAnchoredGoal(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult, ui *nodestate.UpdateInfo, running, arch string, localSet map[string]bool, synced func(string) bool) (dirty, corrected bool) {
	if !ui.NextKernelPresent || ui.NextKernelParseErr != "" || ui.NextKernel == running {
		return false, false
	}
	goal := ui.NextKernel
	need := false
	if !localSet[goal] {
		if !indexHas(res, goal, arch) {
			// Positive knowledge of absence (removed from the repo, or a ts
			// that never existed): correct to the safe state instead of
			// staging (§3.10 path 2).
			return f.applySafeState(ctx, node.Metadata.Name, goal, running, arch), true
		}
		need = true
	} else if !synced(goal) && !nodestate.GoalIsPinned(ui) && indexHas(res, goal, arch) {
		need = true
	}
	if need && f.stageOne(ctx, node, fc, res, goal) && f.rearmIfCompleted(ctx, node.Metadata.Name) {
		// Staging completed a pre-pinned version (§3.4 decision 14, case 2).
		dirty = true
	}
	return dirty, false
}

func canAdoptStagedLatest(ui *nodestate.UpdateInfo, res CheckResult, running string, synced func(string) bool) bool {
	return !heldGoal(ui, running) && ui.NextKernelPresent && ui.NextKernelParseErr == "" &&
		res.Available && res.Latest != "" && res.Latest != running &&
		ui.NextKernel != res.Latest && synced(res.Latest)
}

// adoptStagedLatest implements (1b) in maybeStage: adopt a verified,
// already-local newest on a quiescent node.
func (f *Feature) adoptStagedLatest(ctx context.Context, node *kube.Node, res CheckResult, ui *nodestate.UpdateInfo, running, arch string, synced func(string) bool) (dirty, done bool) {
	if !canAdoptStagedLatest(ui, res, running, synced) {
		return false, false
	}
	if f.anchor(ctx, node, res.Latest, running) {
		f.log.Info("update: adopted already-staged release", "version", res.Latest)
		dirty = true
		if _, err := f.cfg.Store.EnsureBootGoal(ctx, res.Latest, arch); err != nil &&
			!errors.Is(err, updatecore.ErrGoalAbsent) {
			f.log.Warn("update: bootloader re-point after adopt failed; retrying next cycle", "version", res.Latest, "err", err)
		}
		f.rearmIfCompleted(ctx, node.Metadata.Name)
		return dirty, true
	}
	if !nodestate.GoalIsPinned(ui) {
		return dirty, true
	}
	return dirty, false
}

// stageNewestRelease implements (2) in maybeStage: stage the newest available
// release and, on success, anchor next-kernel := V.
func (f *Feature) stageNewestRelease(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult, ui *nodestate.UpdateInfo, running, arch string, localSet map[string]bool, dirty bool, synced func(string) bool) bool {
	if !res.Available || res.Latest == "" || res.Latest == running || ui.NextKernel == res.Latest {
		return dirty
	}
	if heldGoal(ui, running) {
		return f.stageHeldGoal(ctx, node, fc, res, ui, arch, localSet, synced)
	}
	if nodestate.GoalIsPinned(ui) {
		f.logDeferred(res.Latest, ui.NextKernel, "pinned")
		return dirty
	}
	if !synced(res.Latest) && f.stageOne(ctx, node, fc, res, res.Latest) {
		if f.anchor(ctx, node, res.Latest, running) {
			// A fresh-stage anchor changes the goal to a well-formed present
			// version: re-arm per the normal rule (§3.4 decision 14, case 1).
			dirty = true
			f.rearmIfCompleted(ctx, node.Metadata.Name)
		} else if ui.NextKernel == res.Latest && f.rearmIfCompleted(ctx, node.Metadata.Name) {
			// Staging completed a pre-pinned version.
			dirty = true
		}
	}
	return dirty
}

// stageHeldGoal handles a node whose goal is not the running version
// (PLAN.md §3.4, decision 35): a managed goal is superseded by the
// newest verified release (the goal moves only after DEFAULT does, so
// the pair never disagrees); a pinned or unknown-marker goal, or one
// whose reboot is in flight/resting, keeps ownership and is logged
// rate-limited. When a newer file is already local (the aftermath of a
// staging past the goal), DEFAULT is converged back to it (§3.7).
func (f *Feature) stageHeldGoal(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult, ui *nodestate.UpdateInfo, arch string, localSet map[string]bool, synced func(string) bool) bool {
	if f.supersede(ctx, node, fc, res, ui, arch, synced) {
		return true
	}
	if updatecore.NewerTS(res.Latest, ui.NextKernel) {
		f.logDeferred(res.Latest, ui.NextKernel, supersedeBlocked(node, res, ui, arch))
	}
	if ui.NextKernelParseErr != "" || !localSet[ui.NextKernel] ||
		!newerLocal(localSet, ui.NextKernel) {
		return false
	}
	repointed, err := f.cfg.Store.EnsureBootGoal(ctx, ui.NextKernel, arch)
	if err != nil {
		if !errors.Is(err, updatecore.ErrGoalAbsent) {
			f.log.Warn("update: bootloader reconverge failed; retrying next cycle", "version", ui.NextKernel, "err", err)
		}
		return false
	}
	if !repointed {
		return false
	}
	f.log.Info("update: bootloader default reconverged to held goal", "version", ui.NextKernel)
	return f.rearmIfCompleted(ctx, node.Metadata.Name)
}

// heldGoal reports whether the node carries a goal staging must not
// move: any present next-kernel that is not the running version
// (operator pin, staged-but-unrebooted anchor) or a malformed value
// (owned by the §3.10 correction path, never by staging).
func heldGoal(ui *nodestate.UpdateInfo, running string) bool {
	return ui.NextKernelPresent && (ui.NextKernelParseErr != "" || ui.NextKernel != running)
}

// supersede moves a managed goal to the newest verified release
// (PLAN.md §3.4, decision 35). Order is the ordering invariant: stage
// (writes DEFAULT), EnsureBootGoal (idempotent; the "already staged"
// short circuit precedes the re-point), and only then one conditional
// RMW on both keys. It reports whether the goal moved; a declined
// supersede is logged rate-limited (logDeferred) with the reason.
func (f *Feature) supersede(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult, ui *nodestate.UpdateInfo, arch string, synced func(string) bool) bool {
	goal := ui.NextKernel
	if !updatecore.NewerTS(res.Latest, goal) {
		// A lagging repository (e.g. updates.url switched to stable)
		// never rolls a goal back.
		f.log.Debug("update: newest release not newer than the held goal",
			"latest", res.Latest, "goal", goal)
		return false
	}
	if reason := supersedeBlocked(node, res, ui, arch); reason != "" {
		f.logDeferred(res.Latest, goal, reason)
		return false
	}
	if !synced(res.Latest) && !f.stageOne(ctx, node, fc, res, res.Latest, goal) {
		// stageOne already logged and evented the failure.
		return false
	}
	// DEFAULT must name V before the goal moves; the idempotent
	// "already staged" path above skips the re-point, so do it here.
	if _, err := f.cfg.Store.EnsureBootGoal(ctx, res.Latest, arch); err != nil {
		f.log.Warn("update: supersede bootloader re-point failed; goal not moved",
			"version", res.Latest, "err", err)
		return false
	}
	err := nodestate.PatchTransition(ctx, f.kube, node.Metadata.Name, 3,
		nodestate.SupersedeGoalBuild(goal, res.Latest))
	if err != nil {
		if err != nodestate.ErrAbort {
			f.log.Warn("update: supersede goal write failed",
				"from", goal, "to", res.Latest, "err", err)
		}
		return false
	}
	f.log.Info("update: pending goal superseded", "from", goal, "to", res.Latest)
	return true
}

// supersedeBlocked returns why the held goal must not be moved to
// res.Latest ("" when it may), on the fresh node object: the goal must
// be managed (not pinned, not an unknown marker), the verified index
// must carry the artifact for this flavor, and the M1 state must let the
// goal move.
func supersedeBlocked(node *kube.Node, res CheckResult, ui *nodestate.UpdateInfo, arch string) string {
	switch {
	case ui.NextKernelParseErr != "":
		return "malformed goal"
	case nodestate.GoalIsPinned(ui):
		return "pinned"
	case !nodestate.GoalIsManaged(ui):
		// Marker absent or malformed: unknown, not a pin. It becomes
		// managed on the next controller write (quiescent anchor).
		return "unknown marker"
	case !indexHas(res, res.Latest, arch):
		return "no verified artifact for flavor"
	}
	return nodestate.GoalMoveBlockedBy(node.Metadata.Annotations)
}

// logDeferred logs a deferred newest release at Info once per
// (latest, goal, reason) and at Debug afterwards: the deferral used to
// be Debug-only, which made it invisible in the field (PLAN.md §3.8).
func (f *Feature) logDeferred(latest, goal, reason string) {
	key := latest + "|" + goal + "|" + reason
	f.mu.Lock()
	seen := f.deferLogged[key]
	if !seen {
		f.deferLogged[key] = true
	}
	f.mu.Unlock()
	if seen {
		f.log.Debug("update: newest release deferred", "latest", latest, "goal", goal, "reason", reason)
		return
	}
	f.log.Info("update: newest release deferred", "latest", latest, "goal", goal, "reason", reason)
}

// newerLocal reports whether set holds a version newer than goal
// (callers pass the own-flavor local set).
func newerLocal(set map[string]bool, goal string) bool {
	for v := range set {
		if v != goal && updatecore.NewerTS(v, goal) {
			return true
		}
	}
	return false
}

// indexHas reports whether the verified index contains a kernel
// artifact for ts on arch (PLAN.md §3.10 path 2: positive knowledge
// of absence vs transient staging failure).
func indexHas(res CheckResult, ts, arch string) bool {
	for file := range res.Sums {
		if v, fa, ok := updatecore.ParseImgRelease(file); ok && v == ts && fa == arch {
			return true
		}
	}
	return false
}

// stageOne stages one release ts onto the local boot partition. It
// returns true on success; a failure fires a rate-limited
// UpdateStagingSkipped (no annotation change, no cluster impact).
// protect names extra versions the purge must keep (the goal a supersede
// is replacing, PLAN.md §3.4 decision 35).
func (f *Feature) stageOne(ctx context.Context, node *kube.Node, fc config.Config, res CheckResult, v string, protect ...string) bool {
	artifact := updatecore.ImageArtifactName(v, res.Arch)
	checksum, ok := res.Sums[artifact]
	if !ok {
		f.log.Warn("update: no verified checksum for version; not staging",
			"version", v, "artifact", artifact)
		return false
	}
	req := updatecore.StageRequest{
		Version:         v,
		Arch:            res.Arch,
		Checksum:        checksum,
		ArtifactFile:    artifact,
		RepoBase:        res.URL,
		Preserve:        fc.UpdatePreserve,
		MaxPercentUsage: fc.UpdateMaxPercentUsage,
		Running:         updatecore.RunningVersion(node.Status.NodeInfo.KernelVersion),
		Protect:         protect,
	}
	if err := f.cfg.Store.Stage(ctx, req); err != nil {
		f.log.Warn("update: staging skipped", "version", v, "err", err)
		f.event(node.Metadata.Name, "UpdateStagingSkipped",
			fmt.Sprintf("staging %s skipped: %v", v, err), true)
		return false
	}
	f.event(node.Metadata.Name, "UpdateStaged",
		fmt.Sprintf("staged release %s on %s", v, node.Status.NodeInfo.Architecture), false)
	f.log.Info("update: staged release", "version", v)
	return true
}

// anchor sets next-kernel := version when the node is quiescent (writer
// discipline, PLAN-M2 3.5): a held/re-pinned value is never clobbered.
// The M2 reboot-eligible plan trigger is abolished (PLAN.md §3.4
// decision 12): the anchor carries no trigger — pod-side enqueue
// replaces it. It reports whether the patch landed.
func (f *Feature) anchor(ctx context.Context, node *kube.Node, version, running string) bool {
	build := nodestate.NextKernelBuild(version, nodestate.PrecondAnchor(running))
	if err := nodestate.PatchTransition(ctx, f.kube, node.Metadata.Name, 3, build); err != nil {
		if err != nodestate.ErrAbort {
			f.log.Warn("update: anchor failed", "version", version, "err", err)
		}
		return false
	}
	f.log.Info("update: anchored next-kernel", "version", version)
	return true
}

// --- Check (PLAN-M2 3.6) ------------------------------------------------

// doCheck runs the verified release check and applies its events:
// UpdateAvailable (once per version) or a rate-limited UpdateCheckError.
// It returns the (possibly empty) result and the error; a failure never
// changes any state. Staging is a separate step (maybeStage) that runs
// only after a successful check, since it needs the verified index.
func (f *Feature) doCheck(ctx context.Context, node *kube.Node, fc config.Config, flavor string) (CheckResult, error) {
	ui := nodestate.ParseUpdate(node.Metadata.Annotations)
	repoURL := ui.UpdateURL
	if repoURL == "" {
		repoURL = fc.UpdateURL
	}
	res, err := f.Check(ctx, node, repoURL, flavor)
	f.mu.Lock()
	failed := err != nil
	if !failed {
		if res.Available && !f.availSeen[res.Latest] {
			f.availSeen[res.Latest] = true
			f.event(node.Metadata.Name, "UpdateAvailable",
				fmt.Sprintf("release %s available (running %s, repo %s)", res.Latest, res.Running, res.URL), false)
			f.log.Info("update: new release available",
				"latest", res.Latest, "running", res.Running, "url", res.URL)
		}
		f.noteCheckErrorLocked(node.Metadata.Name, false)
	} else {
		f.noteCheckErrorLocked(node.Metadata.Name, true)
	}
	f.mu.Unlock()
	if failed {
		f.log.Warn("update: check failed", "url", repoURL, "err", err)
	}
	return res, err
}

// noteCheckErrorLocked fires UpdateCheckError on the false->true edge
// of the failing state (rate-limited: one event per failing stretch).
// Callers hold f.mu.
func (f *Feature) noteCheckErrorLocked(nodeName string, active bool) {
	key := "checkerror:" + nodeName
	if active && !f.notified[key] {
		f.notified[key] = true
		f.event(nodeName, "UpdateCheckError", "release check failed; see controller logs", true)
	}
	if !active {
		delete(f.notified, key)
	}
}

// noteScanErrorLocked logs a Warn on the false->true edge of a boot-
// partition scan failure (rate-limited: one line per failing stretch, not
// every check cycle). The node is the local one (constant per pod), so it
// is used only as the rate-limit key, not echoed in the line. Callers hold
// f.mu.
func (f *Feature) noteScanErrorLocked(nodeName string, active bool, err error) {
	key := "scanerror:" + nodeName
	if active && !f.notified[key] {
		f.notified[key] = true
		f.log.Warn("update: boot partition scan failed; not staging", "err", err)
	}
	if !active {
		delete(f.notified, key)
	}
}

// --- Events -------------------------------------------------------------

// event records a controller Event regarding the given node.
func (f *Feature) event(nodeName, reason, message string, warning bool) {
	ev := &kube.Event{}
	ev.Metadata.Namespace = f.cfg.EventNamespace
	ev.Metadata.GenerateName = "update-"
	ev.InvolvedObject.Kind = "Node"
	ev.InvolvedObject.Name = nodeName
	ev.Reason = reason
	ev.Message = message
	ev.Type = "Normal"
	// Timestamps are ours to set: the API server leaves a direct
	// CREATE untouched, and empty times render as `<unknown>`.
	now := kube.Time(time.Now().UTC())
	ev.FirstTimestamp = now
	ev.LastTimestamp = now
	ev.Count = 1
	if warning {
		ev.Type = "Warning"
	}
	if err := f.kube.CreateEvent(context.WithoutCancel(context.Background()), f.cfg.EventNamespace, ev); err != nil {
		f.log.Debug("update: event creation failed", "reason", reason, "err", err)
	}
}

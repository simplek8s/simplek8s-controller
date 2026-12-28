// Package admission implements the per-node reboot admission checks shared
// by the HTTP API (POST /api/v1/reboots) and the scheduled reboot-at
// annotation processor (PLAN.md §3.5).
package admission

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/config"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// Config configures an Admitter.
type Config struct {
	Kube *kube.Client
	// PodNamespace is where the controller's pods run (POD_NAMESPACE);
	// used by admission check 3 (controller pod Running on the node).
	PodNamespace string
	// PodSelector identifies the controller's pods by label.
	PodSelector map[string]string
	// Features returns the current feature config snapshot; admission
	// reads reboots.windows from it (PLAN.md §3.5).
	Features func() config.Config
	Now      func() time.Time
	Log      *slog.Logger
}

// Admitter runs the per-node admission checks and writes the atomic
// admission patch.
type Admitter struct {
	cfg Config
}

// New builds an Admitter.
func New(cfg Config) *Admitter {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Features == nil {
		cfg.Features = config.Defaults
	}
	return &Admitter{cfg: cfg}
}

// Options are the per-node admission options.
type Options struct {
	Force bool
	By    string
	Now   time.Time
	// Prepare, when non-nil, is evaluated inside the conditional
	// admission patch against the fresh node. It returns extra annotation
	// changes to merge into the same patch (nil deletes a key); ok=false
	// aborts the admission without writing (precondition lost).
	Prepare func(fresh *kube.Node) (anns map[string]any, ok bool)
}

// Admit runs the per-node admission checks (PLAN.md §3.5) and writes the
// atomic admission patch. It returns (0, "") on success, else the
// admission-check status code and a reason.
func (a *Admitter) Admit(ctx context.Context, name string, opts Options) (int, string) {
	now := opts.Now
	if now.IsZero() {
		now = a.cfg.Now()
	}
	if code, reason := a.precheck(ctx, name, opts.Force); code != 0 {
		return code, reason
	}
	reqID, err := newRequestID(now)
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	err = nodestate.PatchTransition(ctx, a.cfg.Kube, name, 3, func(n *kube.Node) (map[string]any, bool) {
		fresh := nodestate.Parse(n.Metadata.Annotations)
		if !reRequestable(fresh) {
			return nil, false
		}
		return admissionPatch(n, now, reqID, opts)
	})
	if err != nil {
		return admissionError(err)
	}
	return 0, ""
}

// precheck evaluates the read-only admission gates in PLAN.md §3.5 order.
func (a *Admitter) precheck(ctx context.Context, name string, force bool) (int, string) {
	// NoWindowsConfigured is evaluated first, before the per-node
	// checks (PLAN.md §3.5): it is global and cheap, so an empty
	// reboots.windows wins over per-node outcomes (an unknown node
	// with empty windows gets the 422, not a 404). Forced requests
	// bypass windows like they bypass PDB.
	if !force && len(a.cfg.Features().RebootWindows) == 0 {
		a.cfg.Log.Debug("reboot admission rejected: no windows", "node", name)
		return http.StatusUnprocessableEntity, "NoWindowsConfigured: no reboot windows configured (reboots.windows is empty)"
	}
	node, err := a.cfg.Kube.GetNode(ctx, name)
	if err != nil {
		if kube.IsNotFound(err) {
			return http.StatusNotFound, "node not found"
		}
		return http.StatusServiceUnavailable, "API server unreachable"
	}
	if !node.Ready() {
		return http.StatusUnprocessableEntity, "node not Ready"
	}
	if !a.controllerPodRunning(ctx, node) {
		return http.StatusUnprocessableEntity, "controller pod not Running on node"
	}
	st := nodestate.Parse(node.Metadata.Annotations)
	if !reRequestable(st) {
		return http.StatusConflict, "state is not re-requestable: " + describeState(st)
	}
	return 0, ""
}

func admissionPatch(n *kube.Node, now time.Time, reqID string, opts Options) (map[string]any, bool) {
	patch := nodestate.AdmissionPatch(n.Metadata.ResourceVersion, now, reqID, opts.By, opts.Force)
	if opts.Prepare == nil {
		return patch, true
	}
	extra, ok := opts.Prepare(n)
	if !ok {
		return nil, false
	}
	anns := patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	for k, v := range extra {
		anns[k] = v
	}
	return patch, true
}

func admissionError(err error) (int, string) {
	if errors.Is(err, nodestate.ErrAbort) || kube.IsConflict(err) {
		return http.StatusConflict, "state changed during admission"
	}
	return http.StatusServiceUnavailable, "API server unreachable"
}

// reRequestable: state absent, completed, or failed (PLAN.md §3.5 check 4).
// A corrupt reboot-state is never re-requestable (M1 §3.3.3).
func reRequestable(st *nodestate.NodeState) bool {
	if st.State == nil || !st.State.Present {
		return true
	}
	if st.State.ParseError != "" {
		return false
	}
	return st.State.State == nodestate.Completed || st.State.State == nodestate.Failed
}

func describeState(st *nodestate.NodeState) string {
	if st.State.ParseError != "" {
		return "corrupt"
	}
	return string(st.State.State)
}

// controllerPodRunning implements admission check 3.
func (a *Admitter) controllerPodRunning(ctx context.Context, node *kube.Node) bool {
	pods, err := a.cfg.Kube.ListPods(ctx)
	if err != nil {
		return false
	}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != node.Metadata.Name {
			continue
		}
		if a.cfg.PodNamespace != "" && p.Metadata.Namespace != a.cfg.PodNamespace {
			continue
		}
		if !labelsMatch(p.Metadata.Labels, a.cfg.PodSelector) {
			continue
		}
		if p.Running() {
			return true
		}
	}
	return false
}

func labelsMatch(labels, selector map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// newRequestID builds "<RFC3339 UTC>-<6 random hex>" (M1 §3.3).
func newRequestID(now time.Time) (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("admission: random: %w", err)
	}
	return now.UTC().Format(time.RFC3339) + "-" + hex.EncodeToString(b), nil
}

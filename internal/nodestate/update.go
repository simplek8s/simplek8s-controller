// Update annotations (PLAN-M2 3.4/3.8): orthogonal to the four reboot
// annotations. next-kernel is the permanent per-node boot intent
// (source of truth; == running is quiescent); update-url is an
// operator-only per-node release-repo override; reboot-eligible is a
// transient plan trigger the local pod sets on a fresh full-mode stage
// and the leader clears once the node is quiescent. (Design note:
// PLAN-M2 3.4 names exactly two; reboot-eligible is the M4 third.)
package nodestate

import (
	"regexp"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
)

const (
	AnnNextKernel = "simplek8s.org/next-kernel"
	// AnnGoalMarker is the controller-computed twin of AnnNextKernel:
	// the value the controller itself last installed as the goal
	// (PLAN.md §3.4, decision 35). The operator never writes it; a goal
	// is *managed* when it equals this value and *pinned* (an operator
	// edit) when the marker is present and different.
	AnnGoalMarker      = "simplek8s.org/controller-next-kernel"
	AnnUpdateURL       = "simplek8s.org/update-url"
	AnnRebootEligible  = "simplek8s.org/reboot-eligible"
	AnnUpdateLastCheck = "simplek8s.org/update-last-check"
)

// versionRe validates a next-kernel value: a release timestamp (digits).
var versionRe = regexp.MustCompile(`^[0-9]{6,20}$`)

// UpdateInfo is the parsed view of a node's update annotations.
type UpdateInfo struct {
	NextKernelPresent  bool
	NextKernel         string // "" when absent
	NextKernelParseErr string // non-empty when present but not a valid version
	// Marker is the controller-computed goal marker (AnnGoalMarker):
	// the goal the controller itself installed. MarkerPresent reports
	// mere presence; a malformed value renders as present-but-unknown
	// (MarkerParseErr), never as a pin.
	MarkerPresent          bool
	Marker                 string // "" when absent
	MarkerParseErr         string // non-empty when present but not a valid version
	UpdateURL              string // "" when absent
	RebootEligiblePresent  bool
	RebootEligible         string // "" when absent
	RebootEligibleParseErr string // non-empty when present but not a valid version
	// LastCheck is the raw newest-checked-occurrence value
	// (RFC3339 UTC occurrence start, PLAN.md §3.4); LastCheckPresent
	// reports mere presence — parsing is the writer's job, and an
	// unparseable value reads as absent.
	LastCheckPresent bool
	LastCheck        string // "" when absent
}

// ParseUpdate decodes the update annotations tolerantly (a corrupt value
// never panics; it renders as present-but-unusable).
func ParseUpdate(annotations map[string]string) *UpdateInfo {
	ui := &UpdateInfo{}
	if raw, ok := annotations[AnnNextKernel]; ok {
		ui.NextKernelPresent = true
		ui.NextKernel = raw
		if !versionRe.MatchString(raw) {
			ui.NextKernelParseErr = "invalid version " + raw
		}
	}
	ui.UpdateURL = annotations[AnnUpdateURL]
	if raw, ok := annotations[AnnGoalMarker]; ok {
		ui.MarkerPresent = true
		ui.Marker = raw
		if !versionRe.MatchString(raw) {
			ui.MarkerParseErr = "invalid version " + raw
		}
	}
	if raw, ok := annotations[AnnUpdateLastCheck]; ok {
		ui.LastCheckPresent = true
		ui.LastCheck = raw
	}
	if raw, ok := annotations[AnnRebootEligible]; ok {
		ui.RebootEligiblePresent = true
		ui.RebootEligible = raw
		if !versionRe.MatchString(raw) {
			ui.RebootEligibleParseErr = "invalid version " + raw
		}
	}
	return ui
}

// GoalIsManaged reports whether the goal is the controller's own: the
// marker is present, well-formed and equal to next-kernel (§3.4,
// decision 35). Only a managed goal may be superseded.
func GoalIsManaged(ui *UpdateInfo) bool {
	return ui != nil && ui.NextKernelPresent && ui.MarkerPresent &&
		ui.MarkerParseErr == "" && ui.Marker == ui.NextKernel
}

// GoalIsPinned reports whether the goal is an operator edit: the
// marker is present (well-formed) and differs from next-kernel. A
// missing or malformed marker is *unknown*, never a pin, so a rollout
// of pods that predate the annotation cannot freeze nodes.
func GoalIsPinned(ui *UpdateInfo) bool {
	return ui != nil && ui.NextKernelPresent && ui.MarkerPresent &&
		ui.MarkerParseErr == "" && ui.Marker != ui.NextKernel
}

// NextKernelPatch is the merge-patch section setting next-kernel to
// version, carrying the goal marker in the same patch (PLAN.md §3.6:
// the annotation is never written alone) and the fresh resourceVersion.
func NextKernelPatch(rv, version string) map[string]any {
	return annotationsPatch(rv, map[string]any{
		AnnNextKernel: version,
		AnnGoalMarker: version,
	})
}

// NextKernelBuild returns a BuildFunc that sets next-kernel to version
// only when precond holds on the FRESH node (writer discipline,
// PLAN-M2 3.5: every controller write is a conditional RMW; a
// concurrent operator edit is re-evaluated, never clobbered).
func NextKernelBuild(version string, precond func(ui *UpdateInfo) bool) BuildFunc {
	return func(node *kube.Node) (map[string]any, bool) {
		if !precond(ParseUpdate(node.Metadata.Annotations)) {
			return nil, false
		}
		return NextKernelPatch(node.Metadata.ResourceVersion, version), true
	}
}

// ClearRebootEligiblePatch deletes the reboot-eligible annotation (the
// leader's idempotent clear once a node is quiescent, PLAN-M2 3.8).
func ClearRebootEligiblePatch(rv string) map[string]any {
	return annotationsPatch(rv, map[string]any{AnnRebootEligible: nil})
}

// UpdateLastCheckPatch is the merge-patch section claiming occurrence
// occ (RFC3339 UTC) as checked.
func UpdateLastCheckPatch(rv, occ string) map[string]any {
	return annotationsPatch(rv, map[string]any{AnnUpdateLastCheck: occ})
}

// UpdateLastCheckBuild returns a BuildFunc that claims occ only when
// the FRESH stored value is absent, unparseable, or older than occ
// (the per-occurrence claim, PLAN.md §3.4 decision 21: a concurrent
// claim for occ or newer wins, never clobbered).
func UpdateLastCheckBuild(occ time.Time) BuildFunc {
	occStr := occ.UTC().Format(time.RFC3339)
	return func(node *kube.Node) (map[string]any, bool) {
		if raw, ok := node.Metadata.Annotations[AnnUpdateLastCheck]; ok {
			if t, err := time.Parse(time.RFC3339, raw); err == nil && !t.Before(occ) {
				return nil, false
			}
		}
		return UpdateLastCheckPatch(node.Metadata.ResourceVersion, occStr), true
	}
}

// PrecondAbsent: bootstrap only (the annotation is absent).
func PrecondAbsent(ui *UpdateInfo) bool { return !ui.NextKernelPresent }

// PrecondAnchor: the fresh-stage anchor (PLAN.md §3.6) — absent, or the
// node already boots what it reports running — and the goal is not
// pinned. A pinned goal freezes the quiescent anchor too (§3.4,
// decision 35); an *unknown* marker is not a pin, so the anchor proceeds
// and stamps the marker.
func PrecondAnchor(running string) func(*UpdateInfo) bool {
	return func(ui *UpdateInfo) bool {
		if GoalIsPinned(ui) {
			return false
		}
		return !ui.NextKernelPresent || ui.NextKernel == running
	}
}

// SupersedeGoalBuild returns a BuildFunc that moves a managed goal from
// goal to version (PLAN.md §3.4, decision 35). It lands only when, on the
// FRESH node, the goal is still exactly goal, is still managed (the
// marker equals it) and the M1 state still lets the goal move: a
// concurrent operator edit turns the goal into a pin (and an M1
// transition moves the node) — both abort the write, never clobbering.
func SupersedeGoalBuild(goal, version string) BuildFunc {
	return func(node *kube.Node) (map[string]any, bool) {
		ui := ParseUpdate(node.Metadata.Annotations)
		if !ui.NextKernelPresent || ui.NextKernel != goal || !GoalIsManaged(ui) {
			return nil, false
		}
		if GoalMoveBlockedBy(node.Metadata.Annotations) != "" {
			return nil, false
		}
		return NextKernelPatch(node.Metadata.ResourceVersion, version), true
	}
}

// GoalMoveBlockedBy reports why a held goal must not be moved to a newer
// release ("" when it may), from the node's M1 reboot annotations
// (PLAN.md §3.4, decision 35): absent, or requested (a queued request
// carries no version, so the reboot boots whatever DEFAULT names).
// In-flight (draining/rebooting), resting (completed) and alarm (failed)
// states are excluded, as is a corrupt annotation.
func GoalMoveBlockedBy(annotations map[string]string) string {
	switch st := Parse(annotations).State; {
	case st == nil:
		return ""
	case st.ParseError != "":
		return "corrupt reboot state"
	case st.State == Requested:
		return ""
	case st.State == Draining || st.State == Rebooting:
		return "reboot in flight"
	default:
		return "resting state"
	}
}

// PrecondValue: reset (the value is still exactly the given version).
func PrecondValue(v string) func(*UpdateInfo) bool {
	return func(ui *UpdateInfo) bool { return ui.NextKernelPresent && ui.NextKernel == v }
}

// CorrectGoalBuild returns a BuildFunc that corrects next-kernel to
// the safe state (PLAN.md §3.10): set to target, or delete the
// annotation when target is "". It lands only when the fresh value is
// still exactly badVal — a concurrent operator edit is re-evaluated,
// never clobbered.
func CorrectGoalBuild(badVal, target string) BuildFunc {
	return func(node *kube.Node) (map[string]any, bool) {
		ui := ParseUpdate(node.Metadata.Annotations)
		if !ui.NextKernelPresent || ui.NextKernel != badVal {
			return nil, false
		}
		if target == "" {
			return annotationsPatch(node.Metadata.ResourceVersion, map[string]any{
				AnnNextKernel: nil,
				AnnGoalMarker: nil,
			}), true
		}
		return NextKernelPatch(node.Metadata.ResourceVersion, target), true
	}
}

// Package nodestate implements the four-annotation reboot state model on
// Node objects (M1 §3.3): parse (tolerant of corruption), serialize,
// the RMW discipline for the shared reboot-status annotation, and the
// conditional-transition patch discipline (M1 §3.3.2).
package nodestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
)

// Annotation keys (M1 §3.3). A node participates in the reboot lifecycle
// iff reboot-state is present.
const (
	AnnState   = "simplek8s.org/reboot-state"
	AnnRequest = "simplek8s.org/reboot-request"
	AnnExec    = "simplek8s.org/reboot-exec"
	AnnStatus  = "simplek8s.org/reboot-status"
)

// State is a reboot lifecycle state.
type State string

const (
	Requested State = "requested"
	Draining  State = "draining"
	Rebooting State = "rebooting"
	Completed State = "completed"
	Failed    State = "failed"
)

// StateInfo is the parsed reboot-state annotation.
type StateInfo struct {
	Present    bool
	State      State
	Since      time.Time
	Raw        string
	ParseError string // non-empty when present but corrupt (M1 §3.3.3)
}

// RequestInfo is the parsed reboot-request annotation.
type RequestInfo struct {
	Present    bool
	ID         string
	By         string // omitted when absent
	Force      bool
	ParseError string
}

// ExecInfo is the parsed reboot-exec annotation (local-pod owned).
type ExecInfo struct {
	Present        bool
	IssuedAt       time.Time
	BootID         string
	Attempt        int
	ExecutorPodUID string
	ConfirmedAt    *time.Time
	ParseError     string
}

// StatusInfo is the parsed reboot-status annotation (shared value, RMW).
type StatusInfo struct {
	Present      bool
	ParseError   string // non-empty => whole annotation unreadable
	BlockedBy    []string
	Error        string
	CordonedPrev *bool // nil = field absent
}

// NodeState is the parsed view of a node's reboot annotations.
type NodeState struct {
	State   *StateInfo
	Request *RequestInfo
	Exec    *ExecInfo
	Status  *StatusInfo
}

// InLifecycle reports whether the node participates (reboot-state present,
// corrupt or not).
func (s *NodeState) InLifecycle() bool {
	return s.State != nil && s.State.Present
}

// InFlight reports whether the node holds a concurrency slot:
// draining/rebooting, or a corrupt reboot-state (M1 §3.3.3: conservative).
func (s *NodeState) InFlight() bool {
	if s.State == nil {
		return false
	}
	if s.State.ParseError != "" {
		return true
	}
	return s.State.State == Draining || s.State.State == Rebooting
}

// Parse decodes the four annotations tolerantly: a corrupt annotation never
// panics; its fields render as absent and ParseError is set (M1 §3.3.3).
func Parse(annotations map[string]string) *NodeState {
	return &NodeState{
		State:   parseState(annotations),
		Request: parseRequest(annotations),
		Exec:    parseExec(annotations),
		Status:  parseStatus(annotations),
	}
}

func parseState(annotations map[string]string) *StateInfo {
	raw, ok := annotations[AnnState]
	if !ok {
		return nil
	}
	st := &StateInfo{Present: true, Raw: raw}
	var v struct {
		State string `json:"state"`
		Since string `json:"since"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v.State == "" || v.Since == "" {
		st.ParseError = "unparseable reboot-state: " + raw
		if v.Since != "" {
			if t, err := time.Parse(time.RFC3339, v.Since); err == nil {
				st.Since = t
			}
		}
		return st
	}
	st.State = State(v.State)
	if t, err := time.Parse(time.RFC3339, v.Since); err != nil {
		st.ParseError = "bad since: " + v.Since
	} else {
		st.Since = t
	}
	return st
}

func parseRequest(annotations map[string]string) *RequestInfo {
	raw, ok := annotations[AnnRequest]
	if !ok {
		return nil
	}
	ri := &RequestInfo{Present: true}
	var v struct {
		ID    string `json:"id"`
		By    string `json:"by"`
		Force bool   `json:"force"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		ri.ParseError = "unparseable reboot-request"
		// force defaults to false: never assume force from a corrupt
		// annotation (M1 §3.3.3).
	} else {
		ri.ID, ri.By, ri.Force = v.ID, v.By, v.Force
	}
	return ri
}

func parseExec(annotations map[string]string) *ExecInfo {
	raw, ok := annotations[AnnExec]
	if !ok {
		return nil
	}
	ei := &ExecInfo{Present: true}
	var v struct {
		IssuedAt       string  `json:"issuedAt"`
		BootID         string  `json:"bootId"`
		Attempt        int     `json:"attempt"`
		ExecutorPodUID string  `json:"executorPodUID"`
		ConfirmedAt    *string `json:"confirmedAt"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v.IssuedAt == "" {
		ei.ParseError = "unparseable reboot-exec"
		return ei
	}
	t, err := time.Parse(time.RFC3339, v.IssuedAt)
	if err != nil {
		ei.ParseError = "bad issuedAt"
		return ei
	}
	ei.IssuedAt = t
	ei.BootID = v.BootID
	ei.Attempt = v.Attempt
	ei.ExecutorPodUID = v.ExecutorPodUID
	if v.ConfirmedAt != nil {
		if t, err := time.Parse(time.RFC3339, *v.ConfirmedAt); err == nil {
			ei.ConfirmedAt = &t
		}
	}
	return ei
}

func parseStatus(annotations map[string]string) *StatusInfo {
	raw, ok := annotations[AnnStatus]
	if !ok {
		return nil
	}
	si := &StatusInfo{Present: true}
	var v struct {
		BlockedBy    []string `json:"blockedBy"`
		Error        string   `json:"error"`
		CordonedPrev *bool    `json:"cordonedPrev"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		si.ParseError = "unparseable reboot-status"
		// fields render as absent; cordonedPrev is UNREADABLE, which
		// callers must treat as "do not uncordon" (M1 §3.3.2).
	} else {
		si.BlockedBy = v.BlockedBy
		si.Error = v.Error
		si.CordonedPrev = v.CordonedPrev
	}
	return si
}

// --- Serialization -------------------------------------------------------

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// StateValue serializes reboot-state (state+since are one atomic unit).
func StateValue(state State, since time.Time) string {
	return marshal(struct {
		State string `json:"state"`
		Since string `json:"since"`
	}{State: string(state), Since: since.UTC().Format(time.RFC3339)})
}

// RequestValue serializes reboot-request ("by" omitted when absent).
func RequestValue(id, by string, force bool) string {
	v := struct {
		ID    string `json:"id"`
		By    string `json:"by,omitempty"`
		Force bool   `json:"force"`
	}{id, by, force}
	return marshal(v)
}

// ExecValue serializes reboot-exec (confirmedAt omitted when nil).
func ExecValue(e ExecInfo) string {
	v := struct {
		IssuedAt       string  `json:"issuedAt"`
		BootID         string  `json:"bootId"`
		Attempt        int     `json:"attempt"`
		ExecutorPodUID string  `json:"executorPodUID"`
		ConfirmedAt    *string `json:"confirmedAt,omitempty"`
	}{}
	v.IssuedAt = e.IssuedAt.UTC().Format(time.RFC3339)
	v.BootID = e.BootID
	v.Attempt = e.Attempt
	v.ExecutorPodUID = e.ExecutorPodUID
	if e.ConfirmedAt != nil {
		s := e.ConfirmedAt.UTC().Format(time.RFC3339)
		v.ConfirmedAt = &s
	}
	return marshal(v)
}

// StatusValue serializes reboot-status with only the relevant fields;
// returns "" when no field remains (caller must delete the key).
func StatusValue(s StatusInfo) string {
	v := struct {
		BlockedBy    []string `json:"blockedBy,omitempty"`
		Error        string   `json:"error,omitempty"`
		CordonedPrev *bool    `json:"cordonedPrev,omitempty"`
	}{}
	v.BlockedBy = s.BlockedBy
	v.Error = s.Error
	v.CordonedPrev = s.CordonedPrev
	if v.BlockedBy == nil && v.Error == "" && v.CordonedPrev == nil {
		return ""
	}
	return marshal(v)
}

// MergeStatus is the RMW step for the shared reboot-status annotation
// (M1 §3.3.2): parse the fresh value, apply only the caller's field changes,
// re-serialize. A corrupt fresh value renders as all fields absent.
func MergeStatus(freshRaw string, mutate func(*StatusInfo)) string {
	si := &StatusInfo{Present: freshRaw != ""}
	if freshRaw != "" {
		var v struct {
			BlockedBy    []string `json:"blockedBy"`
			Error        string   `json:"error"`
			CordonedPrev *bool    `json:"cordonedPrev"`
		}
		if err := json.Unmarshal([]byte(freshRaw), &v); err != nil {
			si.ParseError = "unparseable reboot-status"
		} else {
			si.BlockedBy = v.BlockedBy
			si.Error = v.Error
			si.CordonedPrev = v.CordonedPrev
		}
	}
	mutate(si)
	return StatusValue(*si)
}

// --- Patch builders (merge-patch+json, always with fresh resourceVersion) -

// annotationsPatch returns the metadata.annotations merge-patch section.
// A nil value deletes the annotation key.
func annotationsPatch(rv string, anns map[string]any) map[string]any {
	return map[string]any{
		"metadata": map[string]any{
			"resourceVersion": rv,
			"annotations":     anns,
		},
	}
}

// AdmissionPatch (API, M1 §3.9): fresh requested state + fresh request,
// exec and status cleared atomically.
func AdmissionPatch(rv string, since time.Time, reqID, by string, force bool) map[string]any {
	return annotationsPatch(rv, map[string]any{
		AnnState:   StateValue(Requested, since),
		AnnRequest: RequestValue(reqID, by, force),
		AnnExec:    nil,
		AnnStatus:  nil,
	})
}

// EnqueueControllerBuild (update pod, PLAN.md §4.3 D31):
// reboot-state := requested with a controller-issued request
// (requestedBy "controller", fresh id, force false — the same
// four-annotation state the M1 API writes), only when the fresh state
// is absent AND the fresh boot goal still matches (goal unchanged,
// still non-quiescent). Goal-file presence was verified by the caller
// just before, in the same code path (the ordering invariant); a
// concurrent operator edit is re-evaluated, never clobbered.
func EnqueueControllerBuild(since time.Time, reqID, goal, running string) BuildFunc {
	return func(node *kube.Node) (map[string]any, bool) {
		st := Parse(node.Metadata.Annotations)
		if st.State != nil && st.State.Present {
			return nil, false // anything present (incl. corrupt): never clobber
		}
		ui := ParseUpdate(node.Metadata.Annotations)
		if !ui.NextKernelPresent || ui.NextKernelParseErr != "" || ui.NextKernel != goal {
			return nil, false // goal moved under us
		}
		if ui.NextKernel == running {
			return nil, false // quiescent now (e.g. rebooted out of band)
		}
		return AdmissionPatch(node.Metadata.ResourceVersion, since, reqID, "controller", false), true
	}
}

// RearmBuild (update pod, PLAN.md §4.3 D14): clear a completed
// M1 state so the next version can be attempted. Absent is a no-op
// skip (nothing to clear); failed is never cleared (operator alarm —
// it exits only via DELETE (§4.3 D30); anything else is left alone.
func RearmBuild() BuildFunc {
	return func(node *kube.Node) (map[string]any, bool) {
		st := Parse(node.Metadata.Annotations)
		if st.State == nil || !st.State.Present || st.State.ParseError != "" {
			return nil, false
		}
		if st.State.State != Completed {
			return nil, false
		}
		return ClearPatch(node.Metadata.ResourceVersion, false), true
	}
}

// ToDrainingPatch (orchestrator): state+status(+cordonedPrev) and the cordon
// in one atomic patch; blockedBy is dropped from the fresh status.
func ToDrainingPatch(rv string, now time.Time, freshStatusRaw string, wasCordoned bool) map[string]any {
	status := MergeStatus(freshStatusRaw, func(s *StatusInfo) {
		s.BlockedBy = nil
		if wasCordoned {
			t := true
			s.CordonedPrev = &t
		}
	})
	ann := map[string]any{
		AnnState: StateValue(Draining, now),
	}
	if status != "" {
		ann[AnnStatus] = status
	} else {
		ann[AnnStatus] = nil
	}
	p := annotationsPatch(rv, ann)
	p["spec"] = map[string]any{"unschedulable": true}
	return p
}

// ToRebootingPatch (orchestrator).
func ToRebootingPatch(rv string, now time.Time) map[string]any {
	return annotationsPatch(rv, map[string]any{
		AnnState: StateValue(Rebooting, now),
	})
}

// ToCompletedPatch (orchestrator).
func ToCompletedPatch(rv string, now time.Time) map[string]any {
	return annotationsPatch(rv, map[string]any{
		AnnState: StateValue(Completed, now),
	})
}

// ToFailedPatch (orchestrator or local pod): state + error in the SAME
// patch (M1 §3.3.2: whoever wins the state patch owns the error).
func ToFailedPatch(rv string, now time.Time, freshStatusRaw, errMsg string) map[string]any {
	status := MergeStatus(freshStatusRaw, func(s *StatusInfo) {
		s.Error = errMsg
	})
	return annotationsPatch(rv, map[string]any{
		AnnState:  StateValue(Failed, now),
		AnnStatus: statusOrNil(status),
	})
}

func statusOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// IssuedExecPatch (local pod): the one-patch record just before nsenter.
func IssuedExecPatch(rv string, e ExecInfo) map[string]any {
	return annotationsPatch(rv, map[string]any{
		AnnExec: ExecValue(e),
	})
}

// ClearPatch (any pod, M1 §3.9): all four keys to null in one patch;
// unschedulable=false only per the caller's rule.
func ClearPatch(rv string, uncordon bool) map[string]any {
	p := annotationsPatch(rv, map[string]any{
		AnnState:   nil,
		AnnRequest: nil,
		AnnExec:    nil,
		AnnStatus:  nil,
	})
	if uncordon {
		p["spec"] = map[string]any{"unschedulable": false}
	}
	return p
}

// StatusPatch (orchestrator): RMW write of reboot-status only (M1 §3.3.2).
// Used for the per-cycle blockedBy update while requested.
func StatusPatch(rv string, freshRaw string, mutate func(*StatusInfo)) map[string]any {
	status := MergeStatus(freshRaw, mutate)
	return annotationsPatch(rv, map[string]any{
		AnnStatus: statusOrNil(status),
	})
}

// UncordonPatch (orchestrator's idempotent uncordon, never inside a
// transition patch).
func UncordonPatch(rv string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"resourceVersion": rv},
		"spec":     map[string]any{"unschedulable": false},
	}
}

// --- Conditional-transition patching (M1 §3.3.2) -----------------------------

// ErrAbort is returned when, on a fresh re-read, the transition's
// precondition no longer holds: nothing is written.
var ErrAbort = errors.New("nodestate: transition precondition no longer holds")

// BuildFunc builds a patch from a fresh node. It returns ok=false when the
// transition's precondition no longer holds against the fresh node
// (the caller must abort without writing).
type BuildFunc func(node *kube.Node) (map[string]any, bool)

// PatchTransition re-reads the node, evaluates build against it, and
// applies the returned merge-patch. On 409 it re-reads and re-evaluates
// build against the fresh node (immediately, within the caller's cycle)
// up to maxAttempts; when build reports the precondition no longer holds
// it aborts with ErrAbort without writing (M1 §3.3.2, failed-vs-failed and
// failed-vs-completed races).
func PatchTransition(ctx context.Context, c *kube.Client, nodeName string, maxAttempts int, build BuildFunc) error {
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		node, err := c.GetNode(ctx, nodeName)
		if err != nil {
			return err
		}
		patch, ok := build(node)
		if !ok {
			return ErrAbort
		}
		if err := c.PatchNode(ctx, nodeName, patch); err != nil {
			if kube.IsConflict(err) {
				continue // re-read and re-evaluate on the fresh node
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("nodestate: %s: %d attempts, still conflicting", nodeName, maxAttempts)
}

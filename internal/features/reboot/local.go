package reboot

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

// startCommand starts the reboot command without waiting for it (the
// host is about to go away). A non-nil error means the command failed
// to start (missing binary, permissions).
func startCommand(ctx context.Context, cmd []string) error {
	c := exec.CommandContext(context.WithoutCancel(ctx), cmd[0], cmd[1:]...)
	c.Stdout = nil
	c.Stderr = nil
	return c.Start()
}

// runLocal is the executor role: this pod manages the reboot of its own
// node only, and only while the node is rebooting (M1 §3.5 step 5).
// All writes are conditional and re-read the node first; otherwise
// nothing is written.
func (f *Feature) runLocal(ctx context.Context) {
	node, st, bootID, ok := f.localPreconditions(ctx)
	if !ok {
		return
	}
	now := f.cfg.Now()
	issueGrace := f.cfg.Features().RebootIssueGrace
	execInfo := st.Exec

	switch {
	case execInfo == nil || !execInfo.Present:
		f.localIssue(ctx, node, bootID, now, 1, func(freshSt *nodestate.NodeState) bool {
			return freshSt.Exec == nil || !freshSt.Exec.Present
		})

	case execInfo.ParseError != "":
		// Corrupt exec: the checks simply do not run until fixed (M1 §3.3.3).
		f.noteEvent("corrupt-exec:"+f.cfg.NodeName, f.cfg.NodeName, "CorruptRebootExec",
			"reboot-exec annotation is unparseable; issue/confirm checks are paused until it is repaired or the node is cleared with DELETE /reboots/"+f.cfg.NodeName, true, true)

	case execInfo.BootID == bootID:
		f.localBootUnchanged(ctx, node, execInfo, bootID, now, issueGrace)

	default:
		f.localConfirm(ctx, node, execInfo, now)
	}
}

// localPreconditions reads the node, requires the rebooting state, and
// reads the host boot ID; false means this cycle writes nothing.
func (f *Feature) localPreconditions(ctx context.Context) (*kube.Node, *nodestate.NodeState, string, bool) {
	node, err := f.kube.GetNode(ctx, f.cfg.NodeName)
	if err != nil {
		return nil, nil, "", false
	}
	st := nodestate.Parse(node.Metadata.Annotations)
	if st.State == nil || st.State.ParseError != "" || st.State.State != nodestate.Rebooting {
		return nil, nil, "", false
	}
	bootID, err := f.cfg.BootIDFunc()
	if err != nil {
		f.log.Warn("cannot read host boot ID; reboot checks skipped", "err", err)
		return nil, nil, "", false
	}
	return node, st, bootID, true
}

// localIssue writes the exec record (patch first) and then runs nsenter.
// The patch is conditional: on error or a lost guard nothing runs.
func (f *Feature) localIssue(ctx context.Context, node *kube.Node, bootID string, now time.Time, attempt int, guard func(fresh *nodestate.NodeState) bool) {
	e := nodestate.ExecInfo{
		IssuedAt:       now,
		BootID:         bootID,
		Attempt:        attempt,
		ExecutorPodUID: f.cfg.PodUID,
	}
	patched, err := f.guardedExecPatch(ctx, node.Metadata.ResourceVersion, guard, e)
	if err != nil || !patched {
		return
	}
	f.issueReboot()
}

// localBootUnchanged handles the unchanged boot ID: either a crash
// between patch and nsenter (re-issue once within the grace) or a
// no-effect reboot (fail past the grace, measured from the latest
// issuedAt).
func (f *Feature) localBootUnchanged(ctx context.Context, node *kube.Node, execInfo *nodestate.ExecInfo, bootID string, now time.Time, issueGrace time.Duration) {
	if execInfo.Attempt == 1 && !now.After(execInfo.IssuedAt.Add(issueGrace)) {
		f.localIssue(ctx, node, bootID, now, 2, func(freshSt *nodestate.NodeState) bool {
			return freshSt.Exec.Present && freshSt.Exec.ParseError == "" &&
				freshSt.Exec.Attempt == 1 &&
				freshSt.Exec.BootID == bootID &&
				!f.cfg.Now().After(freshSt.Exec.IssuedAt.Add(issueGrace))
		})
		return
	}
	if now.After(execInfo.IssuedAt.Add(issueGrace)) {
		f.localFailed(ctx, "reboot did not take effect: host boot ID unchanged "+issueGrace.String()+" after issuedAt")
	}
	// attempt==2 within grace: wait; no second re-issue.
}

// localConfirm records confirmedAt once after the boot ID changed.
func (f *Feature) localConfirm(ctx context.Context, node *kube.Node, execInfo *nodestate.ExecInfo, now time.Time) {
	if execInfo.ConfirmedAt != nil {
		return
	}
	confirmed := now
	_, err := f.guardedExecPatch(ctx, node.Metadata.ResourceVersion,
		func(freshSt *nodestate.NodeState) bool {
			return freshSt.Exec.Present && freshSt.Exec.ParseError == "" && freshSt.Exec.ConfirmedAt == nil
		},
		nodestate.ExecInfo{
			IssuedAt:       execInfo.IssuedAt,
			BootID:         execInfo.BootID,
			Attempt:        execInfo.Attempt,
			ExecutorPodUID: execInfo.ExecutorPodUID,
			ConfirmedAt:    &confirmed,
		})
	if err != nil {
		f.log.Warn("confirm patch failed", "err", err)
	}
}

// guardedExecPatch re-reads the node, checks the guard against the fresh
// state (and that the node is still rebooting), and patches reboot-exec
// in one conditional step. It reports whether the patch was applied.
func (f *Feature) guardedExecPatch(ctx context.Context, initialRV string, guard func(fresh *nodestate.NodeState) bool, e nodestate.ExecInfo) (bool, error) {
	var applied bool
	err := nodestate.PatchTransition(ctx, f.kube, f.cfg.NodeName, 3, func(fresh *kube.Node) (map[string]any, bool) {
		st := nodestate.Parse(fresh.Metadata.Annotations)
		if st.State == nil || st.State.ParseError != "" || st.State.State != nodestate.Rebooting {
			return nil, false
		}
		if !guard(st) {
			return nil, false
		}
		applied = true
		return nodestate.IssuedExecPatch(fresh.Metadata.ResourceVersion, e), true
	})
	if err == nodestate.ErrAbort {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return applied, nil
}

// issueReboot runs the reboot command; a start failure marks the node
// failed (state + error in one conditional patch).
func (f *Feature) issueReboot() {
	err := f.cfg.StartReboot(context.Background())
	if err == nil {
		f.event(f.cfg.NodeName, "RebootCommandIssued", "reboot command issued into the host PID namespace", false)
		return
	}
	f.log.Error("reboot command failed to start", "err", err)
	f.localFailed(context.Background(), fmt.Sprintf("reboot command failed to start: %v", err))
}

// localFailed marks the node failed (local pod's two failed paths).
// Conditional: only while the node is still rebooting; the loser of a
// race writes nothing (M1 §3.3.2).
func (f *Feature) localFailed(ctx context.Context, errMsg string) {
	now := f.cfg.Now()
	err := nodestate.PatchTransition(ctx, f.kube, f.cfg.NodeName, 3, func(fresh *kube.Node) (map[string]any, bool) {
		st := nodestate.Parse(fresh.Metadata.Annotations)
		if st.State == nil || st.State.ParseError != "" || st.State.State != nodestate.Rebooting {
			return nil, false
		}
		statusRaw, _ := fresh.Metadata.Annotations[nodestate.AnnStatus]
		return nodestate.ToFailedPatch(fresh.Metadata.ResourceVersion, now, statusRaw, errMsg), true
	})
	if err == nil {
		f.event(f.cfg.NodeName, "RebootFailed", errMsg, true)
	} else if err != nodestate.ErrAbort {
		f.log.Warn("local failed patch failed", "err", err)
	}
}

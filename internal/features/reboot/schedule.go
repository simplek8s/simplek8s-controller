package reboot

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/simplek8s/simplek8s-controller/internal/admission"
	"github.com/simplek8s/simplek8s-controller/internal/kube"
	"github.com/simplek8s/simplek8s-controller/internal/nodestate"
)

type scheduledReboot struct {
	ann   string
	raw   string
	force bool
}

type scheduleEventKey struct {
	node string
	ann  string
}

// processScheduledReboots consumes due simplek8s.org/reboot-at and
// simplek8s.org/reboot-at-force annotations. Admission is the same shared
// check as POST /api/v1/reboots; the force annotation takes the forced path
// (skips reboots.windows and PDB). Whichever annotation is admitted first
// writes the reboot lifecycle state and removes both annotations in the
// same conditional patch. Not-yet-admittable schedules stay in place and
// emit a rate-limited Event explaining why.
func (f *Feature) processScheduledReboots(ctx context.Context, nodes []kube.Node, now time.Time) {
	present := make(map[string]bool, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		name := n.Metadata.Name
		present[name] = true
		anns := n.Metadata.Annotations

		// Parse both annotations independently so an invalid one emits its
		// own warning and never blocks the other schedule.
		var due []scheduledReboot
		for _, spec := range []struct {
			ann   string
			force bool
		}{
			{nodestate.AnnScheduleForce, true},
			{nodestate.AnnSchedule, false},
		} {
			raw, ok := anns[spec.ann]
			if !ok {
				f.forgetScheduleEvent(name, spec.ann)
				continue
			}
			sched, err := nodestate.ParseSchedule(raw)
			if err != nil {
				f.noteScheduleEvent(name, spec.ann, "invalid|"+raw, "RebootAtInvalid",
					fmt.Sprintf("invalid %s value %q: %v; the annotation is kept until fixed or removed",
						spec.ann, raw, err), true)
				continue
			}
			if !sched.Due(now) {
				f.forgetScheduleEvent(name, spec.ann)
				continue
			}
			due = append(due, scheduledReboot{ann: spec.ann, raw: raw, force: spec.force})
		}
		if len(due) == 0 {
			continue
		}
		// Force is first in the due slice: if both are due in the same cycle
		// force wins. A future force schedule never blocks an earlier due
		// reboot-at because it is not in the due list.
		c := due[0]
		by := "reboot-at"
		if c.force {
			by = "reboot-at-force"
		}
		code, reason := f.admitter.Admit(ctx, name, admission.Options{
			Force: c.force,
			By:    by,
			Now:   now,
			Prepare: func(fresh *kube.Node) (map[string]any, bool) {
				freshRaw, ok := fresh.Metadata.Annotations[c.ann]
				if !ok || freshRaw != c.raw {
					return nil, false
				}
				freshSched, err := nodestate.ParseSchedule(freshRaw)
				if err != nil || !freshSched.Due(now) {
					return nil, false
				}
				return map[string]any{
					nodestate.AnnSchedule:      nil,
					nodestate.AnnScheduleForce: nil,
				}, true
			},
		})
		if code != 0 {
			if code == http.StatusNotFound {
				f.forgetScheduleEvents(name) // node vanished after the list
				continue
			}
			f.noteScheduleEvent(name, c.ann, fmt.Sprintf("held|%s|%d|%s", c.raw, code, reason), "RebootAtHeld",
				fmt.Sprintf("scheduled reboot held: %s; %s kept and retried", reason, c.ann), false)
			continue
		}
		f.forgetScheduleEvents(name)
		f.log.Info("scheduled reboot admitted", "node", name, "at", c.raw, "by", by, "force", c.force)
	}
	f.forgetScheduleEventsNotIn(present)
}

// noteScheduleEvent emits one Event and one log line per node+annotation per
// distinct invalid/held signature; a changed condition emits again and a
// resolved one re-arms through forgetScheduleEvent.
func (f *Feature) noteScheduleEvent(nodeName, ann, sig, reason, message string, warning bool) {
	key := scheduleEventKey{node: nodeName, ann: ann}
	f.mu.Lock()
	if f.scheduleEvent[key] == sig {
		f.mu.Unlock()
		return
	}
	f.scheduleEvent[key] = sig
	f.mu.Unlock()
	if warning {
		f.log.Warn("scheduled reboot invalid", "node", nodeName, "annotation", ann, "detail", message)
	} else {
		f.log.Info("scheduled reboot held", "node", nodeName, "annotation", ann, "detail", message)
	}
	f.event(nodeName, reason, message, warning)
}

func (f *Feature) forgetScheduleEvent(nodeName, ann string) {
	f.mu.Lock()
	delete(f.scheduleEvent, scheduleEventKey{node: nodeName, ann: ann})
	f.mu.Unlock()
}

func (f *Feature) forgetScheduleEvents(nodeName string) {
	f.mu.Lock()
	for k := range f.scheduleEvent {
		if k.node == nodeName {
			delete(f.scheduleEvent, k)
		}
	}
	f.mu.Unlock()
}

func (f *Feature) forgetScheduleEventsNotIn(present map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.scheduleEvent {
		if !present[k.node] {
			delete(f.scheduleEvent, k)
		}
	}
}

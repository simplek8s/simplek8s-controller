package nodestate

import (
	"fmt"
	"time"
)

// AnnSchedule is the one-shot per-node reboot schedule annotation. Its
// value is either the literal "now" or an RFC3339 timestamp with a zero
// UTC offset. AnnScheduleForce shares the same grammar but is admitted
// with force semantics (skips reboots.windows and PDB). Both are kept
// separate from the four lifecycle annotations.
const (
	AnnSchedule      = "simplek8s.org/reboot-at"
	AnnScheduleForce = "simplek8s.org/reboot-at-force"
)

// Schedule is a parsed reboot schedule value (either annotation).
type Schedule struct {
	Raw string
	At  time.Time // zero when Now is true
	Now bool
}

// ParseSchedule parses a reboot-at annotation value: literal "now" or an
// RFC3339 timestamp in UTC.
func ParseSchedule(raw string) (Schedule, error) {
	if raw == "now" {
		return Schedule{Raw: raw, Now: true}, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return Schedule{}, fmt.Errorf("want RFC3339 UTC timestamp or \"now\"")
	}
	if _, off := t.Zone(); off != 0 {
		return Schedule{}, fmt.Errorf("timestamp must be UTC")
	}
	return Schedule{Raw: raw, At: t.UTC()}, nil
}

// Due reports whether the schedule is due at now. A past timestamp is
// due, and "now" is always due.
func (s Schedule) Due(now time.Time) bool {
	if s.Now {
		return true
	}
	return !now.Before(s.At)
}

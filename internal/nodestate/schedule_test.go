package nodestate

import (
	"testing"
	"time"
)

func TestParseSchedule(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	s, err := ParseSchedule("now")
	if err != nil || !s.Now || !s.Due(now) {
		t.Fatalf("ParseSchedule(now) = %+v, %v; want Now and due", s, err)
	}

	cases := []struct {
		raw  string
		want time.Time
		due  bool
		bad  bool
	}{
		{"2026-12-26T11:59:59Z", time.Date(2026, 12, 26, 11, 59, 59, 0, time.UTC), true, false},
		{"2026-12-26T12:00:00Z", time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), true, false},
		{"2026-12-26T12:00:01Z", time.Date(2026, 12, 26, 12, 0, 1, 0, time.UTC), false, false},
		{"2026-12-26T14:00:00+02:00", time.Time{}, false, true},
		{"2026-12-26T12:00:00", time.Time{}, false, true},
		{"tomorrow", time.Time{}, false, true},
		{"", time.Time{}, false, true},
	}
	for _, tc := range cases {
		got, err := ParseSchedule(tc.raw)
		if tc.bad {
			if err == nil {
				t.Errorf("ParseSchedule(%q) succeeded, want error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSchedule(%q) error: %v", tc.raw, err)
			continue
		}
		if got.Now || !got.At.Equal(tc.want) {
			t.Errorf("ParseSchedule(%q) = %+v, want at %v", tc.raw, got, tc.want)
		}
		if got.Due(now) != tc.due {
			t.Errorf("Schedule(%q).Due(%v) = %v, want %v", tc.raw, now, got.Due(now), tc.due)
		}
	}
}

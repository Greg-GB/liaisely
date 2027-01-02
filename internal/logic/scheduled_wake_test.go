// SPDX-License-Identifier: AGPL-3.0-only

// scheduled_wake_test.go — the scheduled-wake laws (LIA-1467), pure
// (no store, no clock): the write-time law's named refusals and the
// wall-clock timing law — the one-shot fire-once law, the daily count
// and until bounds, and the DST-correctness property (a daily firing
// tracks the wall-clock instead of drifting an hour at a transition
// the way an arm-anchored 24h period would). The sweep, fire path,
// guard, and missed-fire mark are tested with the fire-path increment.
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestValidateScheduledWake(t *testing.T) {
	agents := []string{"pi"}
	cases := []struct {
		name    string
		wake    *model.ScheduledWake
		wantErr string // "" = valid
	}{
		{name: "nil declaration is a no-op", wake: nil, wantErr: ""},
		{
			name: "valid daily_at with count",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00", Tz: "America/New_York"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    7,
			},
			wantErr: "",
		},
		{
			name: "valid daily_at with until",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "05:45"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Until:    "2027-02-01T00:00:00Z",
			},
			wantErr: "",
		},
		{
			name: "valid one-shot at with no bound",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{At: "2027-01-08T05:50:00-05:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents, OnRow: "LIA-1467"},
			},
			wantErr: "",
		},
		{
			name: "valid one-shot at with count 1",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{At: "2027-01-08T05:50:00Z"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "",
		},
		{
			name: "neither daily_at nor at is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "exactly one of schedule.daily_at or schedule.at",
		},
		{
			name: "both daily_at and at is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00", At: "2027-01-08T05:50:00Z"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "both is refused",
		},
		{
			name: "daily_at without a bound is refused (unbounded)",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
			},
			wantErr: "unbounded recurrence is refused",
		},
		{
			name: "daily_at with both until and count is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Until:    "2027-02-01T00:00:00Z",
				Count:    7,
			},
			wantErr: "both is refused",
		},
		{
			name: "malformed daily_at is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "25:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "hour must be 00-23",
		},
		{
			name: "daily_at missing zero-padding is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "0:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "zero-padded",
		},
		{
			name: "unloadable tz is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00", Tz: "Mars/Olympus_Mons"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    1,
			},
			wantErr: "loadable IANA location",
		},
		{
			name: "one-shot with count greater than 1 is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{At: "2027-01-08T05:50:00Z"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Count:    2,
			},
			wantErr: "fires once",
		},
		{
			name: "one-shot with until is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{At: "2027-01-08T05:50:00Z"},
				Wake:     model.ScheduledWakeWake{Agents: agents},
				Until:    "2027-02-01T00:00:00Z",
			},
			wantErr: "inherently bounded",
		},
		{
			name: "no wake agents is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00"},
				Wake:     model.ScheduledWakeWake{Agents: nil},
				Count:    1,
			},
			wantErr: "at least one agent",
		},
		{
			name: "empty agent name is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00"},
				Wake:     model.ScheduledWakeWake{Agents: []string{"pi", "  "}},
				Count:    1,
			},
			wantErr: "empty name",
		},
		{
			name: "malformed on_row is refused",
			wake: &model.ScheduledWake{
				Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00"},
				Wake:     model.ScheduledWakeWake{Agents: agents, OnRow: "not a key"},
				Count:    1,
			},
			wantErr: "wake.on_row",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateScheduledWake(tc.wake)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestScheduledWakeNextDue_OneShotFiresOnce(t *testing.T) {
	w := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{At: "2027-01-08T05:50:00-05:00"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
	}
	arm := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	next, spent := ScheduledWakeNextDue(w, arm, 0)
	if spent || next == nil {
		t.Fatalf("fire 1: expected the at instant, got spent")
	}
	want, _ := time.Parse(time.RFC3339, "2027-01-08T05:50:00-05:00")
	if !next.Equal(want) {
		t.Errorf("fire 1: got %s, want %s", next, want)
	}
	if _, spent := ScheduledWakeNextDue(w, arm, 1); !spent {
		t.Errorf("fire 2: expected spent (one-shot), got a due instant")
	}
}

func TestScheduledWakeNextDue_DailyCountLaw(t *testing.T) {
	w := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00", Tz: "UTC"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
		Count:    3,
	}
	arm := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	// fire 1 = the first 00:00 UTC strictly after arm = 2027-01-02T00:00Z.
	want := []string{"2027-01-02T00:00:00Z", "2027-01-03T00:00:00Z", "2027-01-04T00:00:00Z"}
	for runs := 0; runs < 3; runs++ {
		next, spent := ScheduledWakeNextDue(w, arm, runs)
		if spent || next == nil {
			t.Fatalf("fire %d: expected a due instant, got spent", runs+1)
		}
		if next.UTC().Format(time.RFC3339) != want[runs] {
			t.Errorf("fire %d: got %s, want %s", runs+1, next.UTC().Format(time.RFC3339), want[runs])
		}
	}
	if _, spent := ScheduledWakeNextDue(w, arm, 3); !spent {
		t.Errorf("fire 4: expected spent (count=3), got a due instant")
	}
}

func TestScheduledWakeNextDue_DailyUntilLaw(t *testing.T) {
	w := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{DailyAt: "00:00", Tz: "UTC"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
		Until:    "2027-01-04T00:00:00Z",
	}
	arm := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	// fire 1 (2027-01-02) and fire 2 (2027-01-03) are before until;
	// fire 3 would be 2027-01-04, which is not before until -> spent.
	if _, spent := ScheduledWakeNextDue(w, arm, 0); spent {
		t.Errorf("fire 1: expected due, got spent")
	}
	if _, spent := ScheduledWakeNextDue(w, arm, 1); spent {
		t.Errorf("fire 2: expected due, got spent")
	}
	if _, spent := ScheduledWakeNextDue(w, arm, 2); !spent {
		t.Errorf("fire 3: expected spent (next >= until), got a due instant")
	}
}

// TestScheduledWakeNextDue_WallClockPreservedAcrossDST is the
// DST-correctness property: a daily_at firing tracks the wall-clock
// (09:00 local every day) instead of drifting an hour at a transition
// the way an arm-anchored 24h period would. The window spans the US
// spring-forward (second Sunday of March 2027), so a consecutive pair
// of fireings is 23h apart in absolute time while both still read
// 09:00 local — the drift a fixed period cannot avoid.
func TestScheduledWakeNextDue_WallClockPreservedAcrossDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz data unavailable: %v", err)
	}
	w := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{DailyAt: "09:00", Tz: "America/New_York"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
		Count:    5,
	}
	// Arm on the Friday before the spring-forward Sunday, so the window
	// crosses the transition.
	arm := time.Date(2027, 3, 12, 12, 0, 0, 0, loc)
	prev := time.Time{}
	crossedDST := false
	for runs := 0; runs < 5; runs++ {
		next, spent := ScheduledWakeNextDue(w, arm, runs)
		if spent || next == nil {
			t.Fatalf("fire %d: expected a due instant, got spent", runs+1)
		}
		local := next.In(loc)
		if local.Hour() != 9 || local.Minute() != 0 || local.Second() != 0 {
			t.Errorf("fire %d: wall-clock drifted: got %s, want 09:00 local", runs+1, local.Format(time.RFC3339))
		}
		if !prev.IsZero() {
			delta := next.Sub(prev)
			switch h := delta.Hours(); {
			case h == 23:
				crossedDST = true // spring-forward: a 23h absolute gap, still 09:00 local
			case h == 24, h == 25:
				// an ordinary day, or a fall-back day
			default:
				t.Errorf("fire %d: consecutive fireings %v apart (want 23/24/25h)", runs+1, delta)
			}
		}
		prev = *next
	}
	if !crossedDST {
		t.Errorf("the test window did not cross a DST transition — the arm date no longer spans one; move it before the next transition")
	}
}

func TestScheduledWakeNextDue_InvalidReadsSpent(t *testing.T) {
	arm := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	// A malformed daily_at reads as spent (defensive — the write-time
	// validation is the invariant).
	bad := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{DailyAt: "nope"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
		Count:    1,
	}
	if _, spent := ScheduledWakeNextDue(bad, arm, 0); !spent {
		t.Errorf("malformed daily_at: expected spent, got a due instant")
	}
	// A nil declaration reads as spent.
	if _, spent := ScheduledWakeNextDue(nil, arm, 0); !spent {
		t.Errorf("nil declaration: expected spent, got a due instant")
	}
}

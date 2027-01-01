// SPDX-License-Identifier: AGPL-3.0-only

// scheduled_wake.go — the scheduled-wake laws: the
// write-time law (ValidateScheduledWake) and the wall-clock timing
// law (ScheduledWakeNextDue), pure given (declaration, arm instant,
// runs fired). The serve-tick sweep and fire path build on these; see
// recurrence.go for the sibling pattern this mirrors (one declaration,
// one driver, one event kind).
package logic

import (
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// ValidateScheduledWake is the write-time law (the declaration):
//
//   - exactly one of Schedule.DailyAt or Schedule.At (neither and both
//     are a named refusal — an empty schedule wakes nothing);
//   - DailyAt is "HH:MM" (24-hour, zero-padded) and Tz, when set, is a
//     loadable IANA location (the default is UTC);
//   - At is an RFC3339 instant;
//   - Wake names at least one agent (a wake that wakes nobody is a
//     foot-gun, refused) and OnRow, when set, is "self" or a task key;
//   - a recurring (DailyAt) schedule is bounded: EXACTLY ONE of Until
//     or Count (the recurrence bounded law — neither and both are
//     named refusals). A one-shot (At) is inherently bounded and takes
//     neither; if it carries Count it must be 1.
func ValidateScheduledWake(w *model.ScheduledWake) error {
	if w == nil {
		return nil
	}
	hasDaily := w.Schedule.DailyAt != ""
	hasAt := w.Schedule.At != ""
	if !hasDaily && !hasAt {
		return model.BadRequest("scheduled_wake: exactly one of schedule.daily_at or schedule.at is required")
	}
	if hasDaily && hasAt {
		return model.BadRequest("scheduled_wake: exactly one of schedule.daily_at or schedule.at (both is refused)")
	}
	if hasDaily {
		if _, _, err := parseHHMM(w.Schedule.DailyAt); err != nil {
			return err
		}
		tz := w.Schedule.Tz
		if tz == "" {
			tz = "UTC"
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return model.BadRequest("scheduled_wake: schedule.tz must be a loadable IANA location (e.g. America/New_York)")
		}
		// The bounded law: a recurring schedule needs exactly one of until/count.
		hasUntil := w.Until != ""
		hasCount := w.Count > 0
		if !hasUntil && !hasCount {
			return model.BadRequest("scheduled_wake: a daily_at schedule requires exactly one of until or count (an unbounded recurrence is refused)")
		}
		if hasUntil && hasCount {
			return model.BadRequest("scheduled_wake: exactly one of until or count (both is refused)")
		}
		if hasUntil {
			if _, err := time.Parse(time.RFC3339, w.Until); err != nil {
				return model.BadRequest("scheduled_wake: until must be an RFC3339 instant")
			}
		}
	} else { // hasAt — the one-shot
		if _, err := time.Parse(time.RFC3339, w.Schedule.At); err != nil {
			return model.BadRequest("scheduled_wake: schedule.at must be an RFC3339 instant")
		}
		// A one-shot is inherently bounded; Count, if set, must be 1, and
		// Until is not used (the single fire is the whole schedule).
		if w.Count > 1 {
			return model.BadRequest("scheduled_wake: a one-shot at schedule fires once (count must be 1 or unset)")
		}
		if w.Until != "" {
			return model.BadRequest("scheduled_wake: a one-shot at schedule is inherently bounded (until is not used)")
		}
	}
	if len(w.Wake.Agents) == 0 {
		return model.BadRequest("scheduled_wake: wake.agents must name at least one agent")
	}
	for _, a := range w.Wake.Agents {
		if strings.TrimSpace(a) == "" {
			return model.BadRequest("scheduled_wake: wake.agents must not contain an empty name")
		}
	}
	switch w.Wake.OnRow {
	case "", "self":
		// ok — the default references the declaring row itself
	default:
		// "LIA-<key>" — a task key: non-empty, no whitespace.
		if strings.TrimSpace(w.Wake.OnRow) == "" || strings.ContainsAny(w.Wake.OnRow, " \t\n\r") {
			return model.BadRequest(`scheduled_wake: wake.on_row must be "self" or a task key`)
		}
	}
	return nil
}

// parseHHMM parses a 24-hour zero-padded "HH:MM" wall-clock into
// (hour, minute), or a named refusal. A 12-hour clock, seconds, and
// out-of-range fields are all refused.
func parseHHMM(s string) (int, int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, model.BadRequest(`scheduled_wake: schedule.daily_at must be "HH:MM" (24-hour, zero-padded, e.g. 00:00)`)
	}
	hh, err1 := strconv.Atoi(parts[0])
	mm, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, model.BadRequest(`scheduled_wake: schedule.daily_at must be "HH:MM" (24-hour, zero-padded, e.g. 00:00)`)
	}
	if hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, model.BadRequest("scheduled_wake: schedule.daily_at hour must be 00-23 and minute 00-59")
	}
	return hh, mm, nil
}

// ScheduledWakeNextDue is the timing law, pure given (declaration, arm
// instant, runs fired): the instant of fire runs+1 (1-indexed), or
// spent (nil, true) when the bounded law ends the schedule. A one-shot
// `at` fires once (fire 1 = At; fire 2+ is spent). A daily_at schedule
// fires at the runs+1-th daily HH:MM occurrence in its tz strictly
// after the arm instant — wall-clock, so each firing tracks the
// calendar day and DST transitions instead of drifting an hour the way
// an arm-anchored 24h period would. An invalid declaration reads as
// spent (the write-time validation is the invariant; the engine is
// defensive, not trusting).
func ScheduledWakeNextDue(w *model.ScheduledWake, arm time.Time, runs int) (*time.Time, bool) {
	if w == nil {
		return nil, true
	}
	// The one-shot `at`: fire 1 = At, fire 2+ spent.
	if w.Schedule.At != "" {
		at, err := time.Parse(time.RFC3339, w.Schedule.At)
		if err != nil {
			return nil, true
		}
		if runs >= 1 {
			return nil, true
		}
		next := at
		return &next, false
	}
	// The recurring daily_at.
	hh, mm, err := parseHHMM(w.Schedule.DailyAt)
	if err != nil {
		return nil, true
	}
	tz := w.Schedule.Tz
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, true
	}
	// The bounded law: Count caps the fire number, Until caps the instant.
	nextRun := runs + 1
	if w.Count > 0 && nextRun > w.Count {
		return nil, true
	}
	cand, err := nthDailyOccurrence(hh, mm, loc, arm, nextRun)
	if err != nil {
		return nil, true
	}
	if w.Until != "" {
		until, err := time.Parse(time.RFC3339, w.Until)
		if err != nil {
			return nil, true
		}
		if !cand.Before(until) {
			return nil, true
		}
	}
	return &cand, false
}

// nthDailyOccurrence returns the kth (1-indexed) daily HH:MM occurrence
// in loc strictly after arm: the first HH:MM in loc after arm is fire
// 1, then one calendar day at a time. AddDate preserves the wall-clock
// across DST transitions (normalizing a gap or ambiguous wall-clock the
// way Go's time.Date does), so a daily firing never drifts the way an
// arm-anchored fixed period would. k must be >= 1.
func nthDailyOccurrence(hh, mm int, loc *time.Location, arm time.Time, k int) (time.Time, error) {
	if k < 1 {
		return time.Time{}, model.BadRequest("scheduled_wake: fire number must be >= 1")
	}
	a := arm.In(loc)
	first := time.Date(a.Year(), a.Month(), a.Day(), hh, mm, 0, 0, loc)
	if !first.After(arm) {
		first = first.AddDate(0, 0, 1)
	}
	return first.AddDate(0, 0, k-1), nil
}

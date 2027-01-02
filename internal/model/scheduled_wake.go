// SPDX-License-Identifier: AGPL-3.0-only

// scheduled_wake.go — the engine-native scheduled-wake declaration
// (the Acta nightly migration). A row schedules an agent
// wake with a prompt: a wall-clock schedule (daily at HH:MM in a tz,
// or a one-shot RFC3339 instant) plus the wake it fans out (the
// agents to mention), guarded by an optional skip-while-open-child
// law and bounded by the recurrence bounded law (a recurring schedule
// takes EXACTLY ONE of until or count; a one-shot is inherently
// bounded). The declaration rides the task row (creation-time only,
// the same law as recurrence/ordered); the driver is the serve-tick
// sweep (the recurrence spawner's sibling); every fire is the named
// reflex event scheduled-wake-fired. This file is the declaration;
// the write-time and timing laws live in internal/logic.
package model

// ScheduledWake is the engine-native scheduled-wake declaration
// Exactly one of Schedule.DailyAt (a recurring daily
// wall-clock) or Schedule.At (a one-shot instant); Wake names the
// agents mentioned on fire; the guard skips a fire while the previous
// run's row is still open. See ValidateScheduledWake (the write-time
// law) and ScheduledWakeNextDue (the timing law) in internal/logic.
type ScheduledWake struct {
	Schedule ScheduledWakeSchedule `json:"schedule"`
	Wake     ScheduledWakeWake     `json:"wake"`
	// SkipIfOpenChild — the guard (the design's guard_skip_if_open_child):
	// skip the fire, and record the skip rather than doing it silently,
	// while the previous run's child row is non-terminal.
	SkipIfOpenChild bool `json:"skip_if_open_child,omitempty"`
	// Until and Count are the recurrence bounded law. A recurring
	// (daily_at) schedule takes EXACTLY ONE of them (an unbounded
	// recurrence is a foot-gun, not a feature). A one-shot (at) is
	// inherently bounded and takes neither; if it carries Count it
	// must be 1.
	Until string `json:"until,omitempty"` // an RFC3339 instant
	Count int    `json:"count,omitempty"` // a positive fire count
}

// ScheduledWakeSchedule is the wall-clock schedule: exactly one of
// DailyAt (recurring) or At (one-shot). DailyAt is "HH:MM" in Tz; the
// schedule is wall-clock, not a fixed period, so a daily firing tracks
// the calendar day and DST transitions instead of drifting an hour at
// each transition the way an arm-anchored 24h period would.
type ScheduledWakeSchedule struct {
	DailyAt string `json:"daily_at,omitempty"` // "HH:MM" — recurring daily at this wall-clock
	At      string `json:"at,omitempty"`       // an RFC3339 one-shot instant
	Tz      string `json:"tz,omitempty"`       // IANA tz for DailyAt (default "UTC")
}

// ScheduledWakeWake is the wake a fire fans out: the agents mentioned
// (delivered through the existing mention/wake law — no new delivery
// path) and the row the wake references.
type ScheduledWakeWake struct {
	Agents []string `json:"agents"`           // agents mentioned on fire (at least one)
	OnRow  string   `json:"on_row,omitempty"` // "self" | a task key (default "self")
}

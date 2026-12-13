// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// notify.go — two-layer delivery (plan M6 §2.5): layer 1 posts the durable
// mention comment (the board log is the source of truth; an agent that
// misses the wake still finds the mention on its next pull), then layer 2
// asks the agent's channel adapter for a wake (best effort: a channel
// failure is logged, never fatal, never retried here — the next eligible
// rule fire or the agent's own poller covers it).
//
// notify() is called under the dispatcher lock and records one delivery
// row per layer decision, suppressed decisions included.
package dispatcher

import (
	"context"
	"fmt"
	"time"

	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

// notify delivers one notification to one agent and returns the layer-1
// comment when it was posted (nil when the push was suppressed or the
// board refused it). The caller owns R5 bookkeeping: a posted mention
// enters the pending table (first mention: attempts 0; R5 re-ping:
// attempts+1) — done by the caller so the re-ping's counter is not
// clobbered by a default.
// extra is appended to the layer-1 delivery detail (the R4 route policy,
// the R6 claim marker; empty for every other rule).
// wakeBody, when non-empty, is the layer-2 wake body (the E1 briefing);
// layer 1 always carries body, so the durable mention keeps the
// bodyFor template in every rule.
func (d *Dispatcher) notify(ctx context.Context, rule, board, task, agent, body, wakeBody, extra string) (*model.Comment, error) {
	sctx := stateCtx(ctx)
	now := d.now()

	// Rate caps (anti-storm, plan M6 §4.1): the push unit is the
	// comment layer — one delivered comment = one push. Declined and
	// failed pushes do not count (see State.CountDeliveredSince).
	perAgent, err := d.st.CountDeliveredSince(sctx, agent, now.Add(-d.cfg.AgentCapWindow))
	if err != nil {
		return nil, err
	}
	if perAgent >= d.cfg.AgentCap {
		d.suppress(ctx, rule, board, task, agent, reasonRateCapPA)
		return nil, nil
	}
	total, err := d.st.CountDeliveredSince(sctx, "", now.Add(-d.cfg.GlobalCapWindow))
	if err != nil {
		return nil, err
	}
	if total >= d.cfg.GlobalCap {
		d.suppress(ctx, rule, board, task, agent, reasonRateCapGL)
		return nil, nil
	}

	// Layer 1: the durable mention comment (identity: the dispatcher).
	comment, err := d.b.AddComment(ctx, board, task, body, agent, Identity)
	if err != nil {
		d.logf("layer1: comment refused", "rule", rule, "board", board, "task", task, "agent", agent, "err", err)
		if _, e := d.st.RecordDelivery(sctx, Delivery{
			Ts: now, Rule: rule, Board: board, Task: task, Agent: agent,
			Layer: LayerComment, Status: Failed, Detail: err.Error(),
		}); e != nil {
			d.logErr(e)
		}
		return nil, err
	}
	commentDetail := fmt.Sprintf("comment %d", comment.ID)
	if extra != "" {
		commentDetail += " · " + extra
	}
	if _, e := d.st.RecordDelivery(sctx, Delivery{
		Ts: now, Rule: rule, Board: board, Task: task, Agent: agent,
		Layer: LayerComment, Status: Delivered,
		Detail: commentDetail,
	}); e != nil {
		d.logErr(e)
	}

	// Layer 2: the channel wake (best effort by design).
	ch := d.cfg.Channels[agent]
	if ch == nil {
		if _, e := d.st.RecordDelivery(sctx, Delivery{
			Ts: now, Rule: rule, Board: board, Task: task, Agent: agent,
			Layer: LayerWake, Status: Suppressed, Detail: reasonNoChannel,
		}); e != nil {
			d.logErr(e)
		}
		return comment, nil
	}
	wake := body
	if wakeBody != "" {
		wake = wakeBody
	}
	res, derr := ch.Deliver(ctx, agent, channels.Notification{
		Rule: rule, Board: board, Task: task, Agent: agent, Body: wake,
	})
	status := string(res.Status)
	detail := res.Detail
	if derr != nil {
		status, detail = ChannelDown, derr.Error()
		d.logf("layer2: channel down", "rule", rule, "agent", agent, "channel", ch.Name(), "err", derr)
	}
	if _, e := d.st.RecordDelivery(sctx, Delivery{
		Ts: now, Rule: rule, Board: board, Task: task, Agent: agent,
		Layer: LayerWake, Channel: ch.Name(), Status: status, Detail: detail,
	}); e != nil {
		d.logErr(e)
	}
	return comment, nil
}

// suppress records a declined push (and logs it). A suppressed row is a
// first-class audit entry: the reason lives in Detail.
func (d *Dispatcher) suppress(ctx context.Context, rule, board, task, agent, reason string) {
	sctx := stateCtx(ctx)
	d.logf("suppressed", "rule", rule, "board", board, "task", task, "agent", agent, "reason", reason)
	if _, err := d.st.RecordDelivery(sctx, Delivery{
		Ts: d.now(), Rule: rule, Board: board, Task: task, Agent: agent,
		Layer: LayerComment, Status: Suppressed, Detail: reason,
	}); err != nil {
		d.logErr(err)
	}
}

// inCooldown reports whether (rule, board, task, agent) had an effective
// push within cd. Effective = reached the agent's attention (see
// State.LastEffectiveDelivery): a suppressed or failed push does not
// extend the cooldown.
func (d *Dispatcher) inCooldown(ctx context.Context, rule, board, task, agent string, cd time.Duration) (bool, error) {
	sctx := stateCtx(ctx)
	last, ok, err := d.st.LastEffectiveDelivery(sctx, rule, board, task, agent)
	if err != nil {
		return false, err
	}
	return ok && d.now().Sub(last.Ts) < cd, nil
}

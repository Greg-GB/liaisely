// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// dispatch.go — the `liaisely dispatch` command (plan M6 §4.1): runs the
// dispatcher:
//
//	liaisely dispatch --url <server> --token <t> --board <key|*> \
//	    [--state PATH] [--tick 30s] [--review-stale 10m] [--mention-stale 15m] \
//	    [--pre-expiry on|off] [--pre-expiry-window 5m] \
//	    [--opencode URL ...] [--hermes URL ...]
//	liaisely dispatch status [--state PATH] [--limit N]
//
// Remote-only by design: the dispatcher is a consumer of the REST face,
// never of a local engine (it must run wherever the agents run, against
// the one shared board). State lives in its own SQLite file, never in the
// board DB. Push is optional for correctness (plan M6 §7.2): if this
// process dies, the board degrades to pure-pull MVP behavior.
//
// Wake channels (plan M6 §4.2) are configured per agent: --opencode and
// --hermes each bind a channel to the agent name it serves (default
// "opencode" / "hermes"). An agent with no channel gets layer 1 only
// (recorded: suppressed/no_channel).
package cli

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

// dispatchFlags is the dispatch flag set's values (addDispatchFlags).
type dispatchFlags struct {
	url             *string
	token           *string
	board           *string
	state           *string
	tick            *time.Duration
	reviewStale     *time.Duration
	mentionStale    *time.Duration
	routing         *string
	triage          *string
	preExpiry       *string
	preExpiryWindow *time.Duration
	logLevel        *string
}

// addDispatchFlags registers the dispatcher's core flag set on fs (the wake
// channel flags come from addChannelFlags). The registration is the single
// source of truth for the dispatch deployment surface: the drift guard
// (configdoc_test.go) walks it, so a flag added here must land in
// docs/configuration.md in the same change.
func addDispatchFlags(fs *flag.FlagSet) *dispatchFlags {
	d := &dispatchFlags{}
	d.url = fs.String("url", "", "board server URL (default $LIAISELY_URL; required — the dispatcher is remote-only)")
	d.token = fs.String("token", "", "bearer token (default $LIAISELY_TOKEN)")
	d.board = fs.String("board", "", "board key to watch, or * for every board (required)")
	d.state = fs.String("state", "liaisely.dispatch.db", "dispatcher state file (own SQLite; never the board DB)")
	d.tick = fs.Duration("tick", 0, "aging tick period (default 30s)")
	d.reviewStale = fs.Duration("review-stale", 0, "R2/R3: review age before pinging (default 10m)")
	d.mentionStale = fs.Duration("mention-stale", 0, "R5: mention age before re-pinging (default 15m)")
	d.routing = fs.String("routing", dispatcher.RouteCapability, "R4 routing policy: capability (wake the agent whose capabilities intersect the task labels) or rr (plain round-robin, M6)")
	d.triage = fs.String("triage", dispatcher.TriageOn, "T1 triage policy: on (advisory assignee comment on create/relabel, default) | off")
	d.preExpiry = fs.String("pre-expiry", dispatcher.PreExpiryOff, "R6 pre-expiry claim warning: on (one attention ping per claim inside the window) | off (default)")
	d.preExpiryWindow = fs.Duration("pre-expiry-window", 0, "R6: claim expiry before which to warn (default 5m)")
	d.logLevel = fs.String("log-level", "info", "log level: debug, info, warn or error")
	return d
}

// cmdDispatch runs the dispatcher (or its status subcommand).
func (a *App) cmdDispatch(args []string) int {
	if len(args) > 0 && (args[0] == "status" || args[0] == "--status" || args[0] == "-status") {
		return a.cmdDispatchStatus(args[1:])
	}
	fs := flag.NewFlagSet("dispatch", flag.ContinueOnError)
	d := addDispatchFlags(fs)
	cf := addChannelFlags(fs)
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *d.url == "" {
		*d.url = a.EnvURL
	}
	if *d.url == "" {
		a.failf(model.CodeBadRequest,
			"dispatch requires a board server: --url or $LIAISELY_URL (the dispatcher is remote-only)")
		return 1
	}
	if *d.board == "" {
		a.failf(model.CodeBadRequest, "dispatch requires --board <key|*>")
		return 1
	}
	if *d.token == "" {
		*d.token = os.Getenv("LIAISELY_TOKEN")
	}
	if *d.routing != dispatcher.RouteCapability && *d.routing != dispatcher.RouteRR {
		a.failf(model.CodeBadRequest, "invalid --routing %q (want capability|rr)", *d.routing)
		return 1
	}
	if *d.triage != dispatcher.TriageOn && *d.triage != dispatcher.TriageOff {
		a.failf(model.CodeBadRequest, "invalid --triage %q (want on|off)", *d.triage)
		return 1
	}
	if *d.preExpiry != dispatcher.PreExpiryOn && *d.preExpiry != dispatcher.PreExpiryOff {
		a.failf(model.CodeBadRequest, "invalid --pre-expiry %q (want on|off)", *d.preExpiry)
		return 1
	}
	// LLM surface (plan M7 §2.3 — the only LLM surface in M7): env-gated,
	// never a flag. Unset ⇒ zero LLM calls; set ⇒ the T1 rationale.
	llmBase := os.Getenv("LLM_BASE_URL")
	if llmBase != "" && !llm.IsURL(llmBase) {
		a.failf(model.CodeBadRequest, "invalid LLM_BASE_URL %q (want an http(s) URL)", llmBase)
		return 1
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*d.logLevel)); err != nil {
		a.failf(model.CodeBadRequest, "invalid --log-level %q (want debug|info|warn|error)", *d.logLevel)
		return 1
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	st, err := dispatcher.Open(*d.state)
	if err != nil {
		a.failf(model.CodeInternal, "open dispatcher state: %v", err)
		return 1
	}
	defer st.Close()

	// Wake channels per agent (plan M6 §4.2).
	chans, err := buildChannels(cf, *d.url, *d.token, *d.board)
	if err != nil {
		a.failf(model.CodeBadRequest, "%v", err)
		return 1
	}

	// Identity is fixed: the dispatcher acts only as itself (plan M6 §2.1).
	b := api.NewRemote(*d.url, *d.token, dispatcher.Identity)
	cfg := dispatcher.Config{
		Board:           *d.board,
		Routing:         *d.routing,
		Triage:          *d.triage,
		PreExpiry:       *d.preExpiry,
		Tick:            *d.tick,
		ReviewStale:     *d.reviewStale,
		MentionStale:    *d.mentionStale,
		PreExpiryWindow: *d.preExpiryWindow,
		Channels:        chans,
		LLMBaseURL:      llmBase,
		LLMModel:        os.Getenv("LLM_MODEL"),
		Log:             log,
	}
	log.Info("dispatch starting",
		"url", *d.url, "board", *d.board, "state", *d.state, "routing", *d.routing, "triage", *d.triage,
		"llm", llmBase != "",
		"tick", tickStr(*d.tick), "review_stale", durStr(*d.reviewStale), "mention_stale", durStr(*d.mentionStale),
		"pre_expiry", *d.preExpiry, "pre_expiry_window", durStr(*d.preExpiryWindow),
		"channels", channelNames(chans))
	disp := dispatcher.New(b, st, cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := disp.Run(ctx); err != nil && ctx.Err() == nil {
		a.failf(model.CodeInternal, "dispatch: %v", err)
		return 1
	}
	log.Info("dispatch stopped")
	return 0
}

// tickStr renders a tick duration, marking the default when unset.
func tickStr(d time.Duration) string {
	if d <= 0 {
		return "30s (default)"
	}
	return d.String()
}

// durStr renders a duration flag, marking the default when unset.
func durStr(d time.Duration) string {
	if d <= 0 {
		return "default"
	}
	return d.String()
}

// ---- wake channels -----------------------------------------------------------

// channelFlags holds the wake-channel flag values (shared by dispatch and
// dispatch status).
type channelFlags struct {
	opencodeURL      *string
	opencodeAgent    *string
	opencodeDir      *string
	opencodeAuth     *string
	hermesURL        *string
	hermesAgent      *string
	hermesSessionID  *string
	hermesSessionKey *string
	tuiwsCmd         *string
	tuiwsAgent       *string
}

// dispatchHandler exposes the dispatch verb to the command table (the
// tagged half of the tag split): the untagged build compiles
// dispatch_stub.go instead, and its refusal names the build.
func (a *App) dispatchHandler() (func([]string) int, bool) {
	return a.cmdDispatch, true
}

// addChannelFlags registers the wake-channel flags on fs.
func addChannelFlags(fs *flag.FlagSet) *channelFlags {
	cf := &channelFlags{}
	cf.opencodeURL = fs.String("opencode", "", "OpenCode wake channel: service URL, for agent --opencode-agent (default $LIAISELY_WAKE_OPENCODE)")
	cf.opencodeAgent = fs.String("opencode-agent", "opencode", "agent served by the OpenCode channel")
	cf.opencodeDir = fs.String("opencode-dir", "", "project dir pinned as the wake session's location (default $LIAISELY_WAKE_OPENCODE_DIR, else the dispatcher's cwd)")
	cf.opencodeAuth = fs.String("opencode-auth", "", "OpenCode service credentials user:pass (Basic auth; default $LIAISELY_WAKE_OPENCODE_AUTH)")
	cf.hermesURL = fs.String("hermes", "", "Hermes wake channel: API server URL, for agent --hermes-agent (default $LIAISELY_WAKE_HERMES)")
	cf.hermesAgent = fs.String("hermes-agent", "hermes", "agent served by the Hermes channel")
	cf.hermesSessionID = fs.String("hermes-session-id", "", "X-Hermes-Session-Id (default $LIAISELY_WAKE_HERMES_SESSION_ID)")
	cf.hermesSessionKey = fs.String("hermes-session-key", "", "X-Hermes-Session-Key (default $LIAISELY_WAKE_HERMES_SESSION_KEY)")
	cf.tuiwsCmd = fs.String("tuiws", "", "TUI gateway wake channel: stdio command (argv), for agent --tuiws-agent (default $LIAISELY_WAKE_TUIWS)")
	cf.tuiwsAgent = fs.String("tuiws-agent", "hermes", "agent served by the TUI gateway channel")
	return cf
}

// buildChannels constructs the agent→channel map from the flags (with
// env-var fallbacks, matching the CLI's --url/$LIAISELY_URL convention).
// An unset channel simply stays absent: its agent gets layer 1 only.
func buildChannels(cf *channelFlags, boardURL, token, board string) (map[string]channels.Channel, error) {
	var out map[string]channels.Channel
	if u := orEnv(*cf.opencodeURL, "LIAISELY_WAKE_OPENCODE"); u != "" {
		basicUser, basicPass, aerr := parseBasicAuth(orEnv(*cf.opencodeAuth, "LIAISELY_WAKE_OPENCODE_AUTH"))
		if aerr != nil {
			return nil, aerr
		}
		oc, err := channels.NewOpenCode(channels.OpenCodeConfig{
			URL:        u,
			BasicUser:  basicUser,
			BasicPass:  basicPass,
			ProjectDir: orEnv(*cf.opencodeDir, "LIAISELY_WAKE_OPENCODE_DIR"),
			Env:        sessionEnv(boardURL, token, *cf.opencodeAgent, board),
		})
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]channels.Channel{}
		}
		out[*cf.opencodeAgent] = oc
	}
	if u := orEnv(*cf.hermesURL, "LIAISELY_WAKE_HERMES"); u != "" {
		hm, err := channels.NewHermes(channels.HermesConfig{
			URL:        u,
			SessionID:  orEnv(*cf.hermesSessionID, "LIAISELY_WAKE_HERMES_SESSION_ID"),
			SessionKey: orEnv(*cf.hermesSessionKey, "LIAISELY_WAKE_HERMES_SESSION_KEY"),
		})
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]channels.Channel{}
		}
		out[*cf.hermesAgent] = hm
	}
	if c := orEnv(*cf.tuiwsCmd, "LIAISELY_WAKE_TUIWS"); c != "" {
		tr, err := channels.NewTUIWS(channels.TUIWSConfig{Cmd: strings.Fields(c)})
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]channels.Channel{}
		}
		out[*cf.tuiwsAgent] = tr
	}
	return out, nil
}

// sessionEnv is the environment the OpenCode channel provisions on the
// wake session at creation: the board credentials, so the woken agent can
// act on the wake with the liaisely CLI on its first turn (no credential
// in the prompt text).
func sessionEnv(boardURL, token, agent, board string) map[string]string {
	env := map[string]string{
		"LIAISELY_URL":   boardURL,
		"LIAISELY_AGENT": agent,
	}
	if token != "" {
		env["LIAISELY_TOKEN"] = token
	}
	if board != "" && board != "*" {
		env["LIAISELY_BOARD"] = board
	}
	return env
}

// channelNames renders the agent→channel map for the startup log line.
func channelNames(chans map[string]channels.Channel) string {
	if len(chans) == 0 {
		return "none (layer 1 only)"
	}
	var s string
	for agent, ch := range chans {
		if s != "" {
			s += ","
		}
		s += agent + "=" + ch.Name()
	}
	return s
}

func orEnv(v, env string) string {
	if v != "" {
		return v
	}
	return os.Getenv(env)
}

// parseBasicAuth splits a "user:pass" pair (empty = no auth).
func parseBasicAuth(v string) (string, string, error) {
	if v == "" {
		return "", "", nil
	}
	user, pass, found := strings.Cut(v, ":")
	if !found || user == "" {
		return "", "", fmt.Errorf("--opencode-auth wants user:pass (got %q)", v)
	}
	return user, pass, nil
}

// cmdDispatchStatus shows the dispatcher's own state (plan M6 §4.1:
// "counts visible in liaisely dispatch status"): cursors, review aging
// clocks, pending mentions, the recent delivery log, and the wake
// channels' liveness.
func (a *App) cmdDispatchStatus(args []string) int {
	fs := flag.NewFlagSet("dispatch status", flag.ContinueOnError)
	state := fs.String("state", "liaisely.dispatch.db", "dispatcher state file")
	limit := fs.Int("limit", 20, "delivery log rows to show (0 = all)")
	jsonOut := fs.Bool("json", false, "JSON output (the default; explicit form for scripts)")
	_ = jsonOut // JSON is the default rendering; --table (global) switches
	cf := addChannelFlags(fs)
	// The channel probes need the board URL/token to build the channels
	// (the probes themselves hit the channel services, not the board).
	url := fs.String("url", "", "board server URL (default $LIAISELY_URL; only for the channel probes)")
	token := fs.String("token", "", "bearer token (default $LIAISELY_TOKEN; only for the channel probes)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *url == "" {
		*url = a.EnvURL
	}
	if *token == "" {
		*token = os.Getenv("LIAISELY_TOKEN")
	}
	st, err := dispatcher.Open(*state)
	if err != nil {
		a.failf(model.CodeInternal, "open dispatcher state: %v", err)
		return 1
	}
	defer st.Close()
	ctx := ctx()
	out := dispatchStatusOut{}
	if out.Cursors, err = st.ListCursors(ctx); err != nil {
		return a.fail(err)
	}
	if out.ReviewSince, err = st.ListReviewSince(ctx); err != nil {
		return a.fail(err)
	}
	if out.Pending, err = st.ListPending(ctx); err != nil {
		return a.fail(err)
	}
	// The per-agent table (plan M7 §4.3, D2) aggregates the FULL delivery
	// log, not just the displayed window.
	var all []dispatcher.Delivery
	if all, err = st.ListDeliveries(ctx, 0); err != nil {
		return a.fail(err)
	}
	out.ByAgent = agentDeliverySummary(all)
	out.Deliveries = all
	if *limit > 0 && *limit < len(out.Deliveries) {
		out.Deliveries = out.Deliveries[:*limit]
	}
	// Wake-channel liveness (plan M6 §4.2: one probe per channel).
	chans, err := buildChannels(cf, *url, *token, "")
	if err != nil {
		a.failf(model.CodeBadRequest, "%v", err)
		return 1
	}
	if len(chans) > 0 {
		out.Channels = map[string]channelProbe{}
		for agent, ch := range chans {
			p := channelProbe{Detail: "no probe"}
			if pr, ok := ch.(channels.Prober); ok {
				pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				p.OK, p.Detail = pr.Probe(pctx)
				cancel()
			}
			out.Channels[agent] = p
		}
	}
	if a.Table {
		return a.emitStatusTable(out)
	}
	return a.emit(out)
}

// dispatchStatusOut is the `dispatch status` payload (JSON default,
// --table renders the human report).
type dispatchStatusOut struct {
	Cursors     map[string]int64            `json:"cursors"`
	ReviewSince []dispatcher.ReviewSinceRow `json:"review_since"`
	Pending     []dispatcher.Pending        `json:"pending"`
	Deliveries  []dispatcher.Delivery       `json:"deliveries"`
	ByAgent     []agentDelivery             `json:"by_agent"`
	Channels    map[string]channelProbe     `json:"channels,omitempty"`
}

// agentDelivery is one row of the per-agent delivery table in
// `dispatch status` (plan M7 §4.3, D2): deliveries by rule/channel/status
// plus the suppressed rows with their reasons.
type agentDelivery struct {
	Agent        string         `json:"agent"`
	ByRule       map[string]int `json:"by_rule"`
	ByChannel    map[string]int `json:"by_channel,omitempty"`
	ByStatus     map[string]int `json:"by_status"`
	Suppressions []suppression  `json:"suppressions,omitempty"`
}

// suppression is one declined push with its reason (the Detail of the
// suppressed row).
type suppression struct {
	Rule   string `json:"rule"`
	Board  string `json:"board"`
	Task   string `json:"task,omitempty"`
	Reason string `json:"reason"`
}

// agentDeliverySummary aggregates the delivery log per agent (sorted by
// name for stable output).
func agentDeliverySummary(rows []dispatcher.Delivery) []agentDelivery {
	idx := map[string]*agentDelivery{}
	for _, d := range rows {
		if d.Agent == "" {
			continue // no per-agent row for unattributed rows
		}
		r, ok := idx[d.Agent]
		if !ok {
			r = &agentDelivery{
				Agent:     d.Agent,
				ByRule:    map[string]int{},
				ByChannel: map[string]int{},
				ByStatus:  map[string]int{},
			}
			idx[d.Agent] = r
		}
		r.ByRule[d.Rule]++
		r.ByStatus[d.Status]++
		if d.Channel != "" {
			r.ByChannel[d.Channel]++
		}
		if d.Status == dispatcher.Suppressed {
			r.Suppressions = append(r.Suppressions, suppression{
				Rule: d.Rule, Board: d.Board, Task: d.Task, Reason: d.Detail,
			})
		}
	}
	out := make([]agentDelivery, 0, len(idx))
	for _, name := range sortedKeys(idx) {
		out = append(out, *idx[name])
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// emitStatusTable renders the human-readable status report (the --table
// form): the per-agent delivery table leads, then suppressions with
// reasons, then the recent delivery log.
func (a *App) emitStatusTable(out dispatchStatusOut) int {
	var b strings.Builder
	fmt.Fprintf(&b, "cursors:  ")
	join := func(pairs []string) string {
		if len(pairs) == 0 {
			return "(none)"
		}
		return strings.Join(pairs, "  ")
	}
	var cur []string
	for board, seq := range out.Cursors {
		cur = append(cur, fmt.Sprintf("%s=%d", board, seq))
	}
	sort.Strings(cur)
	fmt.Fprintf(&b, "%s\n", join(cur))
	var rev []string
	for _, r := range out.ReviewSince {
		rev = append(rev, fmt.Sprintf("%s/%s since %s", r.Board, r.Task, r.Since.UTC().Format("15:04:05Z")))
	}
	sort.Strings(rev)
	fmt.Fprintf(&b, "review:   %s\n", join(rev))
	var pen []string
	for _, p := range out.Pending {
		pen = append(pen, fmt.Sprintf("%s/%s @%s (attempts %d)", p.Board, p.Task, p.Agent, p.Attempts))
	}
	sort.Strings(pen)
	fmt.Fprintf(&b, "pending:  %s\n", join(pen))
	if len(out.Channels) > 0 {
		var ch []string
		for agent, p := range out.Channels {
			ch = append(ch, fmt.Sprintf("%s: %v (%s)", agent, p.OK, p.Detail))
		}
		sort.Strings(ch)
		fmt.Fprintf(&b, "channels: %s\n", join(ch))
	}
	fmt.Fprintf(&b, "\ndeliveries by agent:\n")
	if len(out.ByAgent) == 0 {
		fmt.Fprintf(&b, "  (no delivery rows)\n")
	} else {
		fmt.Fprintf(&b, "  %-12s %8s %8s %9s %8s %6s  rules\n",
			"agent", "deliver", "queued", "ch_down", "suppress", "failed")
		for _, r := range out.ByAgent {
			rules := make([]string, 0, len(r.ByRule))
			for rule, n := range r.ByRule {
				rules = append(rules, fmt.Sprintf("%s=%d", rule, n))
			}
			sort.Strings(rules)
			fmt.Fprintf(&b, "  %-12s %8d %8d %9d %8d %6d  %s\n",
				r.Agent, r.ByStatus[dispatcher.Delivered], r.ByStatus[dispatcher.Queued],
				r.ByStatus[dispatcher.ChannelDown], r.ByStatus[dispatcher.Suppressed],
				r.ByStatus[dispatcher.Failed], strings.Join(rules, " "))
		}
	}
	var sups []string
	for _, r := range out.ByAgent {
		for _, s := range r.Suppressions {
			sups = append(sups, fmt.Sprintf("  %-10s %s @%s %s (%s)", r.Agent, s.Rule, s.Task, s.Reason, s.Board))
		}
	}
	if len(sups) > 0 {
		fmt.Fprintf(&b, "\nsuppressed (reason):\n")
		sort.Strings(sups)
		for _, s := range sups {
			fmt.Fprintf(&b, "%s\n", s)
		}
	}
	fmt.Fprintf(&b, "\nrecent deliveries (newest first):\n")
	if len(out.Deliveries) == 0 {
		fmt.Fprintf(&b, "  (none)\n")
	}
	for _, d := range out.Deliveries {
		fmt.Fprintf(&b, "  %3d  %s  %-7s %-20s %-8s %-10s %-12s %-10s %s\n",
			d.ID, d.Ts.UTC().Format("15:04:05Z"), d.Layer, d.Rule, d.Board, d.Task,
			d.Agent, d.Status, d.Detail)
	}
	fmt.Fprint(os.Stdout, b.String())
	return 0
}

// channelProbe is one wake channel's liveness in the status output.
type channelProbe struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

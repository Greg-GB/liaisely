// SPDX-License-Identifier: AGPL-3.0-only

// Package a2aserver is the A2A face of the board (plan §18.5): the board
// exposed as an A2A agent — a well-known agent card plus a JSON-RPC endpoint
// (message/send, message/stream, tasks/get, tasks/list, tasks/cancel) on top
// of the a2a-go v2 SDK.
//
// Identity model: the board's tasks table stays the source of truth. A small
// join table (store.A2ATaskRow, schema v2) carries the A2A id space — task
// UUID, context id, A2A-side state, conversation history — and both id
// spaces resolve from either side (board row a2a_id ↔ join row task_key).
//
// Cross-face propagation (plan §18.5 / test I7): state changes made on ANY
// face (REST, CLI, MCP, or A2A) must reach A2A subscribers. The Board is
// the arbiter: the Bridge watches the engine's event log, re-derives the A2A
// state from the live board task, overwrites the join row (no OCC — the
// board's activity log is the authority), and writes a TaskStatusUpdateEvent
// into the SDK's in-memory event queue so live SSE subscribers receive it.
//
// State mapping (§18.5, roles):
//
//	start/ready    → TASK_STATE_SUBMITTED
//	active         → TASK_STATE_WORKING
//	review/blocked → TASK_STATE_INPUT_REQUIRED
//	primary end    → TASK_STATE_COMPLETED
//	other end      → TASK_STATE_CANCELED
package a2aserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/eventqueue"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// boardActor is the A2A face's board identity, the FALLBACK actor when a
// request carries no per-call identity (no per-agent token, no X-Agent, no
// host default agent). §21's shared token alone identifies the face, not
// the caller, so identity-less mutations go down under the face and the
// audit trail still names who did what (LIA-165).
const boardActor = "a2a"

// Metadata keys that carry the board link in an A2A task's metadata (§18.5
// id-space resolution): they make both id spaces resolvable from the A2A
// side without a database round-trip.
const (
	metaBoard   = "board"
	metaTaskKey = "task_key"
	// metaWatchDeadline carries the caller's patience for one A2A watch,
	// in SECONDS (a JSON number), in the message metadata. 0/absent =
	// today's watch-until-terminal behavior. Bounded by maxWatch.
	// A2A-face semantics (LIA-466): the board workflow is untouched.
	metaWatchDeadline = "watch_deadline"
	// metaLate marks a terminal status update that arrived AFTER the
	// caller's watch deadline had passed: recorded as late, never
	// silently consumed as an on-time success (LIA-466).
	metaLate = "late"
)

// Config is the A2A face configuration.
type Config struct {
	Version string // binary version (agent card)
	Board   string // default board for messages that carry no board metadata
	BaseURL string // published base URL (agent card endpoint); "" = derive from Host
	Agent   string // default actor for identity-less mutations (host default, like the MCP face)
	Log     *slog.Logger
}

// WithAgent attaches the per-call board identity the host auth layer
// resolved for an A2A request (a per-agent token's locked owner, or
// X-Agent on the shared token). The A2A protocol carries no identity
// header of its own; the bearer-resolved identity rides the request
// context the SDK passes to the executor (LIA-165).
func WithAgent(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, actorKey{}, agent)
}

// AgentFrom returns the identity attached by WithAgent ("" when absent).
func AgentFrom(ctx context.Context) string {
	v, _ := ctx.Value(actorKey{}).(string)
	return v
}

// Server wires the A2A face: agent card, JSON-RPC endpoint, task store,
// executor, and the cross-face bridge.
type Server struct {
	cfg     Config
	core    *logic.Core
	db      *store.DB
	qm      eventqueue.Manager
	tstore  *Store
	exec    *Executor
	bridge  *Bridge
	handler a2asrv.RequestHandler
}

// New builds the A2A face over an engine. The event queue manager is the
// SDK's in-memory implementation: per-task brokers that live for the process
// lifetime (no live A2A subscriber survives a restart; the store self-heals
// on read, so nothing is lost).
func New(core *logic.Core, db *store.DB, cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	qm := eventqueue.NewInMemoryManager()
	tstore := NewStore(db, core)
	s := &Server{
		cfg:    cfg,
		core:   core,
		db:     db,
		qm:     qm,
		tstore: tstore,
	}
	s.exec = NewExecutor(core, db, cfg.Board, cfg.Agent, cfg.Log)
	s.bridge = NewBridge(core, db, qm, cfg.Log)
	s.handler = a2asrv.NewHandler(s.exec,
		a2asrv.WithTaskStore(tstore),
		a2asrv.WithEventQueueManager(qm),
		a2asrv.WithLogger(cfg.Log),
	)
	return s
}

// CardHandler serves the agent card at the well-known path. The card is
// rendered per request (json.Marshal, mirroring the SDK's static card
// handler): its endpoint URL is Config.BaseURL when set (the compose-
// published URL), else the request's Host — so the card is correct whether
// the board is reached directly or through a reverse proxy.
func (s *Server) CardHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodGet:
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		url := s.cfg.BaseURL
		if url == "" {
			url = "http://" + r.Host
		}
		card := buildCard(s.cfg.Version, url, s.cfg.Board)
		b, err := json.Marshal(card)
		if err != nil {
			s.cfg.Log.Error("marshal agent card", "err", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(b); err != nil {
			s.cfg.Log.Error("write agent card", "err", err)
		}
	})
}

// JSONRPC returns the JSON-RPC transport handler for the /a2a endpoint.
func (s *Server) JSONRPC() http.Handler {
	return a2asrv.NewJSONRPCHandler(s.handler)
}

// Start launches the background pieces (the cross-face bridge) in a
// goroutine that runs until ctx is done.
func (s *Server) Start(ctx context.Context) {
	go s.bridge.Run(ctx)
}

// Store exposes the task store (tests: direct join-row assertions).
func (s *Server) Store() *Store { return s.tstore }

// buildCard constructs the agent card (plan §18.5). Skills: create_task,
// get_task, cancel_task, list_tasks. Streaming on, push notifications off
// (MVP). A2A 1.0 cards carry no top-level URL or protocol version: the
// endpoint lives in SupportedInterfaces.
func buildCard(version, url, defaultBoard string) *a2a.AgentCard {
	desc := "Liaisely board agent: send a message to create a board task and " +
		"track its lifecycle. Task state follows the board's workflow " +
		"(submitted=ready, working=active, input-required=review/blocked, " +
		"completed=done, canceled=cancelled). The board is the source of " +
		"truth: changes made on any face propagate to A2A subscribers."
	if defaultBoard != "" {
		desc += " Default board: " + defaultBoard + "."
	} else {
		desc += " Set the 'board' field in message metadata to target a specific board."
	}
	endpoint := url + "/a2a"
	return &a2a.AgentCard{
		Name:        "liaisely",
		Version:     version,
		Description: desc,
		Capabilities: a2a.AgentCapabilities{
			Streaming:         true,
			PushNotifications: false,
		},
		SupportedInterfaces: []*a2a.AgentInterface{
			{
				URL:             endpoint,
				ProtocolBinding: a2a.TransportProtocolJSONRPC,
				ProtocolVersion: a2a.Version,
			},
		},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"application/json"},
		Skills: []a2a.AgentSkill{
			{
				ID:          "create_task",
				Name:        "Create task",
				Description: "A message's text becomes a new board task (title = first line, description = full text). The response task's metadata carries board and task_key.",
				Tags:        []string{"kanban", "board"},
				Examples:    []string{"Investigate the flaky claim test on the build board"},
			},
			{
				ID:          "get_task",
				Name:        "Get task",
				Description: "Fetch a board task's current A2A state (self-healed from the live board on every read).",
				Tags:        []string{"kanban", "board"},
			},
			{
				ID:          "cancel_task",
				Name:        "Cancel task",
				Description: "Cancel a board task (moves it to the workflow's cancelled end status).",
				Tags:        []string{"kanban", "board"},
			},
			{
				ID:          "list_tasks",
				Name:        "List tasks",
				Description: "List board tasks in A2A form with pagination.",
				Tags:        []string{"kanban", "board"},
			},
		},
	}
}

// mapState maps a board task to its A2A state (§18.5). wf must be the task's
// board workflow; t must be non-nil.
func mapState(wf *model.Workflow, t *model.Task) a2a.TaskState {
	st, ok := wf.Status(t.Status)
	if !ok {
		// Unknown status (corrupt row or workflow drift): report working —
		// the task exists and is not terminal; the board's own reads will
		// surface the drift elsewhere.
		return a2a.TaskStateWorking
	}
	switch st.Role {
	case model.RoleStart, model.RoleReady:
		return a2a.TaskStateSubmitted
	case model.RoleActive:
		return a2a.TaskStateWorking
	case model.RoleReview, model.RoleBlocked:
		return a2a.TaskStateInputRequired
	case model.RoleEnd:
		primary, err := wf.PrimaryEnd()
		if err == nil && primary.Key == t.Status {
			return a2a.TaskStateCompleted
		}
		return a2a.TaskStateCanceled
	default:
		return a2a.TaskStateWorking
	}
}

// a2aErr maps an engine error to an A2A error: the canonical SDK sentinel
// (which the JSON-RPC layer turns into a wire error code) plus the board's
// canonical code in error.data (plan §18.2).
func a2aErr(err error) error {
	if err == nil {
		return nil
	}
	var merr *model.Error
	if !errors.As(err, &merr) {
		return a2a.NewError(a2a.ErrInternalError, err.Error())
	}
	var sentinel error
	switch merr.Code {
	case model.CodeNotFound:
		sentinel = a2a.ErrTaskNotFound
	case model.CodeNotAssignee, model.CodeAuthRequired:
		sentinel = a2a.ErrUnauthorized
	case model.CodeBadRequest:
		sentinel = a2a.ErrInvalidParams
	default:
		sentinel = a2a.ErrInternalError
	}
	return a2a.NewError(sentinel, merr.Error()).
		WithDetails(map[string]any{"code": merr.Code, "message": merr.Message})
}

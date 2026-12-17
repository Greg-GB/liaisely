// SPDX-License-Identifier: AGPL-3.0-only

// board_test.go — the human board page gate (M6 D5, made writable M12,
// LIA-154):
//
//   1. GET /board serves the page shell PUBLICLY (no token, no
//      liveness) as text/html — the shell carries no data, so a
//      token-less viewer can open it and the page asks for the token
//      (?token= in the URL, or the in-page field), and the shell loads
//      the client from /static/ (served publicly: code, not data).
//   2. The page's network contract (replacing M6 D5's read-only pin,
//      now checked against the EMITTED dist/ — the bytes the browser
//      runs):
//        * the platform fetch is referenced exactly ONCE in the whole
//          dist (the client's default fetcher) — the page has no
//          second channel to the network; no other network primitive;
//        * no client-side storage (the page holds nothing: the token
//          law);
//        * the write-verb pin: PUT and DELETE may appear only as
//          quoted method-string literals (the admin section, M13,
//          LIA-373) — any other occurrence is a contract violation;
//          the verb-by-verb pin lives in web/tests/api.test.ts;
//        * every /api/v1/ route literal is on the allowlist: the
//          board's GET routes plus the M12 write routes and the admin
//          routes (pattern form, {key} substituted at call time) — and
//          every allowlisted route is present, so the check cannot pass
//          vacuously.
//
//   A future edit that smuggles a mutating fetch target or a second
//   network channel fails the suite here, on the artifact that ships.

package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/pairing"
)

// readAll drains a response body, failing the test on a read error.
func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

// boardPageRoutes is the full fetch-target allowlist for the board page:
// exactly the board's GET routes (registerREST in rest.go + events.go)
// plus the M12 minimal write surface (create, comment, move, claim —
// create/move/comment ride routes already listed for reads) and the admin surface (M13,
// LIA-373): the deployment read, the workflow editor, the agent token,
// the agent configuration (LIA-691), and account management — every one
// of them an existing engine route.
// The {key}/{taskkey}/{agent}/{name} placeholders match the route
// pattern, not a literal path segment — the client substitutes them at
// call time.
var boardPageRoutes = []string{
	"/api/v1/boards",
	"/api/v1/boards/{key}",
	"/api/v1/boards/{key}/tasks",
	"/api/v1/boards/{key}/tasks/search", // the FTS5 route (LIA-249), pinned by the LIA-300 search box
	"/api/v1/boards/{key}/tasks/{taskkey}",
	"/api/v1/boards/{key}/tasks/{taskkey}/comments",
	"/api/v1/boards/{key}/tasks/{taskkey}/decision-trace", // the row's "why" read (the review-rules rollout, R1): the progression node graph's data source
	"/api/v1/boards/{key}/tasks/{taskkey}/claim",
	"/api/v1/boards/{key}/tasks/{taskkey}/release", // the assignee's voluntary release (LIA-798)
	"/api/v1/boards/{key}/tasks/{taskkey}/unblock", // the blocked row's exit (LIA-799)
	"/api/v1/boards/{key}/tasks/{taskkey}/approve", // the reviewer's terminal action (LIA-328)
	"/api/v1/boards/{key}/tasks/{taskkey}/reject",  // the reviewer's refusal (LIA-328)
	// the read-only artifact render (M13, LIA-312): the module-level
	// text fetch in api.ts targets it directly (not a client method).
	"/api/v1/boards/{key}/tasks/{taskkey}/artifacts/{index}/render",
	"/api/v1/boards/{key}/ask",
	// the rollups view (LIA-443): the deterministic digest + report reads.
	"/api/v1/boards/{key}/digest",
	"/api/v1/boards/{key}/report",
	"/api/v1/boards/{key}/pr-facts",
	"/api/v1/boards/{key}/attention", // the pending-decision window (M13, LIA-311; the dedicated view, LIA-563)
	"/api/v1/boards/{key}/roster",    // the read-only token roster (M13, LIA-324)
	// the documents view (LIA-693): the board's document entity reads
	// (the list + the get; the page renders, it never writes).
	"/api/v1/boards/{key}/documents",
	"/api/v1/boards/{key}/documents/{dockey}",
	"/api/v1/boards/{key}/documents/{dockey}/delete", // the document delete (LIA-800)
	"/api/v1/boards/{key}/documents/search",          // the search box (LIA-694): the phase-2 phrase-law route
	"/api/v1/events",
	"/api/v1/who",
	"/api/v1/me", // the signed-in identity (M13, LIA-387)
	"/api/v1/stats",
	// sessions (LIA-401): one-time token entry. The client POSTs the
	// exchange and DELETEs the sign-out revoke; the page stores the
	// returned session id, never the raw token.
	"/api/v1/sessions",
	"/api/v1/sessions/{id}",
	// the admin surface (M13, LIA-373): existing engine routes.
	"/api/v1/info",
	"/api/v1/boards/{key}/workflow",
	"/api/v1/boards/{key}/automerge",
	"/api/v1/boards/{key}/github-repo", // the board's repo binding: the admin tab's Auto-merge card writes it
	"/api/v1/agents/tokens",
	"/api/v1/agents/{agent}/token",
	"/api/v1/agents/{agent}", // the roster editor (LIA-691): set capabilities + roles
	"/api/v1/accounts",
	"/api/v1/accounts/{name}",
	"/api/v1/accounts/{name}/token",
}

// TestBoardPageServedPublic proves the page shell renders without a
// token (auth.go passes /board through) and that the route is GET-only
// at the server level too (a POST gets the canonical 405 envelope).
func TestBoardPageServedPublic(t *testing.T) {
	e := newItEnv(t)

	// No auth headers at all: the shell must render token-less.
	res, err := http.Get(e.ts.URL + "/board")
	if err != nil {
		t.Fatalf("GET /board: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /board: status = %d, want 200 (the shell is public)", res.StatusCode)
	}
	ct := res.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET /board: Content-Type = %q, want text/html", ct)
	}
	body := readAll(t, res.Body)
	for _, marker := range []string{
		"<title>liaisely",
		`id="board"`,  // board selector
		`id="me"`,     // the signed-in identity chip (M13, LIA-387)
		`id="cols"`,   // status columns
		`id="who"`,    // who panel
		`id="feed"`,   // live event feed
		`id="stats"`,  // stats
		`id="config"`, // the configuration view (M13, LIA-323)
		`id="roster"`, // the read-only token roster (M13, LIA-324)
		`id="admin"`,  // the admin section (M13, LIA-373)
		// the client: loaded from /static/ (code, not data), nothing inline
		`src="/static/main.js"`,
	} {
		if !strings.Contains(body, marker) {
			t.Errorf("GET /board: page is missing the %q marker", marker)
		}
	}

	// The page route is GET-only: a POST gets the canonical envelope.
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/board", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+itToken)
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /board: %v", err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /board: status = %d, want 405 (the page is GET-only)", res2.StatusCode)
	}
	var env struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.NewDecoder(res2.Body).Decode(&env); err != nil {
		t.Fatalf("POST /board: body is not the canonical JSON envelope: %v", err)
	}
}

// TestRootRedirectsToBoard proves the bare root answers a 302 to /board
// (the human page) without a token (LIA-573): the bare-host URL is the
// natural bookmark, and the redirect is public like /board. The root
// route is GET-only: a POST gets the canonical 405 envelope.
func TestRootRedirectsToBoard(t *testing.T) {
	e := newItEnv(t)

	// No auth headers; and a client that does not follow the redirect,
	// so the test sees the 302 itself.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Get(e.ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("GET /: status = %d, want 302", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); loc != "/board" {
		t.Fatalf("GET /: Location = %q, want /board", loc)
	}

	// The redirect is GET-only: any other method on / is not a route and
	// gets the canonical 404 envelope.
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+itToken)
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /: %v", err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /: status = %d, want 404 (the redirect is GET-only)", res2.StatusCode)
	}
	var env struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.NewDecoder(res2.Body).Decode(&env); err != nil {
		t.Fatalf("POST /: body is not the canonical JSON envelope: %v", err)
	}
	if env.Error.Code != "NOT_FOUND" {
		t.Fatalf("POST /: error code = %q, want NOT_FOUND", env.Error.Code)
	}
}

// TestStaticClientServed proves the client build is served publicly from
// /static/ (the shell loads it before any token exists), as JavaScript,
// and that an unknown name gets the canonical 404 envelope.
func TestStaticClientServed(t *testing.T) {
	e := newItEnv(t)

	res, err := http.Get(e.ts.URL + "/static/main.js")
	if err != nil {
		t.Fatalf("GET /static/main.js: %v", err)
	}
	body := readAll(t, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/main.js: status = %d, want 200 (the build is public: code, not data)", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Fatalf("GET /static/main.js: Content-Type = %q, want text/javascript", ct)
	}
	if len(body) == 0 {
		t.Fatal("GET /static/main.js: empty body — the client build is missing from the embed")
	}

	// An unknown name is a canonical 404 (no filesystem leak).
	res2, err := http.Get(e.ts.URL + "/static/no-such-file.js")
	if err != nil {
		t.Fatalf("GET /static/no-such-file.js: %v", err)
	}
	readAll(t, res2.Body)
	res2.Body.Close()
	if res2.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /static/no-such-file.js: status = %d, want 404", res2.StatusCode)
	}

	// A bare /static/ (empty name) is the same canonical 404 envelope.
	res3, err := http.Get(e.ts.URL + "/static/")
	if err != nil {
		t.Fatalf("GET /static/: %v", err)
	}
	readAll(t, res3.Body)
	res3.Body.Close()
	if res3.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /static/: status = %d, want 404", res3.StatusCode)
	}
}

// readPage reads the page shell and the emitted client files (the
// artifacts the browser loads: the shell from the package dir, the
// client from web/dist).
func readPage(t *testing.T) (shell string, js []string) {
	t.Helper()
	s, err := os.ReadFile("board.html")
	if err != nil {
		t.Fatalf("read board.html: %v", err)
	}
	shell = string(s)
	dir := filepath.Join("..", "..", "web", "dist")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read web/dist: %v (run npm run build in web/ and commit the dist)", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read web/dist/%s: %v", e.Name(), err)
		}
		js = append(js, string(b))
	}
	if len(js) == 0 {
		t.Fatal("web/dist carries no .js files (run npm run build in web/ and commit the dist)")
	}
	return shell, js
}

// TestBoardPageTokenHints pins the M9 D5 behavior (LIA-48): the page asks
// for the token in-page (a masked field in the shell, memory-only), and
// its failure hints name the class — a rejected token carries its HTTP
// status, a network failure carries the origin. The field lives in the
// shell; the TOKEN handling and the hints live in the emitted client.
// The URL form is gone (M13, LIA-319): ?token= is retired, the field is
// the only credential path, and no hint offers the URL form.
func TestBoardPageTokenHints(t *testing.T) {
	shell, js := readPage(t)

	// The in-page token field (the shell): present, masked, wired to a
	// form. M13, LIA-388 adds the show/hide toggle in the form and the
	// header switch button (hidden until a token is in memory). LIA-401
	// turns the form into the sign-in: the h2 says so, and the submit
	// button reads "sign in".
	for _, marker := range []string{
		`id="token-wrap"`,
		`id="token-in"`,
		`id="token-form"`,
		`type="password"`,
		`id="token-show"`,
		`id="token-switch"`,
		`<h2>sign in</h2>`,
		`id="forget-btn"`,
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the token-field marker %q", marker)
		}
	}

	// The client: TOKEN is a mutable in-memory value (the sign-in field
	// and the stored session set it — the URL is not a credential path
	// since M13, LIA-319), and the failure-class hints interpolate the
	// class (the auth hint names the HTTP status, the network hint names
	// the origin).
	client := strings.Join(js, "\n")
	for _, hint := range []string{
		"let TOKEN",
		"token rejected by the board (HTTP ",
		"board unreachable at ",
		// The one-line default hint (the full note rides the title
		// attribute — pinned by its own text below).
		"this board is private — sign in with a token below",
		"the shared board token opens only the admin surface",
		"switch token — the current session stays active until the new token signs in",
		// LIA-401: the session flow. Sign-in exchanges the token ONCE
		// (createSession), stores the session — never the raw token
		// (writeSession) — and boot prefers the stored session
		// (readSession). Sign-out revokes server-side (revokeSession).
		"createSession()",
		"writeSession(TOKEN)",
		"readSession()",
		"revokeSession(dead)",
	} {
		if !strings.Contains(client, hint) {
			t.Errorf("page client is missing the token marker %q", hint)
		}
	}
	// The retirement (M13, LIA-319): the URL form is no longer parsed
	// and no hint offers it — the field is the only credential path.
	if strings.Contains(client, "/board?token=") {
		t.Error("page client still offers the retired ?token= URL form (M13, LIA-319)")
	}
	if strings.Contains(client, `.get("token")`) {
		t.Error("page client still parses the token from the URL (M13, LIA-319)")
	}
}

// TestBoardPageFrame pins LIA-535: the app frame — the persistent
// shell with the left side navigation. The sidebar (the brand, the
// board selector, one nav item per view, and a footer carrying the
// token switcher, the signed-in chip, and the connection indicator) is
// the single navigation; the top header is the context bar (search,
// active-only, the new-task action); the views render in-flow in the
// content area — the fixed full-page overlays, the header's view
// buttons, the aside's duplicate triggers, the feed-panel toggle, and
// the per-view back buttons are all gone.
func TestBoardPageFrame(t *testing.T) {
	shell, js := readPage(t)

	// The frame's structure (the shell).
	for _, marker := range []string{
		`id="nav"`,          // the sidebar
		`id="nav-items"`,    // the view list
		`data-view="board"`, // one nav item per view
		`data-view="events"`,
		`data-view="rollups"`,
		`data-view="overview"`,
		`data-view="log"`,
		`data-view="timeline"`,
		`data-view="admin"`, // the admin view (LIA-543)
		`id="nav-foot"`,     // the footer: token switcher, chip, connection
		`id="content"`,      // the views' in-flow container
		`id="board-view"`,
		`id="panel-toggle"`, // the right-hand panel toggle (LIA-547)
		`id="admin-page"`,   // the admin view's panel (LIA-543)
		"flex: 1 1 180px",   // the variable-width columns
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the frame marker %q", marker)
		}
	}
	// The old navigation surfaces are gone: the header's view buttons,
	// the aside's duplicate triggers, the feed-panel toggle, and the
	// per-view back buttons.
	for _, gone := range []string{
		`id="feed-toggle"`,
		`id="feed-open"`,
		`id="rollups-open"`,
		`id="overview-open"`,
		`id="log-open"`,
		`id="timeline-open"`,
		`id="feed-open-aside"`,
		`id="rollups-open-aside"`,
		`id="timeline-open-aside"`,
		`id="feed-page-back"`,
		`id="rollups-page-back"`,
		`id="overview-page-back"`,
		`id="log-page-back"`,
		`id="timeline-page-back"`,
	} {
		if strings.Contains(shell, gone) {
			t.Errorf("page shell still carries the retired marker %q", gone)
		}
	}
	// The views are in-flow, not fixed overlays (the overlay itself is
	// still a modal and keeps its fixed positioning).
	if strings.Contains(shell, "z-index: 25") {
		t.Error("a view container is still a fixed overlay — the views render in-flow inside the frame")
	}
	// The view switch (the client).
	client := strings.Join(js, "\n")
	for _, marker := range []string{
		"showView", // the frame's view switcher
		"initNav",  // the sidebar's wiring
		`"board-view"`,
	} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the frame control %q", marker)
		}
	}

	// LIA-536: the button system. The shell's controls style through the
	// .btn classes (base, primary, ghost) and the shared .on active
	// state, on one control height — no ID-specific button selectors
	// remain in the CSS.
	for _, marker := range []string{
		`class="btn primary"`, // the primary actions (new task, sign in)
		`class="btn ghost"`,   // the text-like controls (sort, sign out)
		"height: 26px",        // the one control height
		".btn.on, .nav-item.on",
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the button-system marker %q", marker)
		}
	}
	for _, gone := range []string{
		`#new-task, #token-switch`, // the private header-button copy
		`#token-wrap button`,       // the private token-form copy
		`#pair-copy, #pair-toggle`, // the private aside copy
		`#feed-sort {`,             // the private sort-button copy
		`#feed-sort:hover`,
		`#rollups-page #rollups-window .btn.on`, // the private window active state
	} {
		if strings.Contains(shell, gone) {
			t.Errorf("page shell still carries the retired button-selector %q", gone)
		}
	}

	// No new network (TestBoardPageContract pins the network contract).
	// The no-storage rule: LIA-401 stores the server-side session
	// (never the raw token) in localStorage — the old remember modes
	// (sessionStorage, passphrase-encrypted) are retired. The cookie
	// ban is unchanged and pinned by name in TestBoardPageNoCookie.
	if strings.Contains(client, "document.cookie") {
		t.Fatalf("page client references document.cookie — the page introduces no cookie")
	}
}

// TestBoardPageViewPlacement pins the view pages' container: every
// view page (board-view + the -page views) must sit INSIDE the #content
// column. The app frame is the [nav | content] flex row with content as
// the vertical in-flow column; a page OUTSIDE #content becomes a sibling
// flex item of the row — #content shrinks and the page pins to the
// viewport's right edge (the 2026-11-26 attention/admin misplacement:
// right-aligned instead of centered). The overlay is a modal and stays
// outside, so it is not in the list.
func TestBoardPageViewPlacement(t *testing.T) {
	shell, _ := readPage(t)

	start := strings.Index(shell, `<div id="content"`)
	if start < 0 {
		t.Fatalf("shell has no <div id=\"content\"")
	}
	// Walk the div depth from #content's open tag to its matching close.
	s := shell[start:]
	depth := 0
	closeAt := -1
	for i := 0; i < len(s); {
		openIdx := strings.Index(s[i:], "<div")
		closeIdx := strings.Index(s[i:], "</div>")
		if openIdx < 0 && closeIdx < 0 {
			break
		}
		isOpen := openIdx >= 0 && (closeIdx < 0 || openIdx < closeIdx) &&
			(i+openIdx+len("<div") >= len(s) || s[i+openIdx+len("<div")] == ' ' || s[i+openIdx+len("<div")] == '>')
		if isOpen {
			depth++
			i += openIdx + len("<div")
		} else {
			depth--
			i += closeIdx + len("</div>")
			if depth == 0 {
				closeAt = start + i
				break
			}
		}
	}
	if closeAt < 0 {
		t.Fatalf("#content never closes in the shell")
	}
	for _, id := range []string{
		"board-view",
		"feed-page", "rollups-page", "overview-page", "log-page", "timeline-page",
		"flow-page", "attention-page", "admin-page",
	} {
		at := strings.Index(shell, `id="`+id+`"`)
		if at < 0 {
			t.Fatalf("shell has no view page %q", id)
		}
		if at < start || at >= closeAt {
			t.Errorf("view page %q sits outside #content — it would become a sibling flex item of the frame row (right-pinned instead of centered)", id)
		}
	}
}

// TestBoardPageFeedPage pins LIA-399: the event feed renders as a
// dedicated view of the frame (LIA-535: in-flow inside the content
// area, reached from the sidebar). The shell carries the view, its
// heading, and the date-order toggle; the list #feed sits exactly
// once — inside the view, no longer in the aside — and the client
// wires the view and gives Esc to the topmost surface (the overlay
// above the feed view).
func TestBoardPageFeedPage(t *testing.T) {
	shell, js := readPage(t)

	for _, marker := range []string{
		`id="feed-page"`,       // the view
		`data-view="events"`,   // the sidebar's nav item
		`id="feed-page-title"`, // the view heading
		`id="feed-sort"`,       // the date-order toggle
		// LIA-402: the toggle's title states what the click does — the
		// bare label read like an action and hid the flip direction.
		`click to show oldest first`,
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the feed-page marker %q", marker)
		}
	}
	// The feed list lives exactly once, in the page — the aside's copy
	// is gone.
	if n := strings.Count(shell, `id="feed"`); n != 1 {
		t.Errorf("shell carries %d feed lists, want 1 (the page's; the aside's left)", n)
	}

	client := strings.Join(js, "\n")
	for _, marker := range []string{
		"openFeedPage",  // the shared open path (both triggers)
		"closeFeedPage", // the back button + Esc
	} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the feed-page control %q", marker)
		}
	}
	// Esc closes the topmost surface: the overlay, else the feed page.
	if !strings.Contains(client, `else if (!$("feed-page").hidden)`) {
		t.Error("page client does not give Esc to the feed page when no overlay is open")
	}
	// No new network: the page is a render of state.feedItems, no second
	// data call (the long-poll loop is the single source of truth).
	if n := strings.Count(client, "globalThis.fetch"); n != 1 {
		t.Errorf("page client carries %d fetch references, want 1", n)
	}
}

// TestBoardPageLogPage pins LIA-448: the gapless event log renders as a
// dedicated view of the frame (LIA-535: in-flow, reached from the
// sidebar; the history browser, beside the live feed). The shell
// carries the view, its heading, the filter inputs (kind/actor/task/
// since/limit), the paging row, and the date-order toggle (LIA-648,
// the feed-sort idiom); the client wires the view and gives Esc to the
// topmost view. The data source is the existing events face
// (TestBoardPageContract pins the route allowlist).
func TestBoardPageLogPage(t *testing.T) {
	shell, js := readPage(t)

	for _, marker := range []string{
		`id="log-page"`,         // the view
		`data-view="log"`,       // the sidebar's nav item
		`id="log-page-title"`,   // the view heading
		`id="log-rows"`,         // the row list (scroll body)
		`id="log-caption"`,      // the seq-range caption
		`id="log-filter-kind"`,  // the kind filter (datalist-backed)
		`id="log-filter-actor"`, // the actor filter
		`id="log-filter-task"`,  // the task filter
		`id="log-filter-since"`, // the seq range's start (the cursor)
		`id="log-filter-limit"`, // the page size
		`id="log-kinds"`,        // the kind datalist (the engine's vocabulary)
		`id="log-query"`,        // run a fresh page
		`id="log-next"`,         // the cursor's next page
		`id="log-sort"`,         // the date-order toggle (LIA-648, the feed-sort idiom)
		// LIA-402: the toggle's title states what the click does — the
		// bare label read like an action and hid the flip direction.
		`click to show oldest first`,
		`class="log-filters"`, // the filter row
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the log-page marker %q", marker)
		}
	}

	client := strings.Join(js, "\n")
	for _, marker := range []string{
		"openLogPage", // the sidebar trigger
		"closeLogPage",
		"loadLog",         // the snapshot read (the view's data path)
		"LOG_KINDS",       // the datalist's vocabulary
		"initLogSort",     // the date-order toggle's wiring (LIA-648)
		"log-filter-kind", // the filter inputs (the log module reads them)
		"log-filter-since",
	} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the log-page control %q", marker)
		}
	}
	// Esc closes the topmost view: the log view sits below the
	// overlay/rollups/overview and above the feed in the Esc chain.
	if !strings.Contains(client, `else if (!$("log-page").hidden)`) {
		t.Error("page client does not give Esc to the log page")
	}
}

// TestBoardPageUIPolish pins LIA-436 (UI polish round 2, from a
// live-browser review): the faint token clears the contrast floor,
// every scroll surface is themed — including the columns area's own
// horizontal overflow, whose unstyled native bar read light against
// the dark theme, the card title stands out from its metadata, the
// priority reads hot by urgency, and an empty column says so.
func TestBoardPageUIPolish(t *testing.T) {
	shell, js := readPage(t)

	for _, marker := range []string{
		"--faint: #7d8a9c",                                       // the raised token (AA on the panel background)
		"main#cols::-webkit-scrollbar",                           // the columns area's own (horizontal) bar
		"scrollbar-color: rgba(255, 255, 255, 0.18) transparent", // the themed bar (Firefox + webkit)
		".card .k .prio",                                         // the priority ramp hook
		".card .k .p1",                                           // p1 reads the error accent
		"color: var(--ink); font-weight: 600;",                   // the card title stands out
	} {
		if !strings.Contains(shell, marker) {
			t.Errorf("page shell is missing the UI-polish marker %q", marker)
		}
	}

	client := strings.Join(js, "\n")
	for _, marker := range []string{
		`"prio p"`,                               // the priority span's class (the ramp hook)
		`EMPTY_HINT[st.role] || "empty"`,         // the empty-column hint (the .empty idiom, the non-lensed branch — LIA-893's contextual messages)
		`"none in " + windowLabel(BOARD_WINDOW)`, // the lensed empty state names its window (LIA-649)
	} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the UI-polish marker %q", marker)
		}
	}
}

// TestBoardPageNoCookie — the session remember (LIA-401) stores the
// server-side session in localStorage, but the cookie ban is unchanged
// and pinned by name: the page introduces no cookie. The server
// session rides the Authorization header (the page's existing wire),
// never Set-Cookie, so neither the shell nor the shipped client may
// reference document.cookie or handle Set-Cookie.
func TestBoardPageNoCookie(t *testing.T) {
	shell, js := readPage(t)
	client := strings.Join(js, "\n")
	for _, p := range []string{"document.cookie", "Set-Cookie", "set-cookie"} {
		if strings.Contains(shell, p) {
			t.Errorf("page shell references %q — the page introduces no cookie", p)
		}
		if strings.Contains(client, p) {
			t.Errorf("web/dist references %q — the page introduces no cookie", p)
		}
	}
}

// TestBoardPageContract pins the page's network contract over the
// EMITTED client (the bytes the browser runs): one reference to the
// platform fetch, no other network primitive, no storage, PUT/DELETE
// only as quoted method strings (the admin section, M13, LIA-373), and
// every /api/v1/ route literal on the allowlist (the board's GET routes
// + the M12 write surface + the admin routes), all present.
func TestBoardPageContract(t *testing.T) {
	_, js := readPage(t)

	allowed := make(map[string]bool, len(boardPageRoutes))
	for _, r := range boardPageRoutes {
		allowed[r] = true
	}
	seen := map[string]bool{}
	fetchRefs := 0
	reDel := regexp.MustCompile(`\bDELETE\b`)
	rePut := regexp.MustCompile(`\bPUT\b`)
	for i, src := range js {
		// 1. No other network primitive (a websocket, beacon or dynamic
		//    import would be a second channel this test cannot see).
		for _, p := range []string{"XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon", "new Worker", "import("} {
			if strings.Contains(src, p) {
				t.Fatalf("web/dist file %d uses the network primitive %q — only the client's single fetcher is allowed", i, p)
			}
		}
		// 2. The platform fetch is referenced exactly ONCE in the whole
		//    dist: the client's default fetcher. A second reference is a
		//    second channel to the network.
		fetchRefs += strings.Count(src, "globalThis.fetch")
		// 3. The write-verb pin (M13, LIA-373): the admin section
		//    extends the page's verbs with PUT (the workflow editor)
		//    and DELETE (the token and account revokes). Each may
		//    appear ONLY as a quoted method-string literal — the
		//    character before the match and after it must be quotes
		//    (', ", `). Any other occurrence (an identifier, prose, a
		//    bare word) is a contract violation.
		if v := unquotedVerb(rePut, src); v != "" {
			t.Fatalf("web/dist file %d references a PUT verb outside a quoted method string (%q)", i, v)
		}
		if v := unquotedVerb(reDel, src); v != "" {
			t.Fatalf("web/dist file %d references a DELETE verb outside a quoted method string (%q)", i, v)
		}
		// 4. Every /api/v1/ route literal is on the allowlist. A route
		//    assembled by concatenation or interpolation would surface as
		//    a fragment that fails here, and a full route cannot be built
		//    from fragments this parser does not see.
		for _, lit := range jsStringLiterals(src) {
			if !strings.HasPrefix(lit, "/api/v1/") {
				continue
			}
			if !allowed[lit] {
				t.Fatalf("web/dist file %d reaches the route %q — it is not on the allowlist (the page calls the board's GET routes and the M12 write surface only)", i, lit)
			}
			seen[lit] = true
		}
	}
	if fetchRefs != 1 {
		t.Fatalf("the dist references the platform fetch %d times, want exactly 1 (the client's default fetcher)", fetchRefs)
	}
	// 5. Every allowlisted route is present: the check above cannot pass
	//    vacuously if a route constant is renamed or dropped.
	for _, r := range boardPageRoutes {
		if !seen[r] {
			t.Fatalf("allowlisted route %q missing from the client — the page lost a data call (or a constant was renamed)", r)
		}
	}
}

// unquotedVerb scans src for the verb (the method-name regex) and
// returns the first occurrence that is NOT a quoted method-string
// literal — the character immediately before the match and the
// character immediately after it must be quotes (', ", `). An empty
// result means the verb is absent or every occurrence is a quoted
// literal. The admin section (M13, LIA-373) sends "PUT" (the workflow
// editor) and "DELETE" (the token and account revokes) exactly that
// way; anything else is a contract violation.
func unquotedVerb(re *regexp.Regexp, src string) string {
	for _, m := range re.FindAllStringIndex(src, -1) {
		before, after := byte(0), byte(0)
		if m[0] > 0 {
			before = src[m[0]-1]
		}
		if m[1] < len(src) {
			after = src[m[1]]
		}
		if !(isQuote(before) && isQuote(after)) {
			return src[m[0]:m[1]]
		}
	}
	return ""
}

func isQuote(c byte) bool { return c == '\'' || c == '"' || c == '`' }

// jsStringLiterals returns every string literal in the script —
// single-quoted, double-quoted and backtick (the template form is
// pinned too: a literal built by interpolation carries the ${...} text
// as part of the literal, so it cannot pass the allowlist either).
// Escapes are honored; a single- or double-quoted literal never spans a
// line, a backtick one may.
func jsStringLiterals(src string) []string {
	var out []string
	for i := 0; i < len(src); i++ {
		q := src[i]
		if q != '\'' && q != '"' && q != '`' {
			continue
		}
		var b strings.Builder
		j := i + 1
		closed := false
		for j < len(src) {
			c := src[j]
			switch {
			case c == '\\':
				if j+1 < len(src) {
					b.WriteByte(src[j+1])
					j += 2
					continue
				}
				closed = true
			case c == q:
				closed = true
			case c == '\n' && q != '`':
				closed = true
			default:
				b.WriteByte(c)
			}
			if closed {
				break
			}
			j++
		}
		if closed && j < len(src) && src[j] == q {
			out = append(out, b.String())
			i = j
		}
	}
	return out
}

// TestBoardPageAdminOpsControls pins the M13 LIA-392 admin ops over the
// EMITTED client: the account delete sits behind a type-the-name
// confirm, the board delete is the operator-class-only control beside
// the board selector (the typed board key plus the explicit force
// flag), and the task delete is offered on every row behind a
// typed-task-key confirm. The engine's D5 gates are the referee — a
// live board or a task with history comes back as the canonical
// CONFLICT envelope, rendered verbatim by describeError (the "verbatim"
// refusal law the pins above carry).
func TestBoardPageAdminOpsControls(t *testing.T) {
	_, js := readPage(t)
	client := strings.Join(js, "\n")

	for _, marker := range []string{
		// the account delete's confirm language (the destructive verb).
		"type the account name to confirm",
		// the board delete: the typed key confirm + the explicit force
		// flag (the engine's CONFLICT is the referee on a live board).
		"type the board key to confirm",
		"force — delete despite live non-terminal work",
		"delete board",
		// the task delete: offered on every row, typed-key confirm.
		"type the task key to confirm",
		"delete task",
	} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the admin-ops marker %q", marker)
		}
	}

	// The controls reach the allowlisted engine routes (the D5 delete
	// surface + the mode-B account surface).
	for _, route := range []string{
		"/api/v1/boards/{key}",
		"/api/v1/boards/{key}/tasks/{taskkey}",
		"/api/v1/accounts",
	} {
		if !strings.Contains(client, route) {
			t.Errorf("page client is missing the admin-ops route %q", route)
		}
	}
}

// TestBoardPageNewTaskForm pins LIA-396: the full-field create form
// stacks its fields vertically. It is created with the "newtask" class
// (which the shell CSS turns into a column), and the shell defines that
// rule — the .composer row shape ran the ten fields past the 720px
// overlay panel, so the form extended outside the modal. The detail
// comment composer keeps the row shape: it is still created with the
// bare "composer" class, which must stay the count of 1 for bare forms.
func TestBoardPageNewTaskForm(t *testing.T) {
	shell, js := readPage(t)
	client := strings.Join(js, "\n")

	// The create form takes the column class alongside the composer's
	// field styling.
	if !strings.Contains(client, `"composer newtask"`) {
		t.Errorf("page client does not create the new task form with the vertical 'newtask' class")
	}
	if n := strings.Count(client, `"composer"`); n != 1 {
		t.Errorf("page client creates %d bare 'composer' forms, want 1 (the detail comment composer only)", n)
	}
	// The shell defines the column rule for the class.
	if !strings.Contains(shell, ".composer.newtask { flex-direction: column; }") {
		t.Errorf("board.html does not define the .composer.newtask column rule")
	}
	// LIA-897: the phone shape keeps every field's label above its
	// input (the moverow's side-by-side label crowds a 390px panel);
	// the actions row (.btnrow) is the exception — its buttons stay
	// side by side.
	if !strings.Contains(shell, ".composer.newtask .moverow:not(.btnrow)") {
		t.Errorf("board.html does not define the mobile label-above-input rule for the create form")
	}
}

// TestBoardPageBackdropClose pins LIA-397: a click that lands on the
// overlay backdrop — outside the .panel — closes the modal, alongside
// the close button and Esc. The pin is the backdrop identity check in
// the emitted client: a click inside the panel has the panel or one of
// its descendants as target, so only the overlay itself closes.
func TestBoardPageBackdropClose(t *testing.T) {
	_, js := readPage(t)
	client := strings.Join(js, "\n")

	if !strings.Contains(client, `if (e.target === $("overlay"))`) {
		t.Error("page client does not close the overlay on a backdrop click (the target===overlay check is missing)")
	}
}

// TestBoardPageFeedTailSeed pins LIA-398: the feed seeds with the TAIL
// of the board's event log (the last MAX_FEED events), not the head —
// the old since=0 snapshot returned the oldest <=200 events while the
// cursor jumped to the global last_seq, so the window showed 17-day-old
// events and everything in between was never rendered.
func TestBoardPageFeedTailSeed(t *testing.T) {
	_, js := readPage(t)
	client := strings.Join(js, "\n")

	if !strings.Contains(client, "events({ board: b, tail: MAX_FEED, timeout: 0 })") {
		t.Error("page client does not seed the feed with the log's tail (the tail: MAX_FEED seed is missing)")
	}
}

// TestBoardPageAskStrip pins LIA-646: the ask box lives in the board
// view itself — the strip above the columns + panel row — not in the
// aside, so hiding the panel cannot hide the board's only
// natural-language query. The pin is the structural order in the
// shell: ask-wrap precedes board-main, board-main precedes the aside,
// and the strip carries its own styling (it inherits nothing from the
// aside anymore).
func TestBoardPageAskStrip(t *testing.T) {
	shell, _ := readPage(t)
	iAsk := strings.Index(shell, `id="ask-wrap"`)
	iMain := strings.Index(shell, `id="board-main"`)
	iAside := strings.Index(shell, `<aside hidden>`)
	if iAsk < 0 || iMain < 0 || iAside < 0 {
		t.Fatalf("shell missing the ask-strip structure (ask-wrap %d, board-main %d, aside %d)", iAsk, iMain, iAside)
	}
	if !(iAsk < iMain && iMain < iAside) {
		t.Error("the ask strip must sit above the board-main row: ask-wrap before board-main before the aside")
	}
	if !strings.Contains(shell, "#ask-wrap {") {
		t.Error("board.html does not style the ask strip (it no longer inherits the aside's rules)")
	}
}

// TestBoardPagePWA pins LIA-949: the emitted page links the manifest,
// carries the theme-color matching --bg, and the /pwa/ face serves the
// manifest (as application/manifest+json, valid JSON naming the icons)
// and the two PNGs; an unknown name is the canonical 404 envelope.
func TestBoardPagePWA(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		`<link rel="manifest" href="/pwa/manifest.webmanifest">`,
		`<meta name="theme-color" content="#05070d">`,
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the PWA head tag %q", want)
		}
	}

	e := newItEnv(t)

	res, err := http.Get(e.ts.URL + "/pwa/manifest.webmanifest")
	if err != nil {
		t.Fatalf("GET /pwa/manifest.webmanifest: %v", err)
	}
	body := readAll(t, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /pwa/manifest.webmanifest: status = %d, want 200 (the manifest is public: name, theme color, icon paths)", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Fatalf("GET /pwa/manifest.webmanifest: Content-Type = %q, want application/manifest+json", ct)
	}
	var m struct {
		Name       string `json:"name"`
		ThemeColor string `json:"theme_color"`
		Icons      []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
		} `json:"icons"`
	}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("GET /pwa/manifest.webmanifest: body is not valid JSON: %v", err)
	}
	if m.Name == "" || m.ThemeColor != "#05070d" || len(m.Icons) < 2 {
		t.Fatalf("GET /pwa/manifest.webmanifest: manifest = %+v, want a name, theme_color #05070d, and >=2 icons", m)
	}

	for _, icon := range []string{"icon-192.png", "icon-512.png"} {
		res2, err := http.Get(e.ts.URL + "/pwa/" + icon)
		if err != nil {
			t.Fatalf("GET /pwa/%s: %v", icon, err)
		}
		head := readAll(t, io.LimitReader(res2.Body, 8))
		res2.Body.Close()
		if res2.StatusCode != http.StatusOK {
			t.Fatalf("GET /pwa/%s: status = %d, want 200", icon, res2.StatusCode)
		}
		if ct := res2.Header.Get("Content-Type"); ct != "image/png" {
			t.Fatalf("GET /pwa/%s: Content-Type = %q, want image/png", icon, ct)
		}
		if len(head) < 8 || head[:4] != "\x89PNG" {
			t.Fatalf("GET /pwa/%s: body does not start with the PNG magic", icon)
		}
	}

	res3, err := http.Get(e.ts.URL + "/pwa/no-such-file.png")
	if err != nil {
		t.Fatalf("GET /pwa/no-such-file.png: %v", err)
	}
	envBody := readAll(t, res3.Body)
	res3.Body.Close()
	if res3.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /pwa/no-such-file.png: status = %d, want 404", res3.StatusCode)
	}
	var env struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal([]byte(envBody), &env); err != nil || env.Error.Code != "NOT_FOUND" {
		t.Fatalf("GET /pwa/no-such-file.png: body = %q, want the canonical NOT_FOUND envelope", envBody)
	}
}

// TestBoardPageTapFloor pins LIA-951: below 640px every interactive
// nav/filter control — header buttons, selects, search, the active-only
// label, the view chips, the board selector, the token switch, and the
// column tabs — clears a 44px tap floor. The desktop 26px control
// height stays (TestBoardPage's pin).
func TestBoardPageTapFloor(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		".nav-item, #nav select, #nav-foot .btn { min-height: 44px; }",
		"padding: 0 8px; min-height: 44px;",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the 44px tap-floor rule %q", want)
		}
	}
	if strings.Contains(shell, "min-height: 34px") {
		t.Error("board.html still carries a 34px tap floor — LIA-951 raised it to 44px")
	}
}

// TestBoardPageSignInWrap pins LIA-948: on a narrow phone the sign-in
// form wraps and the token input flexes, so the show and sign in
// buttons are never pushed off the right edge (the fixed 260px input
// overflowed a 390px viewport). Desktop rules are untouched — the
// override lives in the 480px media block.
func TestBoardPageSignInWrap(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		"#token-wrap form { flex-wrap: wrap; }",
		"#token-wrap input { flex: 1 1 160px; width: auto; min-width: 0; }",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the sign-in wrap rule %q", want)
		}
	}
}

// TestBoardPageEmptyColsCompact pins LIA-954: an empty column shrinks
// to its header + hint on desktop (align-self: flex-start under :has),
// and the phone's one-column view keeps the full height (the 640px
// block restores align-self: stretch). The drag law is untouched —
// the column element stays the drop target.
func TestBoardPageEmptyColsCompact(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		"main#cols .col:has(> .col-cards > .empty:only-child) { align-self: flex-start; }",
		"main#cols .col:has(> .col-cards > .empty:only-child) { align-self: stretch; }",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the compact-empty-column rule %q", want)
		}
	}
}

// TestBoardPageMobileTables pins LIA-646: below 480px the fixed-width
// tables drop their least-critical columns — the log's kind + detail,
// the overview's assignee — and their min-widths, so the essential
// columns fit a phone without a horizontal scroller. Since LIA-924 the
// overview's rows are flex: the assignee drop is a class hide and no
// min-width reset is needed (a flex row shrinks its title to fit).
func TestBoardPageMobileTables(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		"@media (max-width: 480px)",
		"#log-page .log-table { min-width: 0; }",
		"#log-page .log-table td:nth-child(3)",
		"#log-page .log-table td:nth-child(6)",
		"#overview-page .ov-trow .ov-c-assignee { display: none; }",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the mobile table rule %q", want)
		}
	}
}

// TestBoardPageTickerScroll pins LIA-955: the ticker scrolls on overflow
// instead of clipping mid-word — overflow-x auto with the scrollbar hidden
// (both engines), the LIA-891 right-edge fade mask kept as the affordance,
// and the old clipping rule gone. The data path and the poll are untouched.
func TestBoardPageTickerScroll(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		"overflow-x: auto; overflow-y: hidden; scrollbar-width: none;",
		"#ticker::-webkit-scrollbar { display: none; }",
		"mask-image: linear-gradient(to right, #000 calc(100% - 28px), transparent);",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the ticker scroll/fade rule %q", want)
		}
	}
	if strings.Contains(shell, "align-items: center; overflow: hidden;") {
		t.Error("board.html #ticker still clips with overflow: hidden — LIA-955 made it scroll")
	}
}

// TestBoardPageOverviewGutter pins LIA-924: the overview's task rows
// are flex — one row, one container (the feed's pattern) — so the title
// track packs to its text and a trailing spacer absorbs the panel's
// slack; status and assignee sit beside the title text, not across an
// empty gutter. The fixed tracks keep their LIA-895 border-box widths
// (the cells' padding included, exactly as the fixed-layout columns
// had), the cells keep the ellipsis+tooltip law (LIA-565), and the old
// table rules are gone — the migration is complete.
func TestBoardPageOverviewGutter(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		// the rows and the header are flex containers
		"#overview-page .ov-thead,\n  #overview-page .ov-trow { display: flex;",
		// the title track packs to its text, bounded (shrinks before it
		// overflows — the ellipsis+tooltip law needs the bound)
		"#overview-page .ov-c-title { flex: 0 1 auto; min-width: 0; }",
		// the trailing spacer absorbs the slack
		"#overview-page .ov-spacer { flex: 1 1 0; min-width: 0; }",
		// the fixed tracks: the LIA-895 floor, border-box (padding inside)
		"#overview-page .ov-c-board { flex: 0 0 124px; }",
		"#overview-page .ov-c-key { flex: 0 0 70px; }",
		"#overview-page .ov-c-status { flex: 0 0 100px; }",
		"#overview-page .ov-c-assignee { flex: 0 0 105px; }",
		// every cell ellipsizes, the full text rides the tooltip
		"text-overflow: ellipsis;",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the LIA-924 gutter rule %q", want)
		}
	}
	// The table era is over: no ov-table rule may survive the migration.
	if strings.Contains(shell, ".ov-table") {
		t.Error("board.html still carries an .ov-table rule — LIA-924 migrated the overview to flex rows")
	}
}

// TestBoardPageMobileColTabs pins LIA-889: on a phone (<=640px) the
// board reads one column at a time — the status tab bar (the dot, the
// label, the count per column) is the column navigation, the active
// column takes the full width, and the rest leave the strip. The bar
// is a mobile face: the base rule hides it (the desktop strip is the
// navigation, untouched), the media block shows it.
func TestBoardPageMobileColTabs(t *testing.T) {
	shell, _ := readPage(t)

	// The bar's place in the shell: inside the board view, above the
	// columns row — the ask strip, the tab bar, the columns + panel.
	iAsk := strings.Index(shell, `id="ask-wrap"`)
	iTabs := strings.Index(shell, `id="col-tabs"`)
	iMain := strings.Index(shell, `id="board-main"`)
	if iAsk < 0 || iTabs < 0 || iMain < 0 {
		t.Fatalf("shell missing the tab-bar structure (ask-wrap %d, col-tabs %d, board-main %d)", iAsk, iTabs, iMain)
	}
	if !(iAsk < iTabs && iTabs < iMain) {
		t.Error("the tab bar must sit in the board view above the columns: ask-wrap before col-tabs before board-main")
	}

	// The base hides the bar: at any width the desktop strip is the
	// navigation, and an empty bar (no board loaded) hides itself.
	for _, want := range []string{
		"#col-tabs { display: none; }",
		"#col-tabs:empty { display: none; }",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the tab-bar rule %q", want)
		}
	}

	// The media block shows the bar, hides the non-active columns, and
	// gives the active column the full width — the one-column law.
	for _, want := range []string{
		"#col-tabs { display: flex;",
		"main#cols .col:not(.on) { display: none; }",
		"main#cols .col.on { flex: 0 0 100%;",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the mobile tab rule %q", want)
		}
	}

	// The desktop strip is the law the media block leaves untouched.
	for _, want := range []string{
		"flex: 1 1 180px; min-width: 180px; max-width: 240px;",
		"main#cols { flex: 1; min-width: 0; overflow-x: auto;",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the desktop strip rule %q", want)
		}
	}
}

// TestBoardPageFocusRing pins LIA-647: the page's single
// :focus-visible treatment covers the focusable rows — LIA-645 made
// the cards and the feed/log/timeline/attention/overview rows
// focusable (role="button"), and the violet ring must be the ONE focus
// indicator on the page, not the browser's default outline on the
// rows.
func TestBoardPageFocusRing(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		`div[role="button"]:focus-visible`,
		`tr[role="button"]:focus-visible`,
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("the :focus-visible rule does not cover %s", want)
		}
	}
}

// TestBoardPageFeedNewChip pins LIA-647: the feed's "n new" arrival
// chip exists — pinned to the feed panel (position: absolute, a
// sibling of #feed so it does not scroll with the content), starting
// hidden (no arrivals to report).
func TestBoardPageFeedNewChip(t *testing.T) {
	shell, _ := readPage(t)
	if !strings.Contains(shell, `id="feed-new"`) {
		t.Fatal("the feed panel is missing the 'n new' arrival chip")
	}
	if !strings.Contains(shell, "#feed-page #feed-new { position: absolute;") {
		t.Error("the chip must pin to the panel (position: absolute) — it must not scroll with the feed's content")
	}
	if !strings.Contains(shell, `id="feed-new" class="btn" type="button" hidden`) {
		t.Error("the chip starts hidden (no arrivals to report)")
	}
}

// TestBoardPageWindowSegment pins LIA-899: the done-window buttons and
// their scope label sit in one bordered segmented container — the group
// reads as ONE control. The shell defines the segment rules (the
// container stretches, the label and the segments divide on hairlines,
// the selected segment takes weight), and the client still renders the
// scope label inside the container.
func TestBoardPageWindowSegment(t *testing.T) {
	shell, js := readPage(t)
	if !strings.Contains(shell, "header #board-window { display: flex; align-items: stretch;") {
		t.Error("board.html does not define the segmented board-window container (LIA-899)")
	}
	if !strings.Contains(shell, "header #board-window .btn.on { font-weight: 600; }") {
		t.Error("the selected segment does not carry the unambiguous weight mark (LIA-899)")
	}
	client := strings.Join(js, "\n")
	if !strings.Contains(client, `"done:"`) {
		t.Error("the board window lost its scope label (LIA-899: the label rides inside the segment)")
	}
}

// TestBoardPageActiveOnlyDefault pins LIA-907: the board opens on the
// live columns — the active-only filter starts checked. The shell's
// checkbox carries the checked attribute (the state and the control
// agree before a byte of client JS runs), and the client seeds
// state.activeOnly true (the rendered columns and the checkbox agree
// on every render). Unchecking still reveals the end columns — that
// is the change handler, untouched.
func TestBoardPageActiveOnlyDefault(t *testing.T) {
	shell, js := readPage(t)
	if !strings.Contains(shell, `<input id="active-only" type="checkbox" checked>`) {
		t.Error("the active-only checkbox does not start checked (LIA-907: the board opens on the live columns)")
	}
	client := strings.Join(js, "\n")
	if !strings.Contains(client, "activeOnly: true") {
		t.Error("the page client does not seed state.activeOnly true (LIA-907)")
	}
	if !strings.Contains(client, "box.checked = state.activeOnly") {
		t.Error("initActiveOnly does not sync the checkbox with the state (LIA-907: the two must agree on every render)")
	}
}

// TestBoardPageNavSelected pins LIA-900: the nav's selected state is a
// filled tint plus a left-bar indicator — not the outlined box the
// shared .on border draws. The tint rides the shared .btn.on rule (the
// LIA-536 button-system marker stays); the override drops the outline
// for the indicator.
func TestBoardPageNavSelected(t *testing.T) {
	shell, _ := readPage(t)
	if !strings.Contains(shell, ".nav-item.on { border-color: transparent; box-shadow: inset 3px 0 0 var(--violet); }") {
		t.Error("the nav's selected state is not the tint + indicator override (LIA-900)")
	}
}

// The pair card's block is the CLI's pair output template rendered with
// the card's placeholders — the ONE source (internal/pairing) both
// surfaces render from (M13, LIA-212; the LIA-52 installed-copy-drift
// law). The page mints nothing: placeholders, plus the operator's
// one-liner; the copy button copies the static text only.
func TestBoardPagePairCard(t *testing.T) {
	src, err := os.ReadFile("board.html")
	if err != nil {
		t.Fatalf("read board.html: %v", err)
	}

	// The panel: the heading, the operator's one-liner, the copy button,
	// and the collapse toggle. LIA-542: the card fold — the heading
	// row's toggle and the body, hidden by default.
	for _, want := range []string{"pair your agent", "liaisely pair [agent]", "id=\"pair-copy\"", "id=\"pair-toggle\"", "id=\"pair-fold\"", "id=\"pair-body\" hidden"} {
		if !strings.Contains(string(src), want) {
			t.Fatalf("pair card missing %q", want)
		}
	}

	// The block text == the shared source, byte for byte. The block starts
	// collapsed (LIA-310): the hidden attribute is the default state, and
	// #pair-toggle flips it.
	start := strings.Index(string(src), `<pre id="pair-block" hidden>`)
	if start < 0 {
		t.Fatal("pair card has no block")
	}
	start += len(`<pre id="pair-block" hidden>`)
	end := strings.Index(string(src[start:]), "</pre>")
	if end < 0 {
		t.Fatal("pair card block is not closed")
	}
	block := string(src[start : start+end])
	want := pairing.Prompt(pairing.Out{
		Mode:  "remote",
		Agent: "[agent]",
		Board: "[board]",
		URL:   "[board URL]",
		Token: "[paste the token from: liaisely pair [agent]]",
	})
	if block != strings.TrimSuffix(want, "\n") {
		t.Fatalf("pair block drifted from the shared source.\n--- page ---\n%s\n--- source ---\n%s", block, want)
	}
}

// TestBoardPageCommentCards pins LIA-880: the comment thread reads as
// cards — the head-row class and the mention badge in the emitted
// client, the card CSS in the shell — and the nested 220px scroller is
// gone (the overlay panel is the scroller, LIA-865).
func TestBoardPageCommentCards(t *testing.T) {
	shell, js := readPage(t)
	if !strings.Contains(shell, ".cmthead") {
		t.Error("page shell is missing the comment-card head rule (.cmthead)")
	}
	if strings.Contains(shell, "max-height: 220px") {
		t.Error("the comments section still nests a 220px scroller — the panel is the scroller (LIA-865)")
	}
	client := strings.Join(js, "\n")
	for _, marker := range []string{`"cmthead"`, `"cmtat"`} {
		if !strings.Contains(client, marker) {
			t.Errorf("page client is missing the comment-card marker %s", marker)
		}
	}
}

// TestBoardPageCmdKPalette pins LIA-956: the command palette's chrome —
// filter field, row list, rows, highlight, key badge — is styled in the
// page. The overlay carries the rest of the law (Esc closes it, the
// focus trap applies); the palette itself is pinned on the emitted
// dist (web/tests/palette.test.ts).
func TestBoardPageCmdKPalette(t *testing.T) {
	shell, _ := readPage(t)
	for _, want := range []string{
		"#overlay-body .pal-filter {",
		"#overlay-body .pal-list { max-height: 50vh; overflow-y: auto; }",
		"#overlay-body .pal-row.on { background: var(--line); }",
		"#overlay-body .pal-key { color: var(--faint); font-size: 11px; }",
	} {
		if !strings.Contains(shell, want) {
			t.Errorf("board.html missing the palette rule %q", want)
		}
	}
}

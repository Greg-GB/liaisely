// SPDX-License-Identifier: AGPL-3.0-only

// accounts.go — the account (owner/operator) routes (M12 #3, LIA-153,
// docs/product-direction.md §5): the mode B principal surface.
//
// Routes (admin surface, like the token routes — requireAdminToken:
// the shared token or a locked operator-kind token (LIA-400: the
// LIA-282 human authority manages credentials), the local tokenless
// surface; a locked agent- or account-kind token is refused, one
// principal's credential must not mint another's):
//
//	POST   /api/v1/accounts                  create (the token is returned ONCE)
//	GET    /api/v1/accounts                  list the account state
//	DELETE /api/v1/accounts/{name}/token     revoke the account's token
//	DELETE /api/v1/accounts/{name}           delete (refused while it owns boards)
//
// An account then acts on the wire through its own token (the auth
// chokepoint, internal/api/auth.go): it creates boards it owns, and it
// manages the agent tokens of the boards it owns (internal/api/tokens.go
// per-board ACL).
package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// createAccount — POST /api/v1/accounts {name} → 201 {name, token,
// created_at}. The token is printed exactly once: only its hash is
// stored. Same WriteTx as the audit row (the LIA-163 precedent).
func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminToken(w, r) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	name := body.Name
	if name == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "account create requires a name"))
		return
	}
	token, err := store.MintToken()
	if err != nil {
		s.writeError(w, model.Internalf("mint token: %v", err))
		return
	}
	actor := ctxAgent(r.Context())
	var info store.AccountInfo
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		info, err = store.CreateAccount(r.Context(), tx, name, token, time.Now())
		if err != nil {
			return err
		}
		_, err = store.AppendAuditTx(r.Context(), tx, string(model.EventAccountCreated), actor,
			fmt.Sprintf(`{"name":%q}`, name), time.Now())
		return err
	}); err != nil {
		s.writeError(w, model.Internalf("create account: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, model.AccountResult{
		Name: info.Name, Token: token, CreatedAt: info.CreatedAt,
	})
}

// listAccounts — GET /api/v1/accounts → {items:[Account...]}. The raw
// token never appears: only the token state and the owned boards.
func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminToken(w, r) {
		return
	}
	rows, err := store.ListAccounts(r.Context(), s.db)
	if err != nil {
		s.writeError(w, model.Internalf("list accounts: %v", err))
		return
	}
	items := make([]model.Account, 0, len(rows))
	for _, row := range rows {
		items = append(items, model.Account{
			Name: row.Name, HasToken: row.HasToken, IssuedAt: row.IssuedAt,
			CreatedAt: row.CreatedAt, Boards: row.Boards,
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Items []model.Account `json:"items"`
	}{items})
}

// revokeAccountToken — DELETE /api/v1/accounts/{name}/token → 204.
// NOT_FOUND when the account was never registered. Same WriteTx as the
// audit row.
func (s *Server) revokeAccountToken(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminToken(w, r) {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "account token revoke requires a name"))
		return
	}
	actor := ctxAgent(r.Context())
	var revoked bool
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		revoked, err = store.RevokeAccountToken(r.Context(), tx, name)
		if err != nil || !revoked {
			return err
		}
		_, err = store.AppendAuditTx(r.Context(), tx, string(model.EventAccountTokenRevoked), actor,
			fmt.Sprintf(`{"name":%q}`, name), time.Now())
		return err
	}); err != nil {
		s.writeError(w, model.Internalf("revoke account token: %v", err))
		return
	}
	if !revoked {
		s.writeError(w, model.New(model.CodeNotFound, "no such account: "+name))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteAccount — DELETE /api/v1/accounts/{name} → 204. CONFLICT while
// the account owns boards (ownership is security state: the refusal
// names the boards). NOT_FOUND when the account was never registered.
func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminToken(w, r) {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "account delete requires a name"))
		return
	}
	// Pre-checks before any write: the delete is a no-op on a missing
	// row (the store surface has no row-existence return), so the miss
	// and the ownership refusal are decided up front.
	var exists int
	if err := s.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM accounts WHERE name = ?`, name).Scan(&exists); err != nil {
		s.writeError(w, model.Internalf("account check: %v", err))
		return
	}
	if exists == 0 {
		s.writeError(w, model.New(model.CodeNotFound, "no such account: "+name))
		return
	}
	var owned []string
	if rows, err := s.db.QueryContext(r.Context(),
		`SELECT board FROM board_members WHERE member = ? AND role = 'owner' ORDER BY board`, name); err == nil {
		defer rows.Close()
		for rows.Next() {
			var b string
			if err := rows.Scan(&b); err == nil {
				owned = append(owned, b)
			}
		}
	}
	if len(owned) > 0 {
		s.writeError(w, model.Conflict(fmt.Sprintf(
			"account %s owns board(s) %v: remove the ownership first", name, owned)))
		return
	}
	actor := ctxAgent(r.Context())
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		err = store.DeleteAccount(r.Context(), tx, name)
		if err != nil {
			return err
		}
		_, err = store.AppendAuditTx(r.Context(), tx, string(model.EventAccountTokenRevoked), actor,
			fmt.Sprintf(`{"name":%q,"deleted":true}`, name), time.Now())
		return err
	}); err != nil {
		s.writeError(w, model.Internalf("delete account: %v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (s *Store) migrateConversations(tx *sql.Tx) error {
	if err := execStatements(tx, `CREATE TABLE IF NOT EXISTS app_chat_conversations(
 id TEXT PRIMARY KEY,owner_id TEXT NOT NULL,title TEXT NOT NULL,model TEXT NOT NULL,
 account_id BIGINT NOT NULL DEFAULT 0,upstream_id TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 messages TEXT NOT NULL,extra TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS app_chat_owner_updated_idx ON app_chat_conversations(owner_id,updated_at DESC,id)`,
		`CREATE INDEX IF NOT EXISTS app_chat_updated_idx ON app_chat_conversations(updated_at DESC,id)`); err != nil {
		return err
	}
	var legacy []map[string]any
	if err := s.legacyDocumentTx(tx, "chat_conversations.json", &legacy); err != nil {
		return err
	}
	for i, item := range legacy {
		if item == nil || strAny(item["id"], "") == "" {
			return fmt.Errorf("missing legacy conversation ID at %d", i)
		}
		if strAny(item["owner_id"], "") == "" {
			item["owner_id"] = "admin"
		}
		if _, err := s.putConversation(context.Background(), tx, item, 0, true); err != nil {
			return fmt.Errorf("import conversation %d: %w", i, err)
		}
	}
	return nil
}

type conversationWriter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The account binding is server-only. Client edits may neither change it nor
// change the remote conversation to be deleted under an existing binding.
func (s *Store) putConversation(ctx context.Context, db conversationWriter, item map[string]any, accountID int64, importing bool) (bool, error) {
	extra := map[string]any{}
	for k, v := range item {
		switch k {
		case "id", "owner_id", "title", "model", "account_id", "upstream_account_token", "upstream_conversation_id", "created_at", "updated_at", "messages":
			continue
		}
		extra[k] = v
	}
	raw, err := json.Marshal(extra)
	if err != nil {
		return false, err
	}
	if item["messages"] == nil {
		item["messages"] = []any{}
	}
	messages, err := json.Marshal(item["messages"])
	if err != nil {
		return false, err
	}
	args := []any{strAny(item["id"], ""), strAny(item["owner_id"], ""), strAny(item["title"], ""), strAny(item["model"], ""), accountID, strAny(item["upstream_conversation_id"], ""), strAny(item["created_at"], ""), strAny(item["updated_at"], ""), string(messages), string(raw)}
	stmt := `INSERT INTO app_chat_conversations(id,owner_id,title,model,account_id,upstream_id,created_at,updated_at,messages,extra) VALUES (` + s.placeholders(len(args), 1) + `)`
	if !importing {
		stmt += ` ON CONFLICT(id) DO UPDATE SET title=excluded.title,model=COALESCE(NULLIF(excluded.model,''),app_chat_conversations.model),
 account_id=CASE WHEN excluded.account_id>0 THEN excluded.account_id ELSE app_chat_conversations.account_id END,
 upstream_id=CASE WHEN excluded.account_id>0 OR app_chat_conversations.account_id=0 THEN excluded.upstream_id ELSE app_chat_conversations.upstream_id END,
 updated_at=excluded.updated_at,messages=excluded.messages,extra=excluded.extra
 WHERE app_chat_conversations.owner_id=excluded.owner_id`
	}
	var created, upstream, model string
	err = db.QueryRowContext(ctx, stmt+" RETURNING created_at,upstream_id,model", args...).Scan(&created, &upstream, &model)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	item["created_at"], item["upstream_conversation_id"], item["model"] = created, upstream, model
	return true, nil
}

// The web client saves messages separately. Bind only its existing row, so
// finishing a stream cannot recreate a deleted conversation or persist uploads.
func (s *Store) bindConversation(ctx context.Context, owner, id, upstream, model string, accountID int64) error {
	if accountID <= 0 || upstream == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE app_chat_conversations SET account_id=`+s.bind(1)+`,upstream_id=`+s.bind(2)+`,model=`+s.bind(3)+`
 WHERE owner_id=`+s.bind(4)+` AND id=`+s.bind(5), accountID, upstream, model, owner, id)
	return err
}

func (s *Store) conversations(ctx context.Context, viewer *Identity, id string, summary bool) ([]map[string]any, error) {
	defer s.monitorDB("conversations.list", time.Now())
	columns := "id,owner_id,title,model,created_at,updated_at,upstream_id"
	if !summary {
		columns += ",messages,extra"
	}
	query := "SELECT " + columns + " FROM app_chat_conversations WHERE 1=1"
	var args []any
	if viewer.Role != "admin" {
		args = append(args, viewer.ID)
		query += " AND owner_id=" + s.bind(len(args))
	}
	if id != "" {
		args = append(args, id)
		query += " AND id=" + s.bind(len(args))
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY updated_at DESC,id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var local, owner, title, model, created, updated, upstream, messages, extra string
		dest := []any{&local, &owner, &title, &model, &created, &updated, &upstream}
		if !summary {
			dest = append(dest, &messages, &extra)
		}
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		item := map[string]any{}
		if !summary {
			if err = json.Unmarshal([]byte(extra), &item); err != nil {
				return nil, err
			}
			item["messages"] = json.RawMessage(messages)
		}
		item["id"], item["owner_id"], item["title"], item["model"] = local, owner, title, model
		item["created_at"], item["updated_at"], item["upstream_conversation_id"] = created, updated, upstream
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Server) handleChatConversations(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := s.store.conversations(r.Context(), viewer, "", r.URL.Query().Get("summary") == "true")
		if err != nil {
			writeErr(w, 500, "读取会话失败")
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case http.MethodPost:
		var item map[string]any
		if !readBody(w, r, &item) {
			return
		}
		if item == nil {
			writeErr(w, 400, "会话不能为空")
			return
		}
		if strings.TrimSpace(strAny(item["id"], "")) == "" {
			item["id"] = "conv_" + randID(8)
		}
		item["owner_id"], item["updated_at"] = viewer.ID, nowISO()
		if strAny(item["created_at"], "") == "" {
			item["created_at"] = item["updated_at"]
		}
		delete(item, "upstream_account_token")
		delete(item, "account_id")
		saved, err := s.store.putConversation(r.Context(), s.store.db, item, 0, false)
		if err != nil {
			writeErr(w, 500, "保存会话失败")
			return
		}
		if !saved {
			writeErr(w, 403, "不能覆盖其他用户的会话")
			return
		}
		writeJSON(w, 200, map[string]any{"item": item})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (s *Server) handleChatConversationID(w http.ResponseWriter, r *http.Request) {
	viewer, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/chat/conversations/")
	if id == "" {
		writeErr(w, 400, "缺少会话 ID")
		return
	}
	if r.Method == http.MethodGet {
		items, err := s.store.conversations(r.Context(), viewer, id, false)
		if err != nil {
			writeErr(w, 500, "读取会话失败")
			return
		}
		if len(items) == 0 {
			writeErr(w, 404, "会话不存在")
			return
		}
		writeJSON(w, 200, map[string]any{"item": items[0]})
		return
	}
	if r.Method != http.MethodDelete {
		writeErr(w, 405, "method not allowed")
		return
	}
	query := "DELETE FROM app_chat_conversations WHERE id=" + s.store.bind(1)
	args := []any{id}
	if viewer.Role != "admin" {
		query += " AND owner_id=" + s.store.bind(2)
		args = append(args, viewer.ID)
	}
	var upstream string
	var accountID int64
	err := s.store.db.QueryRowContext(r.Context(), query+" RETURNING upstream_id,account_id", args...).Scan(&upstream, &accountID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 500, "删除会话失败")
		return
	}
	if err == nil && upstream != "" && accountID > 0 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if account, found, e := s.store.AccountByID(accountID); e == nil && found {
				if client, e := s.newUpstreamClientForAccount(account); e == nil {
					client.DeleteConversation(ctx, upstream)
				}
			}
		}()
	}
	writeJSON(w, 200, map[string]any{"ok": err == nil})
}

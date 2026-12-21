package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

type accountPageQuery struct {
	Page       int    `json:"page"`
	Size       int    `json:"page_size"`
	Status     string `json:"status"`
	Type       string `json:"type"`
	Group      string `json:"group_id"`
	Trial      string `json:"trial"`
	Health     string `json:"health"`
	Search     string `json:"q"`
	From       *int64 `json:"from_ms"`
	Until      *int64 `json:"until_ms"`
	EmailsOnly bool   `json:"emails_only"`
	All        bool   `json:"all_statuses"`
	SkipStats  bool   `json:"skip_stats"`
	Compact    bool   `json:"compact"`
}

const accountPageOrder = `(CASE WHEN LOWER(type) IN ('pro','prolite') AND (image_quota_unknown OR quota>0 OR quota_checked_at='') THEN 0 WHEN image_quota_unknown THEN 2 ELSE 1 END),
 (CASE WHEN LOWER(type) NOT IN ('pro','prolite') AND NOT image_quota_unknown AND quota>0 THEN quota ELSE 0 END) DESC, ordinal,id`

func (s *Store) accountWhere(q accountPageQuery) (string, []any) {
	var args []any
	bind := func(v any) string { args = append(args, v); return s.bind(len(args)) }
	terms := []string{"1=1"}
	filter := func(term string) { terms = append(terms, term) }
	if q.Status != "" && q.Status != "all" {
		filter("status=" + bind(q.Status))
	} else if !q.All && q.Health != "unidentified" {
		filter("status NOT IN ('abnormal','banned')")
	}
	switch q.Health {
	case "unidentified":
		filter("COALESCE(email,'')=''")
	case "failed":
		filter("consecutive_failures>=2")
	case "refresh":
		filter("last_refresh_error<>''")
	case "rt_missing_or_invalid":
		filter(incompleteRefreshTokenSQL)
	case "rt_retry":
		filter("refresh_token_issue='retry'")
	case "unknown":
		filter("image_quota_unknown=TRUE AND LOWER(type) NOT IN ('pro','prolite')")
	}
	if q.Type != "" && q.Type != "all" {
		filter("LOWER(type)=" + bind(strings.ToLower(q.Type)))
	}
	if q.Group != "" && q.Group != "all" {
		group := q.Group
		if group == "none" {
			group = ""
		}
		filter("group_id=" + bind(group))
	}
	switch q.Trial {
	case "", "all":
	case "offer", "team-offer":
		filter("trial_state IN ('eligible','discount')")
		if q.Trial == "team-offer" {
			filter("(' ' || trial_promo_label) LIKE '% Team %'")
		}
	case "unknown":
		filter("trial_state IN ('','unknown')")
	default:
		filter("trial_state=" + bind(q.Trial))
	}
	if q.From != nil {
		filter("created_ms>=" + bind(*q.From))
	}
	if q.Until != nil {
		filter("created_ms<" + bind(*q.Until))
	}
	if text := strings.ToLower(strings.TrimSpace(q.Search)); text != "" {
		pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(text) + "%"
		var matches []string
		for _, col := range []string{"email", "user_id", "type", "source_type"} {
			matches = append(matches, "LOWER("+col+") LIKE "+bind(pattern)+" ESCAPE '!'")
		}
		matches = append(matches, "token_hash="+bind(hashKey(strings.TrimSpace(q.Search))))
		filter("(" + strings.Join(matches, " OR ") + ")")
	}
	return " WHERE " + strings.Join(terms, " AND "), args
}

func (s *Server) handleAccountQuery(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var q accountPageQuery
	if readBody(w, r, &q) {
		s.writeAccountPage(w, r, q)
	}
}

func (s *Server) handleSelectedAccounts(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	selection, ok := readAccountEmailSelection(w, r, false)
	if !ok {
		return
	}
	items, err := s.store.selectedAccounts(r.Context(), selection.Emails)
	if err != nil {
		writeErr(w, 500, "查询选中账号失败")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Store) accountEmailFilter(emails []string) (string, string) {
	filter, data := s.accountEmailPredicate(emails)
	return filter + " ORDER BY ordinal,id", data
}

func (s *Store) accountEmailPredicate(emails []string) (string, string) {
	// One bound array avoids parameter limits for large cross-page selections.
	data, _ := json.Marshal(emails)
	selection := "SELECT value FROM json_each(?)"
	if s.backend == "postgres" {
		selection = "SELECT json_array_elements_text($1::json)"
	}
	return " WHERE email IN (" + selection + ")", string(data)
}

func (s *Store) selectedAccounts(ctx context.Context, emails []string) ([]Account, error) {
	defer s.monitorDB("accounts.selected", time.Now())
	if len(emails) == 0 {
		return []Account{}, nil
	}
	filter, data := s.accountEmailFilter(emails)
	rows, err := s.db.QueryContext(ctx, "SELECT "+accountSelectColumns()+" FROM app_account_records"+filter, data)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Account{}
	now := time.Now()
	for rows.Next() {
		item, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		advanceAccountWindowStats(&item, now)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) writeAccountPage(w http.ResponseWriter, r *http.Request, q accountPageQuery) {
	if q.Status != "" && q.Status != "all" && !AccountStatus(q.Status).valid() {
		writeErr(w, http.StatusBadRequest, "invalid account status")
		return
	}
	// Sample before the page snapshot: a job finishing during the query
	// must leave the client scheduled for one final read.
	repairRunning := !q.EmailsOnly && s.accountRepairRunning()
	data, err := s.store.accountPage(r.Context(), q)
	if err != nil {
		writeErr(w, 500, "查询账号失败: "+err.Error())
		return
	}
	if repairRunning {
		data["repair_running"] = true
	}
	writeJSON(w, 200, data)
}

func (s *Store) accountPage(ctx context.Context, q accountPageQuery) (map[string]any, error) {
	defer s.monitorDB("accounts.page", time.Now())
	where, args := s.accountWhere(q)
	if q.EmailsOnly {
		rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT email FROM app_account_records"+where+" AND email<>'' ORDER BY email", args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		emails := []string{}
		for rows.Next() {
			var email string
			if err := rows.Scan(&email); err != nil {
				return nil, err
			}
			emails = append(emails, email)
		}
		return map[string]any{"emails": emails}, rows.Err()
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if s.backend == "postgres" {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var total int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM app_account_records"+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	if q.Size <= 0 {
		q.Size = 10
	}
	size := min(q.Size, 100)
	page := min(max(1, q.Page), max(1, (total+size-1)/size))
	suffix := where + " ORDER BY " + accountPageOrder + " LIMIT " + s.bind(len(args)+1) + " OFFSET " + s.bind(len(args)+2)
	codec := accountCodec
	if q.Compact {
		codec = accountListCodec
	}
	items, err := readAccountColumns(tx, codec, suffix, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for i := range items {
		advanceAccountWindowStats(&items[i], now)
		if q.Compact {
			items[i].LimitsProgress = nil
		}
	}
	result := map[string]any{"items": items, "page": page, "page_size": size, "total": total}
	if !q.SkipStats {
		if err := accountPageStats(ctx, tx, result); err != nil {
			return nil, err
		}
	}
	return result, tx.Commit()
}

// All pool summaries use the same scope, independent of pagination and filters.
// An unknown account can retain a previous quota that must not be added here.
const imageQuotaSummaryColumns = `(quota_confirmed_at<>'' AND NOT image_quota_unknown AND quota=0) AS confirmed_zero,
    ROW_NUMBER() OVER (PARTITION BY image_identity ORDER BY
	CASE WHEN status='active' THEN 0 ELSE 1 END, image_quota_unknown, quota, id) AS quota_rank,
	` + imageSharedQuotaSQL + ` OVER (PARTITION BY image_identity) AS shared_quota`

const imageQuotaSummarySource = `(SELECT status,type,group_id,` + imageQuotaSummaryColumns + ` FROM app_account_records) AS accounts`

const accountQuotaStatsSQL = `COUNT(CASE WHEN quota_rank=1 AND status='active' AND LOWER(type) NOT IN ('pro','prolite') AND shared_quota IS NULL THEN 1 END),
 COALESCE(SUM(CASE WHEN quota_rank=1 AND status='active' AND LOWER(type) NOT IN ('pro','prolite') AND shared_quota>0 THEN shared_quota ELSE 0 END),0),
 COUNT(CASE WHEN quota_rank=1 AND status='active' AND LOWER(type) IN ('pro','prolite') AND NOT confirmed_zero THEN 1 END)`

func accountPageStats(ctx context.Context, tx *sql.Tx, result map[string]any) error {
	rows, err := tx.QueryContext(ctx, `SELECT status,type,group_id,COUNT(*),
	`+accountQuotaStatsSQL+`
	FROM `+imageQuotaSummarySource+` GROUP BY status,type,group_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	stats := map[string]int{"total": 0, "active": 0, "limited": 0, "abnormal": 0, "banned": 0, "disabled": 0, "quota": 0, "pendingQuota": 0, "unlimited": 0}
	groups := map[string]int{}
	types := []string{}
	seen := map[string]bool{}
	for rows.Next() {
		var status AccountStatus
		var typ, group string
		var n, unknown, quota, unlimited int
		if err := rows.Scan(&status, &typ, &group, &n, &unknown, &quota, &unlimited); err != nil {
			return err
		}
		stats["total"] += n
		if status.valid() {
			stats[string(status)] += n
		}
		groups[group] += n
		if !seen[strings.ToLower(typ)] {
			types = append(types, typ)
			seen[strings.ToLower(typ)] = true
		}
		stats["unlimited"] += unlimited
		stats["quota"] += quota
		stats["pendingQuota"] += unknown
	}
	sort.Strings(types)
	result["summary"], result["groups"], result["types"] = stats, groups, types
	return rows.Err()
}

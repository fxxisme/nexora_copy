package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
)

func normalizeKeys(items []UserKey) []UserKey {
	out := make([]UserKey, 0, len(items))
	for _, k := range items {
		if k.ID == "" {
			k.ID = randID(6)
		}
		if k.Role == "" {
			k.Role = "user"
		}
		if k.Name == "" {
			if k.Role == "admin" {
				k.Name = "管理员密钥"
			} else {
				k.Name = "普通用户"
			}
		}
		if k.AccountTier == "" {
			k.AccountTier = "free"
		}
		if k.CreatedAt == "" {
			k.CreatedAt = nowISO()
		}
		if k.ImageDailyResetAt == "" {
			k.ImageDailyResetAt = todayKey()
		}
		if k.ImageMonthlyResetAt == "" {
			k.ImageMonthlyResetAt = monthKey()
		}
		if k.ChatDailyResetAt == "" {
			k.ChatDailyResetAt = todayKey()
		}
		if k.ChatMonthlyResetAt == "" {
			k.ChatMonthlyResetAt = monthKey()
		}
		if k.Role == "admin" {
			k.AccountTier = "premium"
			k.ImageDailyUnlimited = true
			k.ImageMonthlyUnlimited = true
			k.ImageTotalUnlimited = true
			k.ChatDailyUnlimited = true
			k.ChatMonthlyUnlimited = true
			k.ChatTotalUnlimited = true
		}
		out = append(out, k)
	}
	return out
}

func (s *Server) bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	parts := strings.SplitN(h, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		return strings.TrimSpace(parts[1])
	}
	return ""
}

func (s *Server) requireIdentity(w http.ResponseWriter, r *http.Request) (*Identity, bool) {
	token := s.bearer(r)
	if token == "" {
		writeSharedRequestError(w, r, v1InvalidKey, "密钥无效或已失效，请重新登录")
		return nil, false
	}
	if token == s.cfg.AuthKey {
		return &Identity{ID: "admin", Name: "管理员", Role: "admin", AccountTier: "premium", CanUsePaidImageAccounts: true, CanUseHighResolution: true}, true
	}
	k, err := s.store.authenticateKey(r.Context(), hashKey(token))
	if errors.Is(err, sql.ErrNoRows) {
		writeSharedRequestError(w, r, v1InvalidKey, "密钥无效或已失效，请重新登录")
		return nil, false
	}
	if err != nil {
		writeSharedRequestError(w, r, v1Unavailable, "读取用户密钥失败")
		return nil, false
	}
	prem := k.AccountTier == "premium" || k.Role == "admin"
	return &Identity{ID: k.ID, Name: k.Name, Role: k.Role, AccountTier: k.AccountTier, CanUsePaidImageAccounts: prem, CanUseHighResolution: prem}, true
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (*Identity, bool) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return nil, false
	}
	if id.Role != "admin" {
		writeErr(w, 403, "需要管理员权限才能执行这个操作")
		return nil, false
	}
	return id, true
}

func publicKey(k UserKey) map[string]any {
	prem := k.Role == "admin" || k.AccountTier == "premium"
	res := map[string]any{"id": k.ID, "name": k.Name, "role": k.Role, "enabled": k.Enabled, "created_at": k.CreatedAt, "last_used_at": k.LastUsedAt, "account_tier": func() string {
		if k.Role == "admin" {
			return "premium"
		}
		return k.AccountTier
	}(), "can_use_paid_image_accounts": prem, "can_use_high_resolution": prem, "key_visible": k.Role == "user" && k.Key != ""}
	add := func(prefix string, quota, used int, unl bool) {
		res[prefix+"_quota"] = quota
		res[prefix+"_used"] = used
		res[prefix+"_unlimited"] = unl
		if unl {
			res[prefix+"_remaining"] = nil
		} else {
			rem := quota - used
			if rem < 0 {
				rem = 0
			}
			res[prefix+"_remaining"] = rem
		}
	}
	add("image_daily", k.ImageDailyQuota, k.ImageDailyUsed, k.ImageDailyUnlimited)
	add("image_monthly", k.ImageMonthlyQuota, k.ImageMonthlyUsed, k.ImageMonthlyUnlimited)
	add("image_total", k.ImageTotalQuota, k.ImageTotalUsed, k.ImageTotalUnlimited)
	add("chat_daily", k.ChatDailyQuota, k.ChatDailyUsed, k.ChatDailyUnlimited)
	add("chat_monthly", k.ChatMonthlyQuota, k.ChatMonthlyUsed, k.ChatMonthlyUnlimited)
	add("chat_total", k.ChatTotalQuota, k.ChatTotalUsed, k.ChatTotalUnlimited)
	return res
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "version": s.version(), "role": id.Role, "subject_id": id.ID, "name": id.Name, "account_tier": id.AccountTier, "can_use_paid_image_accounts": id.CanUsePaidImageAccounts, "can_use_high_resolution": id.CanUseHighResolution})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	if id.Role == "admin" {
		payload := map[string]any{"id": id.ID, "name": id.Name, "role": "admin", "account_tier": "premium", "can_use_paid_image_accounts": true, "can_use_high_resolution": true}
		for _, k := range []string{"image_daily", "image_monthly", "image_total", "chat_daily", "chat_monthly", "chat_total"} {
			payload[k+"_quota"] = 0
			payload[k+"_used"] = 0
			payload[k+"_unlimited"] = true
			payload[k+"_remaining"] = nil
		}
		writeJSON(w, 200, map[string]any{"identity": payload})
		return
	}
	k, err := s.store.authKey(r.Context(), id.ID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "用户不存在")
		return
	}
	if err != nil {
		writeErr(w, 503, "读取用户密钥失败")
		return
	}
	resetPeriods(&k)
	writeJSON(w, 200, map[string]any{"identity": publicKey(k)})
}

func (s *Server) handleAuthUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		keys := s.store.LoadAuthKeys()
		items := []map[string]any{}
		for _, k := range keys {
			if k.Role == "user" {
				items = append(items, publicKey(k))
			}
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case http.MethodPost:
		var body map[string]any
		if !readBody(w, r, &body) {
			return
		}
		raw := strings.TrimSpace(strAny(body["key"], ""))
		if raw == "" {
			raw = "sk-" + randID(24)
		}
		role := "user"
		tier := strings.ToLower(strings.TrimSpace(strAny(body["account_tier"], "free")))
		if tier != "premium" {
			tier = "free"
		}
		k := UserKey{ID: randID(6), Name: strings.TrimSpace(strAny(body["name"], "普通用户")), Role: role, KeyHash: hashKey(raw), Key: raw, AccountTier: tier, Enabled: true, CreatedAt: nowISO(), ImageDailyQuota: intAny(body["image_daily_quota"], 0), ImageDailyUnlimited: boolAny(body["image_daily_unlimited"], true), ImageMonthlyQuota: intAny(body["image_monthly_quota"], 0), ImageMonthlyUnlimited: boolAny(body["image_monthly_unlimited"], true), ImageTotalQuota: intAny(body["image_total_quota"], 0), ImageTotalUnlimited: boolAny(body["image_total_unlimited"], false), ChatDailyQuota: intAny(body["chat_daily_quota"], 0), ChatDailyUnlimited: boolAny(body["chat_daily_unlimited"], true), ChatMonthlyQuota: intAny(body["chat_monthly_quota"], 0), ChatMonthlyUnlimited: boolAny(body["chat_monthly_unlimited"], true), ChatTotalQuota: intAny(body["chat_total_quota"], 0), ChatTotalUnlimited: boolAny(body["chat_total_unlimited"], true), ImageDailyResetAt: todayKey(), ImageMonthlyResetAt: monthKey(), ChatDailyResetAt: todayKey(), ChatMonthlyResetAt: monthKey()}
		k = normalizeKeys([]UserKey{k})[0]
		if err := s.store.createAuthKey(k); err != nil {
			writeKeyError(w, err)
			return
		}
		keys := s.store.LoadAuthKeys()
		items := []map[string]any{}
		for _, it := range keys {
			if it.Role == "user" {
				items = append(items, publicKey(it))
			}
		}
		writeJSON(w, 200, map[string]any{"item": publicKey(k), "key": raw, "items": items})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (s *Server) handleAuthUserID(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/auth/users/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if parts[0] == "" {
		writeErr(w, 404, "not found")
		return
	}
	id := parts[0]
	key, err := s.store.authKey(r.Context(), id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 503, "读取用户密钥失败")
		return
	}
	if key.Role != "user" {
		writeErr(w, 404, "这条用户密钥不存在，可能已经被删除")
		return
	}
	if len(parts) > 1 && parts[1] == "key" {
		writeJSON(w, 200, map[string]any{"key": key.Key, "key_visible": key.Key != ""})
		return
	}
	regenerate := len(parts) > 1 && parts[1] == "regenerate"
	if r.Method == http.MethodDelete && !regenerate {
		if _, err := s.store.db.ExecContext(r.Context(), "DELETE FROM app_auth_keys WHERE role='user' AND key_id="+s.store.bind(1), id); err != nil {
			writeKeyError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": s.publicUserKeys()})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var b map[string]any
	if regenerate {
		_ = json.NewDecoder(r.Body).Decode(&b)
	} else if !readBody(w, r, &b) {
		return
	}
	raw := strings.TrimSpace(strAny(b["key"], ""))
	if regenerate && raw == "" {
		raw = "sk-" + randID(24)
	}
	updated, ok, err := s.store.mutateAuthKey(id, func(k *UserKey) bool {
		if k.Role != "user" {
			return false
		}
		if raw != "" {
			k.Key = raw
			k.KeyHash = hashKey(raw)
		}
		if !regenerate {
			if v, ok := b["name"]; ok {
				k.Name = strAny(v, k.Name)
			}
			if v, ok := b["enabled"]; ok {
				k.Enabled = boolAny(v, k.Enabled)
			}
			if v, ok := b["account_tier"]; ok {
				tier := strings.ToLower(strAny(v, "free"))
				if tier != "premium" {
					tier = "free"
				}
				k.AccountTier = tier
			}
			applyQuotaUpdate(k, b)
		}
		return true
	})
	if err != nil {
		writeKeyError(w, err)
		return
	}
	if !ok {
		writeErr(w, 404, "这条用户密钥不存在，可能已经被删除")
		return
	}
	result := map[string]any{"item": publicKey(updated), "items": s.publicUserKeys()}
	if regenerate {
		result["key"] = raw
	}
	writeJSON(w, 200, result)
}

func writeKeyError(w http.ResponseWriter, err error) {
	if errors.Is(err, errDuplicateKey) {
		writeErr(w, 409, errDuplicateKey.Error())
		return
	}
	writeErr(w, 500, "保存用户密钥失败")
}

func (s *Server) publicUserKeys() []map[string]any {
	out := []map[string]any{}
	for _, k := range s.store.LoadAuthKeys() {
		if k.Role == "user" {
			out = append(out, publicKey(k))
		}
	}
	return out
}
func applyQuotaUpdate(k *UserKey, b map[string]any) {
	if v, ok := b["image_daily_quota"]; ok {
		k.ImageDailyQuota = intAny(v, k.ImageDailyQuota)
	}
	if v, ok := b["image_daily_unlimited"]; ok {
		k.ImageDailyUnlimited = boolAny(v, k.ImageDailyUnlimited)
	}
	if v, ok := b["image_monthly_quota"]; ok {
		k.ImageMonthlyQuota = intAny(v, k.ImageMonthlyQuota)
	}
	if v, ok := b["image_monthly_unlimited"]; ok {
		k.ImageMonthlyUnlimited = boolAny(v, k.ImageMonthlyUnlimited)
	}
	if v, ok := b["image_total_quota"]; ok {
		k.ImageTotalQuota = intAny(v, k.ImageTotalQuota)
	}
	if v, ok := b["image_total_unlimited"]; ok {
		k.ImageTotalUnlimited = boolAny(v, k.ImageTotalUnlimited)
	}
	if v, ok := b["chat_daily_quota"]; ok {
		k.ChatDailyQuota = intAny(v, k.ChatDailyQuota)
	}
	if v, ok := b["chat_daily_unlimited"]; ok {
		k.ChatDailyUnlimited = boolAny(v, k.ChatDailyUnlimited)
	}
	if v, ok := b["chat_monthly_quota"]; ok {
		k.ChatMonthlyQuota = intAny(v, k.ChatMonthlyQuota)
	}
	if v, ok := b["chat_monthly_unlimited"]; ok {
		k.ChatMonthlyUnlimited = boolAny(v, k.ChatMonthlyUnlimited)
	}
	if v, ok := b["chat_total_quota"]; ok {
		k.ChatTotalQuota = intAny(v, k.ChatTotalQuota)
	}
	if v, ok := b["chat_total_unlimited"]; ok {
		k.ChatTotalUnlimited = boolAny(v, k.ChatTotalUnlimited)
	}
	if boolAny(b["reset_image_daily_used"], false) {
		k.ImageDailyUsed = 0
		k.ImageDailyResetAt = todayKey()
	}
	if boolAny(b["reset_image_monthly_used"], false) {
		k.ImageMonthlyUsed = 0
		k.ImageMonthlyResetAt = monthKey()
	}
	if boolAny(b["reset_image_total_used"], false) {
		k.ImageTotalUsed = 0
	}
	if boolAny(b["reset_chat_daily_used"], false) {
		k.ChatDailyUsed = 0
		k.ChatDailyResetAt = todayKey()
	}
	if boolAny(b["reset_chat_monthly_used"], false) {
		k.ChatMonthlyUsed = 0
		k.ChatMonthlyResetAt = monthKey()
	}
	if boolAny(b["reset_chat_total_used"], false) {
		k.ChatTotalUsed = 0
	}
}

func (s *Server) consumeImage(id *Identity, n int) bool {
	if id.Role == "admin" {
		return true
	}
	return s.consumeQuota(id.ID, n, true)
}
func (s *Server) consumeChat(id *Identity, n int) bool {
	if id.Role == "admin" {
		return true
	}
	return s.consumeQuota(id.ID, n, false)
}
func (s *Server) consumeQuota(id string, n int, image bool) bool {
	if n < 1 {
		n = 1
	}
	consumed, err := s.store.mutateQuota(id, func(k *UserKey) bool {
		if !k.Enabled {
			return false
		}
		if image {
			if !imageTaskQuotaAvailable(k, n) {
				return false
			}
			updateImageTaskQuota(k, n, false)
		} else {
			resetPeriods(k)
			if !enough(k.ChatDailyQuota, k.ChatDailyUsed, k.ChatDailyUnlimited, n) || !enough(k.ChatMonthlyQuota, k.ChatMonthlyUsed, k.ChatMonthlyUnlimited, n) || !enough(k.ChatTotalQuota, k.ChatTotalUsed, k.ChatTotalUnlimited, n) {
				return false
			}
			k.ChatDailyUsed += n
			k.ChatMonthlyUsed += n
			k.ChatTotalUsed += n
		}
		return true
	})
	if err != nil {
		log.Printf("storage consume quota: %v", err)
		return false
	}
	return consumed
}
func (s *Server) refundImage(id *Identity, n int) {
	if id == nil || id.Role == "admin" || n <= 0 {
		return
	}
	s.refundQuota(id.ID, n, true)
}
func (s *Server) refundChat(id *Identity, n int) {
	if id == nil || id.Role == "admin" || n <= 0 {
		return
	}
	s.refundQuota(id.ID, n, false)
}
func (s *Server) refundQuota(id string, n int, image bool) {
	if _, err := s.store.mutateQuota(id, func(k *UserKey) bool {
		if image {
			updateImageTaskQuota(k, n, true)
		} else {
			k.ChatDailyUsed = max(0, k.ChatDailyUsed-n)
			k.ChatMonthlyUsed = max(0, k.ChatMonthlyUsed-n)
			k.ChatTotalUsed = max(0, k.ChatTotalUsed-n)
		}
		return true
	}); err != nil {
		log.Printf("storage refund quota: %v", err)
	}
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func enough(q, u int, unl bool, n int) bool { return unl || q-u >= n }
func resetPeriods(k *UserKey) {
	if k.ImageDailyResetAt != todayKey() {
		k.ImageDailyUsed = 0
		k.ImageDailyResetAt = todayKey()
	}
	if k.ChatDailyResetAt != todayKey() {
		k.ChatDailyUsed = 0
		k.ChatDailyResetAt = todayKey()
	}
	if k.ImageMonthlyResetAt != monthKey() {
		k.ImageMonthlyUsed = 0
		k.ImageMonthlyResetAt = monthKey()
	}
	if k.ChatMonthlyResetAt != monthKey() {
		k.ChatMonthlyUsed = 0
		k.ChatMonthlyResetAt = monthKey()
	}
}

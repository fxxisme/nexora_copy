package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

type registrationDeliveryPayload struct {
	RegistrationID string `json:"registrationId"`
	Email          string `json:"email"`
	Password       string `json:"password"`
	MFASecret      string `json:"mfaSecret"`
	AccessToken    string `json:"accessToken"`
	RefreshToken   string `json:"refreshToken"`
	SourceType     string `json:"sourceType"`
}

func registrationDeliveryKey(items []registrationDeliveryPayload) string {
	if len(items) == 1 {
		return items[0].RegistrationID
	}
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.RegistrationID
	}
	sort.Strings(ids)
	encoded, _ := json.Marshal(ids)
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// The sends endpoint accepts one array and commits all accounts together.
// Acknowledgement confirms persistence without upstream requests.
func (s *Server) handleRegistrationDelivery(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var raw json.RawMessage
	if !readBody(w, r, &raw) {
		return
	}
	var items []registrationDeliveryPayload
	if json.Unmarshal(raw, &items) != nil {
		writeErr(w, http.StatusBadRequest, "registration payload must be an array")
		return
	}
	if len(items) < 1 || len(items) > 100 {
		writeErr(w, http.StatusBadRequest, "registration payload must contain 1 to 100 accounts")
		return
	}
	seenIDs, seenEmails, seenTokens := map[string]bool{}, map[string]bool{}, map[string]bool{}
	records := make([]map[string]any, len(items))
	incoming := make([]Account, len(items))
	for i := range items {
		item := &items[i]
		item.RegistrationID = strings.TrimSpace(item.RegistrationID)
		item.Email = normalizeAccountEmail(item.Email)
		item.AccessToken = strings.TrimSpace(item.AccessToken)
		item.RefreshToken = strings.TrimSpace(item.RefreshToken)
		item.Password = strings.TrimSpace(item.Password)
		item.MFASecret = strings.TrimSpace(item.MFASecret)
		item.SourceType = strings.ToLower(strings.TrimSpace(item.SourceType))
		if item.SourceType == "" {
			item.SourceType = "web"
		}
		if item.RegistrationID == "" || !validAccountEmail(item.Email) || item.AccessToken == "" {
			writeErr(w, http.StatusBadRequest, "registrationId, email and accessToken are required")
			return
		}
		if item.SourceType != "web" && item.SourceType != "codex" {
			writeErr(w, http.StatusBadRequest, "sourceType must be web or codex")
			return
		}
		if seenIDs[item.RegistrationID] || seenEmails[item.Email] || seenTokens[item.AccessToken] {
			writeErr(w, http.StatusBadRequest, "duplicate registration, email or token in delivery")
			return
		}
		seenIDs[item.RegistrationID], seenEmails[item.Email], seenTokens[item.AccessToken] = true, true, true
		record := map[string]any{"email": item.Email, "registration_completed": true, "access_token": item.AccessToken, "refresh_token": item.RefreshToken, "source_type": item.SourceType, "image_quota_unknown": true}
		// Absent optional credentials preserve the receiving pool's saved values.
		if item.Password != "" {
			record["password"], record["password_status"] = item.Password, "confirmed"
		}
		if item.MFASecret != "" {
			record["mfa_secret"], record["mfa_status"] = item.MFASecret, "enabled"
		}
		records[i], incoming[i] = record, accountFromRecord(item.AccessToken, item.SourceType, record)
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" && key != registrationDeliveryKey(items) {
		writeErr(w, http.StatusBadRequest, "Idempotency-Key must match delivery accounts")
		return
	}
	type acknowledgement struct {
		RegistrationID string `json:"registrationId"`
		Email          string `json:"email"`
		Added          int    `json:"added"`
		Updated        int    `json:"updated"`
	}
	acknowledgements := make([]acknowledgement, len(items))
	saved := make([]Account, 0, len(items))
	added, updated, conflict := 0, 0, false
	if err := s.store.UpdateAccounts(func(accounts []Account) []Account {
		// Validate all identities before changing the first account. A conflict in
		// the last item must leave earlier items and management fields untouched.
		for _, item := range items {
			for _, a := range accounts {
				email := accountEmailKey(a.Email)
				if a.AccessToken == item.AccessToken && email != "" && email != item.Email {
					conflict = true
					return accounts
				}
			}
		}
		for i, item := range items {
			ack := acknowledgement{RegistrationID: item.RegistrationID, Email: item.Email}
			found := false
			for j := range accounts {
				if accountEmailKey(accounts[j].Email) == item.Email || accounts[j].AccessToken == item.AccessToken {
					mergeImportedAccount(&accounts[j], incoming[i], records[i], true)
					accounts[j].AccessToken = incoming[i].AccessToken
					accounts[j].IsSignupToken = incoming[i].IsSignupToken
					saved = append(saved, accounts[j])
					ack.Updated = 1
					updated++
					found = true
					break
				}
			}
			if !found {
				a := incoming[i]
				if a.Password == nil {
					a.PasswordStatus = "unverified"
				}
				if a.MFASecret == nil {
					a.MFAStatus = "pending"
				}
				accounts = append(accounts, a)
				saved = append(saved, a)
				ack.Added = 1
				added++
			}
			acknowledgements[i] = ack
		}
		return accounts
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存投递账号失败")
		return
	}
	if conflict {
		writeErr(w, http.StatusConflict, "投递令牌已属于其他邮箱")
		return
	}
	s.clearCompletedRegisterRecovery(saved)
	if s.logSvc != nil {
		s.logSvc.add("account", "接收注册账号", map[string]any{"count": len(items), "added": added, "updated": updated})
	}
	result := map[string]any{"success": true, "added": added, "updated": updated, "items": acknowledgements}
	writeJSON(w, http.StatusOK, result)
}

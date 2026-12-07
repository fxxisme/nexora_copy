package app

import "strings"

// Accept both flat CPA records and the nested tokens/credentials used by the
// standalone Web/Codex export. Keep explicit top-level fields authoritative.
func normalizeAccountImportRecord(record map[string]any) map[string]any {
	result := make(map[string]any, len(record))
	for key, value := range record {
		result[key] = value
	}
	credentials, _ := record["credentials"].(map[string]any)
	if credentials == nil {
		credentials, _ = record["credential"].(map[string]any)
	}
	tokens, _ := record["tokens"].(map[string]any)
	auth, _ := record["auth"].(map[string]any)
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "client_id", "expires_at", "chatgpt_account_id", "chatgpt_user_id", "plan_type", "auth_mode", "password", "mfa_secret", "password_status", "mfa_status"} {
		values := []any{record[key]}
		if key == "access_token" {
			values = append(values, record["accessToken"], record["token"])
		}
		values = append(values, credentials[key], tokens[key], auth[key])
		if key == "access_token" {
			values = append(values, credentials["token"], tokens["token"], auth["token"])
		}
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				result[key] = strings.TrimSpace(text)
				break
			}
		}
	}
	if strings.TrimSpace(strAny(result["source_type"], "")) == "" {
		if mode := strAny(result["auth_mode"], ""); mode == "web" || mode == "codex" {
			result["source_type"] = mode
		}
	}
	if strings.TrimSpace(strAny(result["user_id"], "")) == "" {
		if userID := strAny(result["chatgpt_user_id"], ""); userID != "" {
			result["user_id"] = userID
		}
	}
	if strings.TrimSpace(strAny(result["email"], "")) == "" {
		// Sub2API commonly puts the mailbox in name when exporting an OAuth
		// account. Preserve it for email-keyed idempotent merges if it is an
		// email address; normal display names are ignored.
		name := strings.TrimSpace(strAny(result["name"], ""))
		if strings.Contains(name, "@") {
			result["email"] = name
		}
	}
	return result
}

package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

const codexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
const webOAuthClientID = "app_2SKx67EdpoN0G6j64rFvigXD"
const codexOAuthTokenURL = "https://auth.openai.com/oauth/token"

const (
	accessTokenRefreshLead = 24 * time.Hour
	refreshTokenKeepalive  = 72 * time.Hour
	rtIssueMissing         = "missing"
	rtIssueInvalid         = "invalid"
	rtIssueRetry           = "retry"
)

type oauthRefreshError struct {
	StatusCode int
	Code       string
	Terminal   bool
}

func (e *oauthRefreshError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("oauth refresh failed: status=%d code=%s", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("oauth refresh failed: status=%d", e.StatusCode)
}

func terminalOAuthRefreshError(err error) bool {
	var refreshErr *oauthRefreshError
	return errors.As(err, &refreshErr) && refreshErr.Terminal
}

func isOAuthClientRejection(err error) bool {
	var refreshErr *oauthRefreshError
	return errors.As(err, &refreshErr) && refreshErr.Code == "invalid_client" &&
		(refreshErr.StatusCode == http.StatusBadRequest || refreshErr.StatusCode == http.StatusUnauthorized)
}

type oauthTokenTimes struct {
	ExpiresAt int64 `json:"exp"`
	IssuedAt  int64 `json:"iat"`
}

func readOAuthTokenTimes(token string) oauthTokenTimes {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return oauthTokenTimes{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return oauthTokenTimes{}
	}
	var claims oauthTokenTimes
	if json.Unmarshal(payload, &claims) != nil {
		return oauthTokenTimes{}
	}
	return claims
}

func accountTokenTimes(a Account) oauthTokenTimes {
	claims := readOAuthTokenTimes(a.AccessToken)
	if claims.ExpiresAt <= 0 {
		// The SQL JSON codec reads numeric expires_at values back as float64.
		// ParseFloat also accepts their scientific notation and decimal strings.
		text := strings.TrimSpace(strAny(a.ExpiresAt, ""))
		if ts, err := strconv.ParseFloat(text, 64); err == nil && ts > 0 && ts < 1e15 {
			if ts >= 1e12 {
				ts /= 1000
			}
			claims.ExpiresAt = int64(ts)
		} else if t, err := parseAccountTime(text); err == nil {
			claims.ExpiresAt = t.Unix()
		}
	}
	if claims.IssuedAt <= 0 {
		if last, err := parseAccountTime(a.LastOAuthRefreshAt); err == nil {
			claims.IssuedAt = last.Unix()
		}
	}
	return claims
}

func (claims oauthTokenTimes) needsRefresh(now time.Time) bool {
	if claims.ExpiresAt <= 0 {
		return false
	}
	lead := accessTokenRefreshLead
	// For short-lived tokens a fixed 24h lead would rotate a brand new
	// credential every scan. Reserve the last fifth of its lifetime instead.
	lifetime := claims.ExpiresAt - claims.IssuedAt
	if claims.IssuedAt > 0 && lifetime > 0 && lifetime <= int64(lead/time.Second) {
		ttl := time.Duration(lifetime) * time.Second
		lead = min(ttl/2, max(defaultAccountRefreshInterval, ttl/5))
	}
	return claims.ExpiresAt <= now.Add(lead).Unix()
}

func accountOAuthMaintenanceDue(a Account, now time.Time) bool {
	if !a.Status.available() || a.AccessToken == "" || a.ImportPendingStatus != "" || ptrString(a.RefreshToken) == "" {
		return false
	}
	if oauthMaintenanceDeferred(a, now) {
		return false
	}
	claims := accountTokenTimes(a)
	if claims.needsRefresh(now) {
		return true
	}
	anchor := oauthMaintenanceAnchor(a, claims)
	return anchor.IsZero() || !now.Before(anchor.Add(refreshTokenKeepalive))
}

func oauthMaintenanceAnchor(a Account, claims oauthTokenTimes) time.Time {
	anchor, err := parseAccountTime(a.LastOAuthRefreshAt)
	if err != nil {
		if claims.IssuedAt > 0 {
			anchor = time.Unix(claims.IssuedAt, 0)
		} else {
			anchor, _ = parseAccountTime(ptrString(a.CreatedAt))
		}
	}
	return anchor
}

func oauthMaintenanceDeferred(a Account, now time.Time) bool {
	retry, err := parseAccountTime(a.OAuthRefreshRetryAt)
	return err == nil && now.Before(retry)
}

func (s *Server) deferScheduledOAuthRefresh(observed Account, failure error) {
	delay := defaultAccountRefreshInterval
	if terminalOAuthRefreshError(failure) || isOAuthClientRejection(failure) {
		delay = 6 * time.Hour
	}
	now := time.Now()
	if err := s.updateAccountState(observed, func(rows []Account) []Account {
		for i := range rows {
			a := &rows[i]
			if sameAccountSession(*a, observed) && a.Status.available() &&
				ptrString(a.RefreshToken) == ptrString(observed.RefreshToken) &&
				a.LastOAuthRefreshAt == observed.LastOAuthRefreshAt && a.OAuthRefreshRetryAt == observed.OAuthRefreshRetryAt {
				a.OAuthRefreshRetryAt = now.Add(delay).UTC().Format(time.RFC3339Nano)
			}
		}
		return rows
	}); err != nil {
		traceLogf(context.Background(), "scheduled OAuth retry state write failed")
	}
}

func (s *Server) refreshObservedOAuth(ctx context.Context, observed Account, tokenURL string) (Account, error) {
	return s.refreshObservedOAuthForJob(ctx, observed, tokenURL, "")
}

// A failed renewal and a working access token can coexist. Record only the
// outcome for the observed credential, without changing the profile version
// used by an in-flight import or overwriting a newer successful renewal.
func (s *Store) recordRefreshTokenIssue(a Account, issue, importID string) error {
	if a.RefreshTokenIssue == issue || a.RefreshTokenIssue == rtIssueInvalid {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE app_account_records SET refresh_token_issue=`+s.bind(1)+`
		WHERE id=`+s.bind(2)+` AND token_hash=`+s.bind(3)+` AND COALESCE(refresh_token,'')=`+s.bind(4)+`
		AND last_oauth_refresh_at=`+s.bind(5)+` AND refresh_token_issue=`+s.bind(6),
		issue, a.ID, storedAccountKey(a), ptrString(a.RefreshToken), a.LastOAuthRefreshAt, a.RefreshTokenIssue)
	if err != nil {
		return err
	}
	if err := s.checkImportOpen(tx, importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) refreshObservedOAuthForJob(ctx context.Context, observed Account, tokenURL, importID string) (Account, error) {
	key := accountImageKey(observed)
	if observed.ID == 0 {
		key = accountOperationKey(ptrString(observed.Email), observed.AccessToken)
	}
	unlock, err := s.accountOAuthLocks.acquire(ctx, key)
	if err != nil {
		return Account{}, err
	}
	defer unlock()
	oldToken := observed.AccessToken
	account, found, err := s.store.resolveAccount(observed)
	if err != nil {
		return Account{}, err
	}
	if !found || account.Status.protected() || ptrString(account.RefreshToken) == "" {
		return Account{}, fmt.Errorf("refresh_token not found")
	}
	if account.AccessToken != oldToken || account.LastOAuthRefreshAt != observed.LastOAuthRefreshAt {
		// A refresh that held this lock may already have rotated the session.
		// Import jobs must still satisfy their original credential guards.
		if importID == "" && account.LastOAuthRefreshAt != "" && account.LastOAuthRefreshAt != observed.LastOAuthRefreshAt {
			return account, nil
		}
		return Account{}, errors.New("account credentials changed before OAuth exchange")
	}
	client, err := s.newAccountLoginClient(ctx, account)
	if err != nil {
		return Account{}, err
	}
	clientID := webOAuthClientID
	if strings.EqualFold(account.SourceType, "codex") || strings.EqualFold(account.ExportType, "codex") {
		clientID = codexOAuthClientID
	}
	if account.ClientID != nil && strings.TrimSpace(*account.ClientID) != "" {
		clientID = strings.TrimSpace(*account.ClientID)
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", strings.TrimSpace(*account.RefreshToken))
	if clientID == codexOAuthClientID {
		form.Set("scope", "openid profile email")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	renewalFailed := func(failure error) (Account, error) {
		if errors.Is(failure, context.Canceled) {
			return Account{}, failure
		}
		issue := rtIssueRetry
		if terminalOAuthRefreshError(failure) {
			issue = rtIssueInvalid
		}
		if err := s.store.recordRefreshTokenIssue(account, issue, importID); err != nil {
			if errors.Is(err, errImportClosed) {
				return Account{}, err
			}
			traceLogf(ctx, "could not record OAuth renewal outcome for account #%d", account.ID)
		}
		return Account{}, failure
	}
	resp, err := client.client.Do(req)
	if err != nil {
		return renewalFailed(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var failure map[string]any
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&failure)
		code := strings.TrimSpace(strAny(failure["error"], strAny(failure["code"], "")))
		if nested, ok := failure["error"].(map[string]any); ok {
			code = strings.TrimSpace(strAny(nested["code"], strAny(failure["code"], "")))
		}
		code = strings.ToLower(code)
		description := strings.ToLower(strings.TrimSpace(strAny(failure["error_description"], strAny(failure["message"], ""))))
		terminal := resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 &&
			(code == "invalid_grant" || code == "invalid_refresh_token" || code == "refresh_token_invalidated" || strings.Contains(description, "session has ended"))
		return renewalFailed(&oauthRefreshError{StatusCode: resp.StatusCode, Code: code, Terminal: terminal})
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return renewalFailed(err)
	}
	newToken := strings.TrimSpace(strAny(payload["access_token"], ""))
	if newToken == "" {
		return renewalFailed(errors.New("oauth refresh response missing access_token"))
	}
	refreshToken := strings.TrimSpace(strAny(payload["refresh_token"], ""))
	if refreshToken == "" && account.RefreshToken != nil {
		refreshToken = *account.RefreshToken
	}
	idToken := strings.TrimSpace(strAny(payload["id_token"], ""))
	expiresIn := intAny(payload["expires_in"], 0)
	var updated *Account
	credentialsChanged := false
	if err := s.store.updateAccountRecord("id", account.ID, func(current []Account) []Account {
		if current[0].AccessToken != oldToken || ptrString(current[0].RefreshToken) != ptrString(account.RefreshToken) {
			credentialsChanged = true
			return current
		}
		account = current[0]
		account.AccessToken = newToken
		account.RefreshToken = &refreshToken
		account.RefreshTokenIssue = ""
		if idToken != "" {
			account.IDToken = &idToken
		}
		account.IsSignupToken = isSignupAccessToken(newToken)
		account.ClientID = &clientID
		account.LastOAuthRefreshAt, account.OAuthRefreshRetryAt = nowISO(), ""
		if expiresIn > 0 {
			account.ExpiresAt = time.Now().Unix() + int64(expiresIn)
		} else if newToken != oldToken {
			account.ExpiresAt = nil
		}
		if account.AccountID == nil || *account.AccountID == "" {
			if accountID := chatGPTAccountID(newToken); accountID != "" {
				account.AccountID = &accountID
			}
		}
		current[0] = account
		updated = &current[0]
		return current
	}, importID); err != nil {
		return Account{}, err
	}
	if credentialsChanged {
		return Account{}, errors.New("account refresh credentials changed during OAuth exchange")
	}
	if updated == nil {
		return Account{}, fmt.Errorf("account was removed during token refresh")
	}
	return *updated, nil
}

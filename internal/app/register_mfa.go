package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const registerMFABase = "https://chatgpt.com/backend-api/accounts/mfa"

func writePrivateJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mfa-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (s *Store) updateObservedMFA(observed Account, status, secret string) error {
	token := observed.AccessToken
	found := false
	err := s.updateObservedAccount(observed, func(items []Account) []Account {
		for i := range items {
			if items[i].AccessToken == token {
				found = true
				// A failed enrollment request cannot prove that a previously
				// saved key is inactive, especially after an activation timeout.
				if status == "failed" && strings.TrimSpace(ptrString(items[i].MFASecret)) != "" {
					break
				}
				items[i].MFAStatus = status
				if (status == "failed" || status == "pending") && items[i].Status == AccountActive && !items[i].RegistrationCompleted {
					items[i].Status = AccountAbnormal
				}
				if secret != "" {
					items[i].MFASecret = &secret
				}
				break
			}
		}
		return items
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("save 2FA: account not found")
	}
	return nil
}

func registerMFAAccountID(accessToken string) string {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	auth, _ := claims["https://api.openai.com/auth"].(map[string]any)
	return strings.TrimSpace(strAny(auth["chatgpt_account_id"], ""))
}

func registerTOTP(secret string, now time.Time) (string, error) {
	secret = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(secret, "="))
	if err != nil || len(key) == 0 {
		return "", errors.New("invalid TOTP secret")
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(now.Unix()/30))
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(counter[:])
	digest := mac.Sum(nil)
	offset := int(digest[len(digest)-1] & 0x0f)
	value := binary.BigEndian.Uint32(digest[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1000000), nil
}

func freshRegisterTOTP(ctx context.Context, secret string) (string, time.Time, error) {
	now := time.Now()
	if remaining := 30 - now.Unix()%30; remaining < 6 {
		timer := time.NewTimer(time.Duration(remaining)*time.Second - time.Duration(now.Nanosecond()))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", time.Time{}, ctx.Err()
		case <-timer.C:
		}
		now = time.Now()
	}
	code, err := registerTOTP(secret, now)
	return code, now, err
}

func (s *Server) handleAccountMFACode(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	email, ok := readAccountEmail(w, r)
	if !ok {
		return
	}
	if account := s.accountByEmail(email); account != nil {
		secret := strings.TrimSpace(ptrString(account.MFASecret))
		if account.MFAStatus == "pending" && secret == "" {
			checkpoint, err := s.store.loadRegisterMFAEnrollment(email)
			if err == nil && normalizeAccountEmail(checkpoint.Email) == email {
				secret = strings.TrimSpace(checkpoint.Secret)
			}
		}
		if (account.MFAStatus != "enabled" && account.MFAStatus != "pending") || secret == "" {
			writeErr(w, http.StatusConflict, "no available 2FA code")
			return
		}
		code, now, err := freshRegisterTOTP(r.Context(), secret)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "invalid stored 2FA secret")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"code": code, "expires_in": 30 - now.Unix()%30})
		return
	}
	writeErr(w, http.StatusNotFound, "account not found")
}

func (s *Server) handleAccountMFASetup(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	email, ok := readAccountEmail(w, r)
	if !ok {
		return
	}
	account := s.accountByEmail(email)
	if account == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	releaseMFA, lockErr := s.accountMFALocks.acquire(r.Context(), accountOperationKey(ptrString(account.Email), account.AccessToken))
	if lockErr != nil {
		writeErr(w, http.StatusRequestTimeout, lockErr.Error())
		return
	}
	defer releaseMFA()
	account = s.accountByEmail(email)
	if account == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if account.MFAStatus != "failed" && account.MFAStatus != "pending" {
		writeErr(w, http.StatusConflict, "仅支持 2FA 设置失败或待确认的账号")
		return
	}
	if s.register == nil {
		writeErr(w, http.StatusServiceUnavailable, "注册服务不可用")
		return
	}
	route, err := s.register.resolveRegisterProxy(s.register.snapshot().Proxy)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	session, err := s.register.newRegisterTaskSession(route.URL, 45, s.ensureCurlImpersonateBinary)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "创建 2FA 会话失败")
		return
	}
	defer session.close()
	session.proxyRoute = route
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	err = s.register.completeRegisterMFA(ctx, session, *account, uuid4())
	if err != nil {
		writeErr(w, http.StatusBadGateway, redactProxyTransportError(err, route.URL).Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *registerSession) registerMFARequest(ctx context.Context, method, path, accessToken, deviceID string, body any) (map[string]any, error) {
	headers := map[string]string{
		"Authorization": "Bearer " + accessToken,
		"Accept":        "*/*",
		"Origin":        "https://chatgpt.com",
		"Referer":       "https://chatgpt.com/",
		"Oai-Did":       deviceID,
		"Oai-Language":  s.registerAcceptLanguage(),
		"Content-Type":  "application/json",
	}
	if accountID := registerMFAAccountID(accessToken); accountID != "" {
		headers["Chatgpt-Account-Id"] = accountID
	}
	resp, err := s.do(ctx, method, registerMFABase+path, headers, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Preserve actionable error codes without exposing an enrollment secret,
		// session ID or arbitrary upstream response content in logs.
		var payload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
			Detail struct {
				Code string `json:"code"`
			} `json:"detail"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&payload)
		code := firstNonEmpty(payload.Error.Code, payload.Detail.Code)
		switch code {
		case "account_deactivated", "token_expired", "token_revoked", "token_invalidated", "unsupported_country_region_territory":
			return nil, &registerMFAHTTPError{Path: path, Status: resp.StatusCode, Code: code}
		default:
			return nil, &registerMFAHTTPError{Path: path, Status: resp.StatusCode}
		}
	}
	var result map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&result); err != nil {
		return nil, errors.New("invalid MFA response")
	}
	return result, nil
}

func isTransientRegisterNetworkError(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.EPIPE, io.EOF, io.ErrUnexpectedEOF} {
		if errors.Is(err, target) {
			return true
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Batch repair collects some upstream errors into strings before returning
	// them to the coordinator. Preserve failover for the common proxy failures
	// even after that wrapping has removed the original net.Error value. Mailbox
	// OTP deadlines stay non-transient; auth/MFA request deadlines are handled
	// below as proxy failures.
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "context deadline exceeded") {
		// A request timeout from auth.openai.com or the MFA endpoints usually
		// means the selected egress is unusable and should rotate in a configured
		// proxy group. Mailbox polling has a separate timeout budget; keep its
		// recovery record instead of retrying the same OTP wait on every node.
		for _, mailboxMarker := range []string{
			"获取邮箱验证码失败",
			"等待邮箱验证码",
			"等待注册验证码",
			"等待邮箱验证码中断",
			"wait_email_code",
			"mailboxes/",
		} {
			if strings.Contains(text, strings.ToLower(mailboxMarker)) {
				return false
			}
		}
		return true
	}
	for _, marker := range []string{
		"connection reset by peer",
		"connection refused",
		"broken pipe",
		"unexpected eof",
		": eof",
		"tls handshake timeout",
		"i/o timeout",
		// Auth email resend throttling is tied to the egress/session route.
		// A configured proxy group can retry the whole flow on another node;
		// account-level quota errors use different markers and stay excluded.
		"rate_limit_exceeded",
		"email-otp/resend failed: status=429",
		// Region rejection is tied to the egress IP, not to the mailbox.
		// Treat it like a bad proxy node so a configured group can rotate.
		"unsupported_country_region_territory",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func (s *registerService) enableRegisterMFA(ctx context.Context, session *registerSession, observed Account, deviceID string) error {
	return s.enableRegisterMFAWithRequest(ctx, observed, func(path string, body map[string]string) (map[string]any, error) {
		return session.registerMFARequest(ctx, http.MethodPost, path, observed.AccessToken, deviceID, body)
	})
}

func (s *registerService) nextRegisterMFAProxy(proxyRef string, current proxyRoute, attempted map[string]bool) (proxyRoute, error) {
	if current.NodeID == "" || !strings.HasPrefix(proxyRef, "group:") {
		return proxyRoute{}, nil
	}
	groups, err := s.server.store.LoadProxyGroups()
	if err != nil {
		return proxyRoute{}, err
	}
	for _, group := range groups {
		if !group.Enabled || group.ID != strings.TrimPrefix(proxyRef, "group:") {
			continue
		}
		start := -1
		for i, node := range group.Nodes {
			if node.ID == current.NodeID {
				start = i
				break
			}
		}
		if start < 0 {
			return proxyRoute{}, nil
		}
		for step := 1; step < len(group.Nodes); step++ {
			node := group.Nodes[(start+step)%len(group.Nodes)]
			if node.Enabled && node.URL != "" && !attempted[node.URL] && !recentlyUnhealthyProxyNode(node, time.Now()) && allowRegisterProxyNode(node) {
				return proxyRoute{URL: node.URL, NodeID: node.ID}, nil
			}
		}
		break
	}
	return proxyRoute{}, nil
}

func (s *registerService) enableRegisterMFAWithFailover(ctx context.Context, session *registerSession, observed Account, deviceID string) error {
	_, err := s.enableRegisterMFAWithFailoverMode(ctx, session, observed, deviceID, true)
	return err
}

// enableRegisterMFAWithFailoverUnpersisted completes MFA for a registration
// that has not entered the account pool yet. The returned secret is persisted
// together with the completed account by the caller.
func (s *registerService) enableRegisterMFAWithFailoverUnpersisted(ctx context.Context, session *registerSession, token, deviceID string) (string, error) {
	return s.enableRegisterMFAWithFailoverMode(ctx, session, Account{AccessToken: token}, deviceID, false)
}

func (s *registerService) enableRegisterMFAWithFailoverMode(ctx context.Context, session *registerSession, observed Account, deviceID string, persist bool) (string, error) {
	token := observed.AccessToken
	s.bindRegisterNetworkRetry(session)
	current := session
	route := session.proxyRoute
	proxyRef := strings.TrimSpace(s.snapshot().Proxy)
	if selected, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); ok {
		proxyRef = selected.ref
	}
	attempted := map[string]bool{route.URL: true}
	var enrolledSecret string
	if persist {
		if account, ok, err := s.server.store.resolveAccount(observed); err != nil {
			return "", err
		} else if ok && account.AccessToken == token {
			observed = account
			enrolledSecret = ptrString(account.MFASecret)
		} else if ok {
			return "", errImportChanged
		}
	}
	defer func() {
		if current != session {
			current.close()
		}
	}()
	request := func(path string, body map[string]string) (map[string]any, error) {
		for {
			result, err := current.registerMFARequest(ctx, http.MethodPost, path, token, deviceID, body)
			if err == nil {
				if route.NodeID != "" {
					_ = s.server.store.recordProxyNodeRuntimeResult(route, true)
				}
				if path == "/enroll" {
					enrolledSecret = strings.TrimSpace(strAny(result["secret"], ""))
				}
				return result, nil
			}
			if ctx.Err() != nil || !isTransientRegisterNetworkError(err) || route.NodeID == "" {
				return nil, err
			}
			_ = s.server.store.recordProxyNodeRuntimeResult(route, false)
			s.appendLog(fmt.Sprintf("2FA 代理节点[%s] 连接失败，切换节点重试", route.NodeID), "yellow")
			newRoute, routeErr := s.nextRegisterMFAProxy(proxyRef, route, attempted)
			if routeErr != nil {
				return nil, fmt.Errorf("切换 2FA 代理节点: %w", routeErr)
			}
			if newRoute.NodeID == "" {
				return nil, fmt.Errorf("%w; 代理组无其他健康节点", err)
			}
			factory := s.mfaSessionFactory
			if factory == nil {
				factory = func(proxyURL string) (*registerSession, error) {
					return s.newRegisterTaskSession(proxyURL, 45, s.server.ensureCurlImpersonateBinary)
				}
			}
			next, createErr := factory(newRoute.URL)
			if createErr != nil {
				return nil, fmt.Errorf("创建 2FA 代理会话: %w", createErr)
			}
			next.userAgent = current.userAgent
			next.proxyRoute = newRoute
			s.bindRegisterNetworkRetry(next)
			next.acceptLanguage = current.acceptLanguage
			next.secCHUA = current.secCHUA
			next.secCHUAArch = current.secCHUAArch
			next.secCHUAPlatform = current.secCHUAPlatform
			next.secCHUAPlatformVer = current.secCHUAPlatformVer
			next.browser = current.browser
			if current.client != nil && current.client.Jar != nil && next.client != nil && next.client.Jar != nil {
				for _, host := range []string{"auth.openai.com", "chatgpt.com"} {
					origin := &url.URL{Scheme: "https", Host: host}
					next.client.Jar.SetCookies(origin, current.client.Jar.Cookies(origin))
				}
			}
			if current != session {
				current.close()
			}
			current = next
			route = newRoute
			attempted[route.URL] = true
			if path == "/user/activate_enrollment" && enrolledSecret != "" {
				code, _, codeErr := freshRegisterTOTP(ctx, enrolledSecret)
				if codeErr != nil {
					return nil, codeErr
				}
				body["code"] = code
			}
		}
	}
	return s.enableRegisterMFAWithRequestResult(ctx, observed, request, persist)
}

func (s *registerService) enableRegisterMFAWithRequest(ctx context.Context, observed Account, request func(string, map[string]string) (map[string]any, error)) (resultErr error) {
	_, resultErr = s.enableRegisterMFAWithRequestResult(ctx, observed, request, true)
	return resultErr
}

func (s *registerService) enableRegisterMFAWithRequestResult(ctx context.Context, observed Account, request func(string, map[string]string) (map[string]any, error), persist bool) (secret string, resultErr error) {
	token := observed.AccessToken
	store := s.server.store
	email, savedSecret := "", ""
	if persist {
		account, found, err := store.resolveAccount(observed)
		if err != nil {
			return "", err
		}
		if found {
			if account.AccessToken != token {
				return "", errImportChanged
			}
			observed = account
			email = ptrString(account.Email)
			savedSecret = ptrString(account.MFASecret)
			if account.MFAStatus == "enabled" && strings.TrimSpace(ptrString(account.MFASecret)) != "" {
				return ptrString(account.MFASecret), nil
			}
		}
		if !found {
			return "", errors.New("save 2FA: account not found; token must be saved before enrollment")
		}
	}
	defer func() {
		// A bare 401 on the security-settings endpoint is not evidence that
		// the token stopped working for /me or ordinary account requests.
		var rejected *registerMFAHTTPError
		settingsOnly := errors.As(resultErr, &rejected) && rejected.Status == http.StatusUnauthorized && rejected.Code == ""
		if persist && !settingsOnly && (isInvalidTokenErrorText(resultErr) || isAccountDeactivatedError(resultErr) || isIdentityVerificationError(resultErr)) {
			_ = s.server.recordObservedFailure(observed, resultErr)
		}
	}()
	setStatus := func(status, secret string) error { return store.updateObservedMFA(observed, status, secret) }
	if !persist {
		setStatus = func(string, string) error { return nil }
	}
	var checkpoint registerMFAEnrollmentCheckpoint
	if persist {
		var err error
		checkpoint, err = store.loadRegisterMFAEnrollment(email)
		if err != nil {
			return "", fmt.Errorf("读取 2FA 激活会话失败: %w", err)
		}
		if savedSecret != "" && (checkpoint.Secret != savedSecret || checkpoint.SessionID == "") {
			proof, ok := ctx.Value(registerMFAInactiveProofKey{}).(registerMFAInactiveProof)
			if !ok || proof.Email != normalizeAccountEmail(email) || proof.Token != token || proof.Secret != savedSecret {
				return "", errRegisterMFAEnrollmentMissing
			}
			checkpoint = registerMFAEnrollmentCheckpoint{}
		}
		if savedSecret == "" && checkpoint.Secret != "" && checkpoint.TokenHash != registerMFATokenHash(token) {
			return "", errRegisterMFAEnrollmentMissing
		}
	}
	secret, sessionID := checkpoint.Secret, checkpoint.SessionID
	if secret == "" || sessionID == "" {
		enrollment, err := request("/enroll", map[string]string{"factor_type": "totp", "source": "settings"})
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				_ = setStatus("failed", "")
			}
			return "", fmt.Errorf("enroll: %w", err)
		}
		secret = strings.TrimSpace(strAny(enrollment["secret"], ""))
		sessionID = strings.TrimSpace(strAny(enrollment["session_id"], ""))
		if secret == "" || sessionID == "" {
			_ = setStatus("failed", "")
			return "", errors.New("enroll missing secret or session_id")
		}
		if persist {
			if err := store.saveRegisterMFAEnrollment(registerMFAEnrollmentCheckpoint{Email: email, Secret: secret, SessionID: sessionID, TokenHash: registerMFATokenHash(token)}); err != nil {
				// Keep the seed even if saving its activation session fails.
				_ = setStatus("pending", secret)
				return "", fmt.Errorf("保存 2FA 激活会话失败: %w", err)
			}
		}
	}
	if err := setStatus("pending", secret); err != nil {
		return "", fmt.Errorf("save pending 2FA: %w", err)
	}
	if persist {
		reportAccountRepairProgress(ctx, "2FA 设置密钥已保存到号池，激活待确认")
		if err := s.savePendingMFA(email, "pending", secret); err != nil {
			return "", fmt.Errorf("save pending 2FA checkpoint: %w", err)
		}
	}
	code, _, err := freshRegisterTOTP(ctx, secret)
	if err != nil {
		return "", err
	}
	activation, err := request("/user/activate_enrollment", map[string]string{
		"code": code, "factor_type": "totp", "session_id": sessionID,
	})
	if err != nil {
		reportAccountRepairProgress(ctx, "2FA 激活结果待确认")
		return "", fmt.Errorf("activate: %w", err)
	}
	if activation["success"] != true {
		reportAccountRepairProgress(ctx, "2FA 激活未成功")
		return "", errors.New("activate returned success=false")
	}
	reportAccountRepairProgress(ctx, "2FA 激活成功")
	if !persist {
		return secret, nil
	}
	found := false
	if err := store.updateObservedAccount(observed, func(items []Account) []Account {
		for i := range items {
			if items[i].AccessToken == token {
				items[i].MFAStatus = "enabled"
				items[i].MFASecret = &secret
				if items[i].StatusReason == observed.StatusReason {
					items[i].finishAuthorization()
				}
				found = true
				break
			}
		}
		return items
	}); err != nil {
		return "", fmt.Errorf("save enabled 2FA: %w", err)
	}
	if !found {
		return "", errors.New("save enabled 2FA: account not found")
	}
	if err := s.savePendingMFA(email, "enabled", secret); err != nil {
		return "", fmt.Errorf("save enabled 2FA checkpoint: %w", err)
	}
	if err := store.SaveDocument(registerMFAEnrollmentDocument(email), nil); err != nil {
		return "", fmt.Errorf("clear completed 2FA session: %w", err)
	}
	return secret, nil
}

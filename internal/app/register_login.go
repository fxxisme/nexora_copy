package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"strings"
	"time"
)

var errRegisterMFASecretMissing = errors.New("重新授权需要 2FA，账号未保存密钥；请补录原 2FA 密钥后重试")

func (s *registerSession) loginWithPassword(ctx context.Context, email, password, mfaSecret string, emailCode ...func(context.Context, time.Time) (string, error)) (map[string]any, error) {
	return s.loginWithPasswordContinuation(ctx, email, password, mfaSecret, nil, emailCode...)
}

func (s *registerSession) loginWithPasswordContinuation(ctx context.Context, email, password, mfaSecret string, profile *registerProfileConfig, emailCode ...func(context.Context, time.Time) (string, error)) (map[string]any, error) {
	s.passwordConfirmed = false
	s.passwordLoginRejected = false
	email = strings.TrimSpace(email)
	password = strings.TrimSpace(password)
	mfaSecret = strings.TrimSpace(mfaSecret)
	if mfaSecret != s.loginMFASecret {
		s.loginMFAConfirmed = false
	}
	s.loginMFASecret = mfaSecret
	if email == "" || password == "" {
		return nil, errors.New("email and password are required")
	}
	deviceID := uuid4()
	// Authorization itself may send the OTP before returning the verification page.
	codeNotBefore := time.Now().UTC().Truncate(time.Second)
	reportAccountRepairProgress(ctx, "开始授权登录")
	codeVerifier, err := s.platformAuthorizeRetry(ctx, deviceID, email, "login_or_signup", true)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	switch {
	case strings.HasPrefix(s.lastAuthorizeLanding, "login path=/log-in/password"):
		codeNotBefore = time.Now().UTC().Truncate(time.Second)
		reportAccountRepairProgress(ctx, "验证已保存密码")
		payload, err = s.verifyLoginPassword(ctx, deviceID, password)
		if err != nil {
			if isInvalidLoginPassword(err) {
				s.passwordLoginRejected = true
			}
			if (profile == nil && !s.allowPasswordlessFallback) || !isInvalidLoginPassword(err) || len(emailCode) == 0 || emailCode[0] == nil {
				return nil, err
			}
			reportAccountRepairProgress(ctx, "本地密码未通过验证，改用邮箱验证码")
			if err := s.preparePasswordSignup(ctx, deviceID); err != nil {
				return nil, fmt.Errorf("切换邮箱验证码登录失败: %w", err)
			}
			payload = map[string]any{"page": map[string]any{"type": "email_otp_verification"}}
		} else {
			s.passwordConfirmed = true
		}
	case strings.HasPrefix(s.lastAuthorizeLanding, "verification path=/email-verification"):
		// The authorization session is already waiting for email verification.
		payload = map[string]any{"page": map[string]any{"type": "email_otp_verification"}}
	case profile != nil && strings.HasPrefix(s.lastAuthorizeLanding, "signup path=/create-account/password"):
		// The earlier password submission may never have been accepted. Reuse
		// the persisted password at the step explicitly offered by the server.
		codeNotBefore = time.Now().UTC().Truncate(time.Second)
		reportAccountRepairProgress(ctx, "接续提交注册密码")
		if err := s.registerUser(ctx, deviceID, email, password); err != nil {
			return nil, fmt.Errorf("接续提交注册密码失败: %w", err)
		}
		s.passwordConfirmed = true
		payload = map[string]any{"page": map[string]any{"type": "email_otp_verification"}}
	default:
		return nil, fmt.Errorf("授权未进入密码登录步骤: %s", s.lastAuthorizeLanding)
	}
	if page, ok := payload["page"].(map[string]any); ok && strAny(page["type"], "") == "mfa_challenge" {
		if mfaSecret == "" {
			return nil, errRegisterMFASecretMissing
		}
		reportAccountRepairProgress(ctx, "验证已保存的 2FA")
		payload, err = s.verifyPasswordLoginMFA(ctx, deviceID, payload, mfaSecret)
		if err != nil {
			return nil, err
		}
		s.loginMFAConfirmed = true
	}
	payload, err = s.completeCodexWorkspaceSelection(ctx, deviceID, payload)
	if err != nil {
		return nil, err
	}
	continueURL, code := oauthContinueURLFromPayload(payload)
	if code == "" {
		resolvedURL, resolveErr := s.resolveOAuthContinueURL(ctx, continueURL)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if resolvedURL != "" {
			continueURL, code = oauthContinueURLFromPayload(map[string]any{"continue_url": resolvedURL})
		}
	}
	if code == "" {
		if page, ok := payload["page"].(map[string]any); ok && strings.TrimSpace(strAny(page["type"], "")) == "email_otp_verification" {
			if len(emailCode) == 0 || emailCode[0] == nil {
				return nil, errors.New("重新授权需要邮箱验证码，账号没有可用取码方式")
			}
			reportAccountRepairProgress(ctx, "请求邮箱验证码")
			if err := s.sendOTP(ctx, deviceID); err != nil {
				return nil, fmt.Errorf("发送邮箱验证码失败: %w", err)
			}
			reportAccountRepairProgress(ctx, "邮箱验证码发送请求已接受，等待邮件到达")
			reportAccountRepairProgress(ctx, "等待邮箱验证码")
			otp, err := emailCode[0](ctx, codeNotBefore)
			if err != nil {
				return nil, fmt.Errorf("获取邮箱验证码失败: %w", err)
			}
			reportAccountRepairProgress(ctx, "校验邮箱验证码")
			continueURL, err = s.validateOTPContinueURL(ctx, deviceID, otp)
			if err != nil {
				if registerAuthSessionInvalid(err) && ctx.Value(registerAuthRetryKey{}) == nil {
					// A stale auth cookie can survive a previous partial repair. Start
					// one clean authorization session, including a fresh OTP boundary;
					// never reuse the invalid session or its code.
					reportAccountRepairProgress(ctx, "授权会话已失效，清理会话后重新开始（最多一次）")
					if resetErr := resetRegisterAuthSession(s); resetErr != nil {
						return nil, resetErr
					}
					retryCtx := context.WithValue(ctx, registerAuthRetryKey{}, true)
					return s.loginWithPasswordContinuation(retryCtx, email, password, mfaSecret, profile, emailCode...)
				}
				return nil, fmt.Errorf("校验邮箱验证码失败: %w", err)
			}
			continueURL, code = oauthContinueURLFromPayload(map[string]any{"continue_url": continueURL})
		} else if profile == nil || !isRegisterProfileURL(continueURL) {
			if ctx.Value(registerCallbackRetryKey{}) == nil {
				// A successful password verification can occasionally return a
				// response without the OAuth callback. Treat that as a stale or
				// incomplete authorization session and retry once with fresh cookies
				// before reporting a password-flow failure.
				reportAccountRepairProgress(ctx, "密码验证未返回 callback，清理会话后重新授权（最多一次）")
				if resetErr := resetRegisterAuthSession(s); resetErr != nil {
					return nil, resetErr
				}
				retryCtx := context.WithValue(ctx, registerCallbackRetryKey{}, true)
				return s.loginWithPasswordContinuation(retryCtx, email, password, mfaSecret, profile, emailCode...)
			}
			return nil, fmt.Errorf("password verify response missing oauth code (page=%s callback_url_present=%t)", registerPayloadPageType(payload), continueURL != "")
		}
	}
	if code == "" && profile != nil && isRegisterProfileURL(continueURL) {
		reportAccountRepairProgress(ctx, "接续创建账号资料")
		if err := s.visitAuthPage(ctx, continueURL, registerAuthBase+"/email-verification"); err != nil {
			return nil, fmt.Errorf("接续账号资料页失败: %w", err)
		}
		continueURL, err = s.createAccount(ctx, deviceID, *profile)
		if err != nil {
			return nil, fmt.Errorf("接续创建账号资料失败: %w", err)
		}
		continueURL, code = oauthContinueURLFromPayload(map[string]any{"continue_url": continueURL})
	}
	if code == "" {
		if profile != nil && ctx.Value(registerCallbackRetryKey{}) == nil {
			// A successful profile submission can leave the first authorization
			// response without an OAuth code. Start one fresh authorization so an
			// account that now exists can take the normal password-login branch;
			// only then fall back to the browser flow.
			reportAccountRepairProgress(ctx, "资料已提交但未返回 callback，清理会话后重新授权（最多一次）")
			if resetErr := resetRegisterAuthSession(s); resetErr != nil {
				return nil, resetErr
			}
			retryCtx := context.WithValue(ctx, registerCallbackRetryKey{}, true)
			return s.loginWithPasswordContinuation(retryCtx, email, password, mfaSecret, profile, emailCode...)
		}
		return nil, errors.New("登录验证已完成，但未返回 oauth callback code")
	}
	reportAccountRepairProgress(ctx, "获取登录令牌")
	return s.exchangeTokens(ctx, codeVerifier, code)
}

func (s *registerSession) verifyLoginPassword(ctx context.Context, deviceID, password string) (map[string]any, error) {
	sentinel, err := s.createSentinelToken(ctx, deviceID, "password_verify")
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"password": password})
	if err != nil {
		return nil, err
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/")
	headers["OpenAI-Sentinel-Token"] = sentinel
	resp, err := s.doBytes(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/password/verify", headers, body, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, registerHTTPError(stdhttp.MethodPost, registerAuthBase+"/api/accounts/password/verify", resp.StatusCode, string(raw))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析密码验证响应: %w", err)
	}
	return payload, nil
}

func (s *registerSession) verifyPasswordLoginMFA(ctx context.Context, deviceID string, passwordResponse map[string]any, secret string) (map[string]any, error) {
	page, _ := passwordResponse["page"].(map[string]any)
	payload, _ := page["payload"].(map[string]any)
	factorID := strings.TrimSpace(strAny(payload["factor_id"], ""))
	factors, _ := payload["factors"].([]any)
	totpAvailable := false
	for _, raw := range factors {
		factor, _ := raw.(map[string]any)
		if strAny(factor["id"], "") == factorID && strAny(factor["factor_type"], "") == "totp" {
			totpAvailable = true
			break
		}
	}
	if factorID == "" || !totpAvailable {
		return nil, errors.New("2FA 登录未提供可用的 TOTP 验证方式")
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/")
	if _, _, err := s.requestTextResponse(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/mfa/issue_challenge", headers, map[string]any{
		"id": factorID, "type": "totp", "force_fresh_challenge": false,
	}, stdhttp.StatusOK); err != nil {
		return nil, err
	}
	code, _, err := freshRegisterTOTP(ctx, secret)
	if err != nil {
		return nil, err
	}
	sentinel, err := s.createSentinelToken(ctx, deviceID, "verify_mfa")
	if err != nil {
		return nil, err
	}
	headers["OpenAI-Sentinel-Token"] = sentinel
	text, _, err := s.requestTextResponse(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/mfa/verify", headers, map[string]any{
		"id": factorID, "type": "totp", "code": code,
	}, stdhttp.StatusOK)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, fmt.Errorf("解析 2FA 验证响应: %w", err)
	}
	if continueURL, _ := oauthContinueURLFromPayload(result); continueURL == "" {
		return nil, fmt.Errorf("2FA 验证响应缺少继续授权地址 (page=%s)", registerPayloadPageType(result))
	}
	return result, nil
}

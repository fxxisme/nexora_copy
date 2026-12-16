package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
)

type registerMFAHTTPError struct {
	Path   string
	Status int
	Code   string
}

func (e *registerMFAHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d code=%s", e.Status, e.Code)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

var errRegisterMFAEnrollmentMissing = errors.New("已有待确认的 2FA 密钥，但缺少原激活会话；保留原密钥，未重复申请")

type accountMFARetryKey struct{}

type registerMFAInactiveProofKey struct{}
type registerMFAInactiveProof struct {
	Email, Token, Secret string
}

// Keep the enrollment session out of management/export responses. Like other
// private documents, it is persisted by Store, never in an ad hoc local file.
type registerMFAEnrollmentCheckpoint struct {
	Email     string `json:"email"`
	Secret    string `json:"secret"`
	SessionID string `json:"session_id"`
	TokenHash string `json:"token_hash"`
}

func registerMFAEnrollmentDocument(email string) string {
	return fmt.Sprintf("register-mfa-%x.json", sha256.Sum256([]byte(normalizeAccountEmail(email))))
}

func (s *Store) loadRegisterMFAEnrollment(email string) (registerMFAEnrollmentCheckpoint, error) {
	var value registerMFAEnrollmentCheckpoint
	err := s.LoadDocument(registerMFAEnrollmentDocument(email), &value)
	if err == nil && value.Email != "" && normalizeAccountEmail(value.Email) != normalizeAccountEmail(email) {
		return registerMFAEnrollmentCheckpoint{}, errors.New("2FA 激活会话与邮箱不一致")
	}
	return value, err
}

func (s *Store) saveRegisterMFAEnrollment(value registerMFAEnrollmentCheckpoint) error {
	return s.SaveDocument(registerMFAEnrollmentDocument(value.Email), value)
}

func registerMFATokenHash(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}

// A security-settings 401 can occur while /me still accepts the token. Only
// an explicit enrollment rejection permits one fresh login and one retry.
// Activation failures keep their existing session and are never reenrolled.
func (s *registerService) completeRegisterMFA(ctx context.Context, session *registerSession, account Account, deviceID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := s.enableRegisterMFAWithFailoverMode(ctx, session, account, deviceID, true)
	var rejected *registerMFAHTTPError
	missingEnrollment := errors.Is(err, errRegisterMFAEnrollmentMissing)
	if !missingEnrollment && !(errors.As(err, &rejected) && rejected.Path == "/enroll" && rejected.Status == http.StatusUnauthorized) {
		return err
	}
	if rejected != nil && rejected.Code == "account_deactivated" {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	current := s.server.accountByEmail(ptrString(account.Email))
	if current == nil || current.AccessToken != account.AccessToken {
		return errors.New("账号或令牌已变化，请刷新后重新补充 2FA")
	}
	if current.PasswordStatus != "confirmed" || ptrString(current.Password) == "" {
		return fmt.Errorf("2FA 需要重新授权，当前没有已确认的登录密码；保留账号与凭据: %w", err)
	}
	reportAccountRepairProgress(ctx, "2FA 需要新的登录授权，使用已保存密码和密钥重新授权一次")
	// Use the same task route even for standalone MFA and registration callers.
	loginCtx := context.WithValue(ctx, accountMFARetryKey{}, true)
	if _, ok := ctx.Value(accountRepairProxyKey{}).(accountRepairProxy); !ok {
		loginCtx = context.WithValue(loginCtx, accountRepairProxyKey{}, accountRepairProxy{
			route: session.proxyRoute, ref: s.snapshot().Proxy,
		})
	}
	next, loginErr := s.server.reLoginAccountWithPasswordSecret(loginCtx, *current, ptrString(current.MFASecret))
	if loginErr != nil {
		return fmt.Errorf("补充 2FA 的重新授权未完成，保留原记录: %w", loginErr)
	}
	valid, checkErr := s.server.validateRecoverySession(loginCtx, next)
	if checkErr != nil {
		return fmt.Errorf("补充 2FA 的新登录会话核对失败: %w", checkErr)
	}
	if !valid {
		return errors.New("补充 2FA 的新登录会话未被接受，保留原记录")
	}
	if err := s.server.persistReLoginAccount(current.AccessToken, next); err != nil {
		return err
	}
	if next.MFAStatus == "enabled" && ptrString(next.MFASecret) != "" {
		// Password login can prove that a prior uncertain activation succeeded.
		updated := false
		if err := s.server.store.updateObservedAccount(next, func(items []Account) []Account {
			for i := range items {
				if accountEmailKey(items[i].Email) == normalizeAccountEmail(ptrString(next.Email)) &&
					items[i].AccessToken == next.AccessToken && ptrString(items[i].MFASecret) == ptrString(next.MFASecret) {
					items[i].MFAStatus = "enabled"
					updated = true
				}
			}
			return items
		}); err != nil {
			return err
		}
		if !updated {
			return errors.New("账号或 2FA 密钥已变化，保留最新记录")
		}
		return nil
	}
	if missingEnrollment {
		// Password login may omit a challenge, so it cannot prove that an old
		// seed is inactive. Read the dedicated MFA state before replacing it.
		reportAccountRepairProgress(ctx, "核对上游 2FA 状态，确认原密钥是否已经启用")
		info, statusErr := session.registerMFARequest(ctx, http.MethodGet, "_info", next.AccessToken, deviceID, nil)
		if statusErr != nil {
			return fmt.Errorf("核对上游 2FA 状态失败，保留原密钥: %w", statusErr)
		}
		enabled, known := info["mfa_enabled"].(bool)
		factors, _ := info["factors"].(map[string]any)
		totp, totpKnown := factors["totp"].([]any)
		if !known || enabled || !totpKnown || len(totp) != 0 {
			return fmt.Errorf("上游未确认原 2FA 密钥未启用；%w", errRegisterMFAEnrollmentMissing)
		}
		ctx = context.WithValue(ctx, registerMFAInactiveProofKey{}, registerMFAInactiveProof{
			Email: normalizeAccountEmail(ptrString(next.Email)), Token: next.AccessToken, Secret: ptrString(next.MFASecret),
		})
		reportAccountRepairProgress(ctx, "上游确认尚未启用 2FA，重新申请并保存完整激活会话")
	}
	reportAccountRepairProgress(ctx, "新的登录会话已保存，重试 2FA 初始化")
	if _, err := s.enableRegisterMFAWithFailoverMode(ctx, session, next, deviceID, true); err != nil {
		return fmt.Errorf("重新授权后 2FA 仍未完成，保留账号与接续记录: %w", err)
	}
	return nil
}

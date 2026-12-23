package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type registerTokenSavedKey struct{}
type registerCredentialRepairKey struct{}

type registerCredentialCompletionError struct {
	message string
	cause   error
}

func (e *registerCredentialCompletionError) Error() string { return e.message }
func (e *registerCredentialCompletionError) Unwrap() error { return e.cause }

// Import before optional password/MFA operations. A network failure, process
// restart or cancellation after this point must not lose the registered token.
func (s *registerService) saveRegisteredAccountAndCompleteCredentials(ctx context.Context, provider registerProvider, mailbox *registerMailbox, password string, tokens map[string]any, index int) error {
	email := normalizeAccountEmail(mailbox.Address)
	token := strings.TrimSpace(strAny(tokens["access_token"], ""))
	if token == "" {
		return errors.New("注册登录未返回 access_token")
	}
	if returned := normalizeAccountEmail(strAny(tokens["email"], "")); returned != "" && returned != email {
		return errors.New("注册登录返回的邮箱不一致，未保存令牌")
	}
	session, _ := provider.Session().(*registerSession)
	passwordStatus := "unverified"
	if session != nil && session.passwordConfirmed {
		passwordStatus = "confirmed"
	}
	record := map[string]any{
		"access_token": token, "refresh_token": strAny(tokens["refresh_token"], ""),
		"id_token": strAny(tokens["id_token"], ""), "email": email, "password": password,
		"password_status": passwordStatus, "type": "free", "status": AccountActive, "registration_completed": true,
		"image_quota_unknown": true,
		"mfa_status":          "pending", "source_type": "web", "created_at": nowISO(),
		"mailbox_provider": mailbox.Provider, "mailbox_client_id": mailbox.ClientID,
		"mailbox_refresh_token": firstNonEmpty(mailbox.RefreshToken, mailbox.Token),
	}
	for _, pending := range s.snapshot().PendingPasswords {
		if normalizeAccountEmail(pending.Email) == email && strings.TrimSpace(pending.MFASecret) != "" {
			record["mfa_secret"], record["mfa_status"] = pending.MFASecret, firstNonEmpty(pending.MFAStatus, "pending")
			break
		}
	}
	for _, existing := range s.accountsForEmail(email) {
		if accountEmailKey(existing.Email) != email {
			continue
		}
		if ptrString(existing.Password) == password && existing.PasswordStatus == "confirmed" {
			record["password_status"] = "confirmed"
			passwordStatus = "confirmed"
		}
		if existing.MFAStatus == "enabled" && ptrString(existing.MFASecret) != "" {
			record["mfa_status"], record["mfa_secret"] = existing.MFAStatus, ptrString(existing.MFASecret)
			if passwordStatus == "confirmed" {
				record["status"] = AccountActive
			}
		}
	}
	if session != nil && session.loginMFAConfirmed && session.loginMFASecret != "" {
		record["mfa_secret"], record["mfa_status"] = session.loginMFASecret, "enabled"
	}
	if mailbox.Password != "" {
		record["email_password"] = mailbox.Password
	}
	if mailbox.ClientID != "" {
		record["client_id"] = mailbox.ClientID
	}
	if mailbox.AccountID != "" {
		record["account_id"] = mailbox.AccountID
	}
	for key, value := range mailbox.Extra {
		if _, exists := record[key]; !exists {
			record[key] = value
		}
	}
	if err := s.importRegisterAccount(record); err != nil {
		return fmt.Errorf("获取令牌成功，但保存注册账号失败: %w", err)
	}
	if passwordStatus == "confirmed" {
		s.appendLog(fmt.Sprintf("[任务%d] %s 注册成功，密码已确认，登录令牌已保存", index, email), "green")
	} else {
		s.appendLog(fmt.Sprintf("[任务%d] %s 注册成功，登录令牌已保存，密码和 2FA 待补全", index, email), "green")
	}
	if saved, ok := ctx.Value(registerTokenSavedKey{}).(func()); ok {
		saved()
	}
	// Recovery metadata is secondary to the durable token: failure to save it
	// must not turn a successfully imported account into a registration failure.
	if err := s.savePendingPassword(email, password, "注册成功，密码和 2FA 待补全"); err != nil {
		s.appendLog(fmt.Sprintf("[任务%d] %s 令牌已保存，更新密码补全记录失败: %s", index, email, err), "yellow")
	}
	if passwordStatus == "confirmed" {
		_ = s.confirmPendingPassword(email, password)
	}
	if err := s.savePendingMailbox(email, mailbox); err != nil {
		s.appendLog(fmt.Sprintf("[任务%d] %s 令牌已保存，更新邮箱补全记录失败: %s", index, email, err), "yellow")
	}
	_ = s.recordRecoveryEmail(email, "注册成功，密码和 2FA 待补全")
	current := accountFromRecord(token, "web", record)
	var completionErr error
	if session == nil {
		completionErr = errors.New("当前会话无法补全密码和 2FA")
	} else if err := ctx.Err(); err != nil {
		completionErr = err
	} else {
		if passwordStatus != "confirmed" {
			current, completionErr = s.confirmRecoveredPassword(ctx, session, current, func(ctx context.Context, notBefore time.Time) (string, error) {
				mailbox.CodeNotBefore = notBefore
				return provider.WaitForCode(ctx, mailbox)
			})
		}
		if completionErr == nil && current.MFAStatus != "enabled" {
			s.appendLog(fmt.Sprintf("[任务%d] %s 登录密码已确认，继续补全 2FA", index, email), "yellow")
			completionErr = s.completeRegisterMFA(ctx, session, current, uuid4())
		}
	}
	// An MFA-only authorization retry may have rotated the durable token.
	if latest := s.server.accountByEmail(email); latest != nil {
		current = *latest
	}
	if completionErr == nil {
		completionErr = s.server.store.updateObservedAccount(current, func(accounts []Account) []Account {
			for i := range accounts {
				if accountEmailKey(accounts[i].Email) == email && accounts[i].AccessToken == current.AccessToken &&
					registerCredentialsComplete(accounts[i]) && accounts[i].StatusReason == "" {
					accounts[i].finishAuthorization()
				}
			}
			return accounts
		})
	}
	if completionErr != nil {
		message := completionErr.Error()
		for _, secret := range []string{password, token, current.AccessToken, ptrString(current.MFASecret), ptrString(current.RefreshToken), ptrString(current.IDToken),
			strAny(tokens["refresh_token"], ""), strAny(tokens["id_token"], ""),
			mailbox.Password, mailbox.Token, mailbox.RefreshToken} {
			if secret != "" {
				message = strings.ReplaceAll(message, secret, "[redacted]")
			}
		}
		if session != nil {
			message = redactProxyTransportError(errors.New(message), session.proxyURL).Error()
		}
		message = truncateText(message, 500)
		_ = s.recordRecoveryEmail(email, "注册成功，凭据待补全: "+message)
		s.appendLog(fmt.Sprintf("[任务%d] %s 已注册，密码/2FA 待补全（不计注册失败）: %s", index, email, message), "yellow")
		if repairing, _ := ctx.Value(registerCredentialRepairKey{}).(bool); repairing {
			return &registerCredentialCompletionError{
				message: "账号已注册、令牌已保存，凭据补全未完成: " + message,
				cause:   completionErr,
			}
		}
		// No replay or loss of a successfully saved token on cancellation.
		return nil
	}
	s.server.clearCompletedRegisterRecovery(s.accountsForEmail(email))
	s.refreshRegisteredAccountAsync(ctx, current.AccessToken, email, index)
	s.appendLog(fmt.Sprintf("[任务%d] %s 密码和 2FA 已补全并保存", index, email), "green")
	return nil
}

func (s *registerService) accountsForEmail(email string) []Account {
	if s == nil || s.server == nil || s.server.store == nil {
		return nil
	}
	items, _ := s.server.store.selectedAccounts(context.Background(), []string{normalizeAccountEmail(email)})
	return items
}

func (s *registerService) importRegisterAccount(rec map[string]any) error {
	if s == nil || s.server == nil || s.server.store == nil {
		return errors.New("account store unavailable")
	}
	token := strings.TrimSpace(strAny(rec["access_token"], strAny(rec["accessToken"], "")))
	if token == "" {
		return errors.New("access token missing")
	}
	source := strings.TrimSpace(strAny(rec["source_type"], "web"))
	if source == "" {
		source = "web"
	}
	next := accountFromRecord(token, source, rec)
	err := s.server.store.updateIdentities([]Account{next}, func(accounts []Account) []Account {
		for i, account := range accounts {
			if accountEmailKey(account.Email) != "" && accountEmailKey(account.Email) == accountEmailKey(next.Email) {
				// Recheck the current row under lock: registration defaults are
				// not evidence that an existing restriction or factor changed.
				if account.Status == AccountDisabled || account.Status == AccountBanned {
					next.Status = account.Status
				}
				if account.PasswordStatus == "confirmed" && ptrString(account.Password) != "" && ptrString(next.Password) == ptrString(account.Password) {
					next.PasswordStatus = "confirmed"
				}
				if account.MFAStatus == "enabled" && ptrString(account.MFASecret) != "" && next.MFAStatus != "enabled" {
					next.MFASecret, next.MFAStatus = account.MFASecret, account.MFAStatus
				}
				account.AccessToken = token
				mergeAccount(&account, next)
				accounts[i] = account
				return accounts
			}
		}
		return append(accounts, next)
	})
	if err != nil {
		return err
	}
	return nil
}

// Durable token import is the registration success boundary. Password, MFA,
// quota and promo refresh are follow-up work and never delay that counter.
func (s *registerService) refreshRegisteredAccountAsync(_ context.Context, accessToken, email string, index int) {
	if s.server == nil || s.server.store == nil || strings.TrimSpace(accessToken) == "" {
		return
	}
	go func() {
		// Registration/repair jobs are cancelled as soon as their workers drain.
		// The account is already persisted at this point, so its quota and promo
		// refresh must have an independent bounded context instead of inheriting
		// the completed job's cancellation.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		current, ok, err := s.server.store.resolveAccount(Account{Email: &email, AccessToken: accessToken})
		if err != nil || !ok || current.AccessToken != accessToken {
			return
		}
		if err := s.server.refreshAccountInfo(ctx, current); err != nil {
			s.appendLog(fmt.Sprintf("[任务%d] %s 账号已保存，后台刷新状态暂未成功: %s", index, email, accountFailureReason(err)), "yellow")
			return
		}
		if account, ok, _ := s.server.store.AccountByID(current.ID); ok {
			label := firstNonEmpty(account.TrialPromoLabel, "未判定")
			s.appendLog(fmt.Sprintf("[任务%d] %s 优惠检查: %s", index, email, label), "yellow")
		}
	}()
}

func (s *registerService) completeRecoveredRegisterAccount(ctx context.Context, provider registerProvider, mailbox *registerMailbox, password string, tokens map[string]any, index int) error {
	return s.saveRegisteredAccountAndCompleteCredentials(ctx, provider, mailbox, password, tokens, index)
}

package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Keep the candidate and original mailbox before the first email-only attempt.
// The shared repair coordinator persists tokens before adding the password and
// enables MFA only after a password operation has actually succeeded.
func (s *registerService) registerWithDeferredPassword(ctx context.Context, provider registerProvider, mailbox *registerMailbox, password string, index int) error {
	email := mailbox.Address
	if err := s.savePendingPassword(email, password, "验证码注册，密码待添加"); err != nil {
		return fmt.Errorf("保存待添加密码失败: %w", err)
	}
	if err := s.savePendingMailbox(email, mailbox); err != nil {
		return fmt.Errorf("保存注册接续邮箱失败: %w", err)
	}
	if err := s.recordRecoveryEmail(email, "验证码注册，待完成资料、密码和 2FA"); err != nil {
		return fmt.Errorf("保存注册接续状态失败: %w", err)
	}
	s.appendLog(fmt.Sprintf("[任务%d] %s 未提供注册密码页，先完成邮箱验证与账号资料，再添加密码和 2FA", index, email), "yellow")
	err := s.resumePendingRegisterAccount(ctx, provider, mailbox, password, index)
	proxyURL := ""
	if session, ok := provider.Session().(*registerSession); ok {
		proxyURL = session.proxyRoute.URL
	}
	return s.recordRegistrationContinuationFailure(mailbox, password, proxyURL, err)
}

func (s *registerService) recordRegistrationContinuationFailure(mailbox *registerMailbox, password, proxyURL string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	message := err.Error()
	for _, secret := range []string{password, mailbox.Password, mailbox.Token, mailbox.RefreshToken, proxyURL} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	step := truncateText(message, 500)
	reason := accountErrorReason(err)
	switch reason {
	case reasonDeactivated:
		step = "account_deactivated: " + reason.label()
	case reasonIdentity:
		step = "identity_verification: " + reason.label()
	}
	if saveErr := s.recordRecoveryEmail(mailbox.Address, step); saveErr != nil {
		return fmt.Errorf("%s；保存接续状态失败: %w", message, saveErr)
	}
	if reason == reasonDeactivated && s.server != nil && s.server.store != nil {
		if saveErr := s.server.archiveBannedRegistration(mailbox.Address); saveErr != nil {
			return fmt.Errorf("%s；封号归档失败: %w", message, saveErr)
		}
		s.appendLog(mailbox.Address+" 已归入号池封号，停止重试", "yellow")
	}
	return errors.New(message)
}

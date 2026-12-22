package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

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

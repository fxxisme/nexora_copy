package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const registerMailboxReleaseTimeout = 10 * time.Second

func (s *registerService) registrationMailboxInUse(email string) (bool, error) {
	if s.server == nil || s.server.store == nil {
		return false, nil
	}
	account, found, err := s.server.store.AccountByEmail(email)
	return found && (strings.TrimSpace(account.AccessToken) != "" || account.Status == AccountBanned), err
}

func (s *registerService) registerClaimCheckpoint(email string) (mailbox registerMailbox, banned, exists bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := normalizeAccountEmail(email)
	for _, item := range s.cfg.PendingPasswords {
		if normalizeAccountEmail(item.Email) != key {
			continue
		}
		if item.Mailbox != nil {
			mailbox = *item.Mailbox
		}
		banned, exists = pendingRegisterStatus(item.State) == bannedRegistration, true
		break
	}
	for _, item := range s.cfg.RecoveryEmails {
		if normalizeAccountEmail(item.Email) == key {
			banned = banned || pendingRegisterStatus(item.Step) == bannedRegistration
			exists = true
			break
		}
	}
	mailbox.Address = key
	return mailbox, banned, exists
}

func (s *registerService) rememberRegisterClaim(mailbox *registerMailbox, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	claimed := *mailbox
	claimed.Extra = maps.Clone(mailbox.Extra)
	s.cfg.PendingPasswords = append(s.cfg.PendingPasswords, registerPendingPassword{
		Email: normalizeAccountEmail(mailbox.Address), Password: password, PasswordStatus: "unverified",
		State: "已领取邮箱，尚未取得令牌", UpdatedAt: nowISO(), Mailbox: &claimed,
	})
	return s.saveLocked()
}

func (s *registerService) clearFailedRegisterCheckpoint(email string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := normalizeAccountEmail(email)
	passwords, recovery := s.cfg.PendingPasswords, s.cfg.RecoveryEmails
	s.cfg.PendingPasswords = slices.DeleteFunc(slices.Clone(passwords), func(item registerPendingPassword) bool {
		return normalizeAccountEmail(item.Email) == key
	})
	s.cfg.RecoveryEmails = slices.DeleteFunc(slices.Clone(recovery), func(item registerRecoveryEmail) bool {
		return normalizeAccountEmail(item.Email) == key
	})
	if len(passwords) == len(s.cfg.PendingPasswords) && len(recovery) == len(s.cfg.RecoveryEmails) {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		s.cfg.PendingPasswords, s.cfg.RecoveryEmails = passwords, recovery
		return err
	}
	return nil
}

// Called under the email recovery lock. Keep the claim checkpoint if release
// fails so maintenance can try again after a provider outage or restart.
func (s *registerService) discardUnregisteredMailbox(ctx context.Context, cfg RegisterConfig, mailbox *registerMailbox, provider registerProvider, banned bool) error {
	email := normalizeAccountEmail(mailbox.Address)
	if banned {
		if s.server == nil || s.server.store == nil {
			return errors.New("账号库不可用，无法归档封号")
		}
		if err := s.recordRecoveryEmail(email, "account_deactivated: "+reasonDeactivated.label()); err != nil {
			return err
		}
		if err := s.server.archiveBannedRegistration(email); err != nil {
			return err
		}
		return s.clearFailedRegisterCheckpoint(email)
	}
	if held, err := s.registrationMailboxInUse(email); err != nil || held {
		return err
	}
	kind := registerMailboxPoolKind(mailbox)
	if provider == nil {
		if err := s.releaseStoredRegisterMailbox(ctx, cfg, mailbox, kind); err != nil {
			return err
		}
	} else if err := provider.ReleaseMailbox(ctx, mailbox); err != nil {
		return err
	}
	if err := s.clearFailedRegisterCheckpoint(email); err != nil {
		return err
	}
	if kind == "icloud_api" || kind == "outlook_token" {
		s.appendLog("注册未完成，邮箱占用已解除["+email+"]", "yellow")
	}
	return nil
}

func registerMailboxPoolKind(mailbox *registerMailbox) string {
	if mailbox.Provider == "" && strings.HasSuffix(normalizeAccountEmail(mailbox.Address), "@icloud.com") {
		return "icloud_api"
	}
	return mailbox.Provider
}

func (s *registerService) releaseStoredRegisterMailbox(ctx context.Context, cfg RegisterConfig, mailbox *registerMailbox, kind string) error {
	if kind != "icloud_api" && kind != "outlook_token" {
		return nil
	}
	mail := cfg.Mail
	mail.Providers = nil
	index := 0
	for _, entry := range cfg.Mail.Providers {
		if entry == nil || !boolAny(entry["enable"], true) {
			continue
		}
		index++
		entryKind := strings.ToLower(strings.TrimSpace(strAny(entry["type"], "")))
		ref := firstNonEmpty(strAny(entry["provider_ref"], ""), fmt.Sprintf("%s#%d", entryKind, index))
		if entryKind == kind && (mailbox.ProviderRef == "" || mailbox.ProviderRef == ref) {
			mail.Providers = append(mail.Providers, entry)
		}
	}
	if len(mail.Providers) != 1 {
		return errors.New("无法唯一确定原邮箱提供方")
	}
	// Outlook release changes local pool state only.
	var route proxyRoute
	if kind == "icloud_api" && mail.APIUseRegisterProxy {
		var err error
		route, err = s.resolveRegisterTaskProxy(ctx, cfg)
		if err != nil {
			return err
		}
		defer route.release()
	}
	provider, err := s.createProviderWithProxy(mail, route.URL)
	if err != nil {
		return err
	}
	defer provider.Close()
	return provider.ReleaseMailbox(ctx, mailbox)
}

func (s *Server) cleanupUnregisteredMailboxes(ctx context.Context) {
	svc := s.register
	cfg := svc.snapshot()
	for email := range registerRecoveryStatesFrom(cfg) {
		if ctx.Err() != nil {
			return
		}
		if !validAccountEmail(email) || svc.registrationActive(email) {
			continue
		}
		lockCtx, cancelLock := context.WithTimeout(ctx, 100*time.Millisecond)
		unlock, err := s.accountRecoveryLocks.acquire(lockCtx, accountOperationKey(email, ""))
		cancelLock()
		if err != nil {
			continue
		}
		mailbox, banned, exists := svc.registerClaimCheckpoint(email)
		if exists {
			releaseCtx, cancel := context.WithTimeout(ctx, registerMailboxReleaseTimeout)
			err = svc.discardUnregisteredMailbox(releaseCtx, cfg, &mailbox, nil, banned)
			cancel()
		}
		unlock()
		if err != nil && ctx.Err() == nil {
			svc.appendLog("邮箱清理失败["+email+"]: "+err.Error(), "red")
		}
	}
}

func (s *Server) runRegisterMailboxCleanup(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		s.cleanupUnregisteredMailboxes(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

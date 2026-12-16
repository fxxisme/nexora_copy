package app

import (
	"errors"
	"strings"
	"testing"
)

func TestLegacyRegistrationTokensEnterPoolWithoutCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, token                         string
		status                              AccountStatus
		step                                string
		wantStatus                          AccountStatus
		registered, wantRegistered, serving bool
	}{
		{"credential-failed", "saved-token", "abnormal", "邮箱登录成功，但密码尚未确认: context deadline exceeded", "active", false, true, true},
		{"mfa-failed", "saved-token", "abnormal", "2FA 未完成: EOF", "active", false, true, true},
		{"already-normal", "saved-token", "active", "密码和 2FA 待完成", "active", false, true, true},
		{"blank-token", " \t", "abnormal", "等待邮箱验证码超时", "abnormal", false, false, false},
		{"banned", "saved-token", "banned", "密码和 2FA 待完成", "banned", false, true, false},
		{"disabled", "saved-token", "disabled", "密码和 2FA 待完成", "disabled", false, true, false},
		{"invalid-token", "saved-token", "abnormal", "校验现有登录会话失败: HTTP 401", "abnormal", false, true, false},
		{"identity", "saved-token", "abnormal", "当前步骤 /verify-your-identity", "abnormal", false, true, false},
		{"deactivated", "saved-token", "abnormal", "HTTP 403 code=account_deactivated", "abnormal", false, true, false},
		{"subsequent-failure", "saved-token", "abnormal", "密码和 2FA 待完成", "abnormal", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email, password := "partial@example.com", "candidate"
			group, err := s.store.SaveAccountGroup(accountGroupInput{Name: "preserved-group"})
			if err != nil {
				t.Fatal(err)
			}
			before := Account{
				Email: &email, AccessToken: tc.token, Status: tc.status, SourceType: "web",
				Password: &password, PasswordStatus: "unverified", MFAStatus: "pending",
				RegistrationCompleted: tc.registered, GroupID: group.ID, Quota: 4, Success: 7,
			}
			if err := s.store.SaveAccounts([]Account{before}); err != nil {
				t.Fatal(err)
			}
			if err := s.register.savePendingPassword(" PARTIAL@example.com ", password, tc.step); err != nil {
				t.Fatal(err)
			}
			if err := s.register.recordRecoveryEmail(email, tc.step); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
					t.Fatal(err)
				}
			}
			reloaded := &Server{store: s.store, register: newRegisterService(t.TempDir(), s.store)}
			got := reloaded.store.LoadAccounts()
			if len(got) != 1 || got[0].Status != tc.wantStatus || got[0].RegistrationCompleted != tc.wantRegistered {
				t.Fatal("legacy registration was not reconciled into the expected pool state")
			}
			if got[0].AccessToken != tc.token || ptrString(got[0].Password) != password || got[0].GroupID != group.ID ||
				got[0].Quota != 4 || got[0].Success != 7 || got[0].PasswordStatus != "unverified" || got[0].MFAStatus != "pending" ||
				!reloaded.hasRegisterRecovery(got[0]) {
				t.Fatal("migration changed credentials, usage or repair metadata")
			}
			pool := newAccountPool(&Config{})
			_, err = pool.pickTextToken(got, "")
			if (err == nil) != tc.serving {
				t.Fatal("credential state incorrectly controlled pool eligibility")
			}
			if tc.serving {
				if reloaded.pendingRepairCount() != 1 || len(accountRepairTargets(got, nil)) != 1 ||
					len(reloaded.pendingRegisterAccounts()) != 0 {
					t.Fatal("pooled account lost its repair target or was duplicated as tokenless")
				}
				// A later invalid-token response must survive reconciliation.
				if err := s.recordObservedFailure(s.store.LoadAccounts()[0], errors.New("HTTP 401 token_invalidated")); err != nil {
					t.Fatal(err)
				}
				if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
					t.Fatal(err)
				}
				if s.store.LoadAccounts()[0].Status != "abnormal" {
					t.Fatal("reconciliation revived a subsequently invalidated token")
				}
			}
		})
	}
}

func TestUnrelatedAbnormalAccountIsNotPromoted(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "unrelated@example.com"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "saved-token", Email: &email, Status: "abnormal"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.register.recordRecoveryEmail("different@example.com", "密码和 2FA 待完成"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
		t.Fatal(err)
	}
	got := s.store.LoadAccounts()[0]
	if got.Status != "abnormal" || got.RegistrationCompleted {
		t.Fatal("unrelated abnormal account was treated as a partial registration")
	}
}

func TestBannedPendingBecomeTokenlessPoolRecords(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	for _, email := range []string{"first@example.com", "second@example.com"} {
		if err := s.register.recordRecoveryEmail(email, "account_deactivated"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.register.recordRecoveryEmail("pending@example.com", "等待验证码"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
			t.Fatal(err)
		}
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 2 {
		t.Fatalf("pool rows=%d", len(accounts))
	}
	for _, a := range accounts {
		if a.Status != "banned" || a.AccessToken != "" {
			t.Fatal("invalid banned record")
		}
	}
	if p := s.pendingRegisterAccountsFrom(accounts); len(p) != 1 || p[0].Email != "pending@example.com" {
		t.Fatal("unexpected pending records")
	}
}

func TestRepairFailureArchivesBeforeNextAttempt(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	mailbox := &registerMailbox{Address: "terminal@example.com"}
	for range 2 {
		err := s.register.recordRegistrationContinuationFailure(mailbox, "", "", errors.New("account_deactivated"))
		if err == nil {
			t.Fatal("expected original failure")
		}
	}
	rows := s.store.LoadAccounts()
	if len(rows) != 1 || rows[0].Status != "banned" || rows[0].AccessToken != "" {
		t.Fatal("terminal result not archived immediately")
	}
	if len(s.pendingRegisterAccounts()) != 0 || len(accountRepairTargets(rows, nil)) != 0 {
		t.Fatal("terminal result was queued again")
	}
	if err := s.repairPendingRegistration(t.Context(), mailbox.Address); err == nil || !strings.Contains(err.Error(), "已进入号池") {
		t.Fatalf("queued repair was not skipped: %v", err)
	}
}

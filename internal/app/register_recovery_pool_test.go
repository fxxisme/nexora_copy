package app

import (
	"errors"
	"testing"
)

func TestLegacyRegistrationTokensEnterPoolWithoutCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, token, status, step, wantStatus string
		registered, wantRegistered, serving   bool
	}{
		{"credential-failed", "saved-token", "异常", "邮箱登录成功，但密码尚未确认: context deadline exceeded", "正常", false, true, true},
		{"mfa-failed", "saved-token", "异常", "2FA 未完成: EOF", "正常", false, true, true},
		{"already-normal", "saved-token", "正常", "密码和 2FA 待完成", "正常", false, true, true},
		{"blank-token", " \t", "异常", "等待邮箱验证码超时", "异常", false, false, false},
		{"banned", "saved-token", "封号", "密码和 2FA 待完成", "封号", false, true, false},
		{"disabled", "saved-token", "禁用", "密码和 2FA 待完成", "禁用", false, true, false},
		{"invalid-token", "saved-token", "异常", "校验现有登录会话失败: HTTP 401", "异常", false, true, false},
		{"identity", "saved-token", "异常", "当前步骤 /verify-your-identity", "异常", false, true, false},
		{"deactivated", "saved-token", "异常", "HTTP 403 code=account_deactivated", "异常", false, true, false},
		{"subsequent-failure", "saved-token", "异常", "密码和 2FA 待完成", "异常", true, true, false},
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
				if err := s.recordReLoginFailure(tc.token, errors.New("HTTP 401 token_invalidated")); err != nil {
					t.Fatal(err)
				}
				if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
					t.Fatal(err)
				}
				if s.store.LoadAccounts()[0].Status != "异常" {
					t.Fatal("reconciliation revived a subsequently invalidated token")
				}
			}
		})
	}
}

func TestUnrelatedAbnormalAccountIsNotPromoted(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "unrelated@example.com"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "saved-token", Email: &email, Status: "异常"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.register.recordRecoveryEmail("different@example.com", "密码和 2FA 待完成"); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRegisterRecoveryAccounts(); err != nil {
		t.Fatal(err)
	}
	got := s.store.LoadAccounts()[0]
	if got.Status != "异常" || got.RegistrationCompleted {
		t.Fatal("unrelated abnormal account was treated as a partial registration")
	}
}

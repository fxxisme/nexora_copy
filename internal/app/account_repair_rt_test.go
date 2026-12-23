package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	http "github.com/bogdanfinn/fhttp"
)

func TestRepairRTUnifiedPendingAndFinalResults(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			s := importSafetyServer(t, backend, "")
			rt := "private-refresh-fixture"
			rows := []Account{
				{AccessToken: "missing", Status: AccountActive},
				{AccessToken: "invalid", Status: AccountActive, RefreshToken: &rt},
				{AccessToken: "retry", Status: AccountActive, RefreshToken: &rt},
				{AccessToken: "saved", Status: AccountActive, RefreshToken: &rt},
				{AccessToken: "limited", Status: AccountLimited},
				{AccessToken: "ignored", Status: AccountDisabled},
				{AccessToken: "banned", Status: AccountBanned},
				{AccessToken: "incomplete", Status: AccountActive, RegistrationCompleted: true},
			}
			for i := range rows {
				email := rows[i].AccessToken + "@example.com"
				rows[i].Email = &email
			}
			if err := s.store.SaveAccounts(rows); err != nil {
				t.Fatal(err)
			}
			rows = s.store.LoadAccounts()
			for i, issue := range map[int]string{1: rtIssueInvalid, 2: rtIssueRetry} {
				if err := s.store.recordRefreshTokenIssue(rows[i], issue, ""); err != nil {
					t.Fatal(err)
				}
			}
			rows = s.store.LoadAccounts()
			if targets := accountRepairTargets(rows, nil); len(targets) != 2 || targets[0].email != "invalid@example.com" || targets[1].email != "incomplete@example.com" || s.pendingRepairCount() != len(targets) {
				t.Fatalf("pending and selected accounts disagree before repair: targets=%v count=%d", targets, s.pendingRepairCount())
			}
			// Simulate selections that became active before their worker started.
			// Quota verification succeeds, but cannot prove RT validity.
			selected := rows[:4]
			for i := range selected {
				selected[i].Status = AccountAbnormal
			}
			id, err := s.accountRepairJobs.create(len(selected))
			if err != nil {
				t.Fatal(err)
			}
			s.runAccountRepairJob(t.Context(), id, selected, nil)
			p, ok := s.accountRepairJobs.get(id)
			if !ok || !p.Done || p.Processed != 4 || p.Refreshed != 2 || p.Partial != 1 || p.Failed != 1 || len(p.Errors) != 1 {
				t.Fatalf("incorrect repair totals: %+v", p)
			}
			got := map[string]string{}
			for _, item := range p.PartialItems {
				got[item.Account] = item.Code
			}
			if len(got) != 1 || got["retry@example.com"] != "rt_retry" {
				t.Fatalf("wrong partial outcomes: %v", got)
			}
			stats := s.register.snapshotForAPI().Stats
			if stats.PendingRepair != 1 || len(accountRepairTargets(s.store.LoadAccounts(), nil)) != 1 {
				t.Fatalf("expected only incomplete registration work after automatic RT recovery: %+v", stats)
			}
			for health, count := range map[string]int{"rt_missing_or_invalid": 4, "rt_retry": 1} {
				page, err := s.store.accountPage(t.Context(), accountPageQuery{Health: health, Compact: true, SkipStats: true})
				if err != nil || page["total"] != count {
					t.Fatalf("filter %s: total=%v err=%v", health, page["total"], err)
				}
				data, err := json.Marshal(page)
				if err != nil || strings.Contains(string(data), rt) {
					t.Fatal("compact filter exposed the refresh token")
				}
			}
			fresh := "replacement"
			if err := s.store.UpdateAccountByID(rows[1].ID, func(a []Account) []Account {
				a[0].RefreshToken = &fresh
				return a
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.recordRefreshTokenIssue(rows[1], rtIssueInvalid, ""); err != nil {
				t.Fatal(err)
			}
			current, ok, err := s.store.AccountByID(rows[1].ID)
			if err != nil || !ok || repairTokenStatus(rows[1], current) != repairRTUpdated || s.register.snapshotForAPI().Stats.PendingRepair != 1 {
				t.Fatal("an old failure masked the replacement RT", err)
			}
			importSafetyResult(t, s, importSafetyRequest(s, "compact=1", `{"account_records":[{"email":"missing@example.com","accessToken":"missing","refreshToken":"replacement"}]}`))
			if s.pendingRepairCount() != 1 {
				t.Fatal("reimport did not remove the RT-only item from pending repairs")
			}
			importSafetyResult(t, s, importSafetyRequest(s, "compact=1", `{"account_records":[{"email":"incomplete@example.com","access_token":"incomplete","refresh_token":"replacement"}]}`))
			if s.pendingRepairCount() != 1 {
				t.Fatal("RT replacement erased outstanding registration work")
			}
			s.register.markRegistrationActive("incomplete@example.com")
			if s.pendingRepairCount() != 0 {
				t.Fatal("in-flight registration was also counted as a repair")
			}
		})
	}
}

func TestRepairMissingRTEntersAuthorizationFlow(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email, password, mfa := "local-only@example.com", "fixture-password", "fixture-mfa"
	account := Account{
		Email: &email, AccessToken: "fixture-at", Status: AccountActive, RegistrationCompleted: true,
		Password: &password, PasswordStatus: "confirmed", MFASecret: &mfa, MFAStatus: "enabled",
	}
	if err := s.store.SaveAccounts([]Account{account}); err != nil {
		t.Fatal(err)
	}
	targets := accountRepairTargets(s.store.LoadAccounts(), nil)
	if len(targets) != 1 || targets[0].rtOnly() {
		t.Fatal("missing RT was incorrectly treated as a local-only repair")
	}
	if !accountNeedsRefreshTokenRepair(targets[0].account) {
		t.Fatal("missing RT was not classified for automatic reauthorization")
	}
}

func TestRepairRTNetworkFailureAndRecovery(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	rt, email := "original-rt", "retry@example.com"
	if err := s.store.SaveAccounts([]Account{{AccessToken: "access", Email: &email, RefreshToken: &rt}}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.accountLoginClientFactory = func(context.Context, Account) (*UpstreamClient, error) {
		return &UpstreamClient{client: upstreamDoerFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, context.DeadlineExceeded
			}
			return upstreamTestResponse(200, `{"access_token":"access"}`), nil
		})}, nil
	}
	before := s.store.LoadAccounts()[0]
	if _, err := s.refreshObservedOAuth(t.Context(), before, "https://example.invalid"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expected a simulated timeout")
	}
	after := s.store.LoadAccounts()[0]
	if ptrString(after.RefreshToken) != rt || after.RefreshTokenIssue != rtIssueRetry || s.register.snapshotForAPI().Stats.PendingRepair != 0 {
		t.Fatal("network failure should retain the RT for recheck")
	}
	if _, err := s.refreshObservedOAuth(t.Context(), after, "https://example.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.recordRefreshTokenIssue(before, rtIssueInvalid, ""); err != nil {
		t.Fatal(err)
	}
	current := s.store.LoadAccounts()[0]
	if ptrString(current.RefreshToken) != rt || repairTokenStatus(after, current) != repairRTRefreshed {
		t.Fatal("a successful renewal without rotation must clear the previous issue")
	}
}

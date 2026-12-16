package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func deliverRegistrationFixture(s *Server, body, key string) *httptest.ResponseRecorder {
	return sendRegistrationDeliveryFixture(s, http.MethodPost, "["+body+"]", key, "fixture-registration")
}

func sendRegistrationDeliveryFixture(s *Server, method, body, key, idempotencyKey string) *httptest.ResponseRecorder {
	if s.mux == nil {
		s.mux = http.NewServeMux()
		s.routes()
	}
	req := httptest.NewRequest(method, "/api/accounts/sends", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Nexora-Event", "registration.completed")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	response := httptest.NewRecorder()
	s.mux.ServeHTTP(response, req)
	return response
}

func TestRegistrationDeliveryPreservesCredentialsAndUpdatesByEmail(t *testing.T) {
	for _, source := range []string{"web", "codex"} {
		t.Run(source, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			group, err := s.store.SaveAccountGroup(accountGroupInput{Name: "preserved"})
			if err != nil {
				t.Fatal(err)
			}
			email := "DELIVERED@example.com"
			if err := s.store.SaveAccounts([]Account{{
				Email: &email, AccessToken: "old-token", GroupID: group.ID, Proxy: "direct",
				Status: "active", Quota: 4, Success: 7, Fail: 2,
			}}); err != nil {
				t.Fatal(err)
			}
			for _, token := range []string{"delivered-token", "rotated-token", "rotated-token"} {
				body, _ := json.Marshal(map[string]string{
					"registrationId": "fixture-registration", "email": " delivered@Example.com ",
					"password": "fixture-password", "mfaSecret": "fixture-mfa",
					"accessToken": token, "refreshToken": "fixture-rt", "sourceType": source,
				})
				response := deliverRegistrationFixture(s, string(body), s.cfg.AuthKey)
				if response.Code != http.StatusOK {
					t.Fatalf("delivery status=%d body=%s", response.Code, response.Body.String())
				}
				for _, secret := range []string{token, "fixture-password", "fixture-mfa", "fixture-rt"} {
					if strings.Contains(response.Body.String(), secret) {
						t.Fatal("delivery acknowledgement exposed credentials")
					}
				}
				accounts := s.store.LoadAccounts()
				if len(accounts) != 1 {
					t.Fatal("rotated token or repeated delivery created a duplicate")
				}
				a := accounts[0]
				if a.AccessToken != token || accountEmailKey(a.Email) != "delivered@example.com" ||
					ptrString(a.Password) != "fixture-password" || ptrString(a.MFASecret) != "fixture-mfa" ||
					ptrString(a.RefreshToken) != "fixture-rt" || a.SourceType != source ||
					a.PasswordStatus != "confirmed" || a.MFAStatus != "enabled" {
					t.Fatal("delivery lost completed credentials or source")
				}
				if a.GroupID != group.ID || a.Proxy != "direct" || a.Quota != 4 || a.Success != 7 || a.Fail != 2 {
					t.Fatal("delivery overwrote existing account management data")
				}
			}
		})
	}
}

func TestRegistrationDeliveryAddsCompletedAccountAndClearsRecovery(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	email := "delivered@example.com"
	if err := s.register.savePendingPassword(email, "candidate", "pending"); err != nil {
		t.Fatal(err)
	}
	if err := s.register.recordRecoveryEmail(email, "pending"); err != nil {
		t.Fatal(err)
	}
	body := `{"registrationId":"fixture-registration","email":"delivered@example.com","password":"fixture-password","mfaSecret":"fixture-mfa","accessToken":"delivered-token","sourceType":"web"}`
	response := deliverRegistrationFixture(s, body, s.cfg.AuthKey)
	if response.Code != http.StatusOK {
		t.Fatalf("new account delivery status=%d", response.Code)
	}
	accounts := s.store.LoadAccounts()
	if len(accounts) != 1 || accounts[0].Status != "active" || !accounts[0].ImageQuotaUnknown ||
		s.register.hasRecoveryEmail(email) || s.register.pendingPasswordForEmail(email) != "" {
		t.Fatal("completed account was not persisted or recovery was retained")
	}
}

func TestRegistrationDeliveryRejectsInvalidOrUnauthorizedPayload(t *testing.T) {
	base := map[string]string{
		"registrationId": "fixture-registration", "email": "delivered@example.com",
		"password": "fixture-password", "mfaSecret": "fixture-mfa", "accessToken": "fixture-token",
	}
	for _, field := range []string{"registrationId", "email", "accessToken", "sourceType", "unauthorized"} {
		t.Run(field, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			input := make(map[string]string)
			for k, v := range base {
				input[k] = v
			}
			key, want := s.cfg.AuthKey, http.StatusBadRequest
			switch field {
			case "sourceType":
				input[field] = "unsupported"
			case "unauthorized":
				key, want = "invalid-key", http.StatusUnauthorized
			default:
				delete(input, field)
			}
			body, _ := json.Marshal(input)
			response := deliverRegistrationFixture(s, string(body), key)
			if response.Code != want || len(s.store.LoadAccounts()) != 0 {
				t.Fatalf("invalid delivery changed pool: status=%d want=%d", response.Code, want)
			}
		})
	}
	s := pendingRecoveryTestServer(t)
	email := "different@example.com"
	if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "fixture-token"}}); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(base)
	response := deliverRegistrationFixture(s, string(body), s.cfg.AuthKey)
	if response.Code != http.StatusOK || len(s.store.LoadAccounts()) != 2 ||
		ptrString(s.store.LoadAccounts()[0].Email) != email {
		t.Fatal("delivery reassigned another mailbox's token")
	}
}

func TestRegistrationDeliveryAcceptsTokenBeforeOptionalCredentials(t *testing.T) {
	for _, source := range []string{"web", "codex"} {
		t.Run(source, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email := "delivered@example.com"
			if err := s.register.recordRecoveryEmail(email, "密码和 2FA 待补全"); err != nil {
				t.Fatal(err)
			}
			input := map[string]string{
				"registrationId": "fixture-registration", "email": email, "sourceType": source,
				"accessToken": "delivered-token", "refreshToken": "delivered-refresh",
			}
			for step := range 5 {
				switch step {
				case 1:
					input["password"], input["accessToken"] = "accepted-password", "password-token"
				case 2:
					delete(input, "password")
					input["mfaSecret"] = "accepted-mfa"
				case 3:
					delete(input, "mfaSecret")
					input["password"], input["mfaSecret"] = " \t", " \t"
				case 4:
					delete(input, "password")
					delete(input, "mfaSecret")
				}
				body, _ := json.Marshal(input)
				response := deliverRegistrationFixture(s, string(body), s.cfg.AuthKey)
				if response.Code != http.StatusOK {
					t.Fatalf("delivery step %d rejected: status=%d", step, response.Code)
				}
				for _, secret := range []string{"delivered-token", "password-token", "delivered-refresh", "accepted-password", "accepted-mfa"} {
					if strings.Contains(response.Body.String(), secret) {
						t.Fatal("delivery response leaked credentials")
					}
				}
				accounts := s.store.LoadAccounts()
				if len(accounts) != 1 {
					t.Fatal("credential supplementation duplicated the email")
				}
				a := accounts[0]
				if a.Status != "active" || !a.RegistrationCompleted || !a.ImageQuotaUnknown || a.SourceType != source ||
					a.AccessToken != input["accessToken"] || ptrString(a.RefreshToken) != "delivered-refresh" {
					t.Fatal("partial delivery lost the registered account")
				}
				if step == 0 && (a.Password != nil || a.PasswordStatus != "unverified" || a.MFASecret != nil || a.MFAStatus != "pending") {
					t.Fatal("token-only delivery fabricated completed credentials")
				}
				if step >= 1 && (ptrString(a.Password) != "accepted-password" || a.PasswordStatus != "confirmed") {
					t.Fatal("later partial delivery erased the saved password")
				}
				if step >= 2 && (ptrString(a.MFASecret) != "accepted-mfa" || a.MFAStatus != "enabled") {
					t.Fatal("later partial delivery erased the saved MFA secret")
				}
				if (s.pendingRepairCount() == 1) != (step < 2) || (len(accountRepairTargets(accounts, nil)) == 1) != (step < 2) {
					t.Fatal("partial delivery has the wrong credential repair state")
				}
				if step < 2 && !s.register.hasRecoveryEmail(email) {
					t.Fatal("partial delivery cleared unfinished recovery")
				}
				if step >= 2 && s.register.hasRecoveryEmail(email) {
					t.Fatal("completed merged credentials did not clear recovery")
				}
				if len(s.pendingRegisterAccounts()) != 0 {
					t.Fatal("token-bearing delivery duplicated a tokenless pending entry")
				}
				pool := newAccountPool(&Config{})
				if token, err := pool.pickTextToken(accounts, ""); err != nil || token != a.AccessToken {
					t.Fatal("missing optional credentials prevented token use")
				}
			}
		})
	}
}

func TestTokenOnlyDeliveryPreservesExistingManagementAndCredentials(t *testing.T) {
	for _, status := range []AccountStatus{AccountActive, AccountBanned, AccountDisabled, AccountAbnormal} {
		t.Run(string(status), func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			group, err := s.store.SaveAccountGroup(accountGroupInput{Name: "preserved"})
			if err != nil {
				t.Fatal(err)
			}
			email, password, secret := "delivered@example.com", "saved-password", "saved-mfa"
			before := Account{
				Email: &email, AccessToken: "old-token", Password: &password, PasswordStatus: "confirmed",
				MFASecret: &secret, MFAStatus: "enabled", Status: status, SourceType: "web",
				Quota: 4, Success: 7, Fail: 2, GroupID: group.ID, Proxy: "direct",
			}
			if err := s.store.SaveAccounts([]Account{before}); err != nil {
				t.Fatal(err)
			}
			response := deliverRegistrationFixture(s, `{"registrationId":"fixture-registration","email":"DELIVERED@example.com","accessToken":"new-token"}`, s.cfg.AuthKey)
			if response.Code != http.StatusOK {
				t.Fatal("token-only update rejected")
			}
			got := s.store.LoadAccounts()
			if len(got) != 1 || got[0].AccessToken != "new-token" || got[0].Status != status ||
				ptrString(got[0].Password) != password || got[0].PasswordStatus != "confirmed" ||
				ptrString(got[0].MFASecret) != secret || got[0].MFAStatus != "enabled" ||
				got[0].Quota != 4 || got[0].ImageQuotaUnknown || got[0].GroupID != group.ID || got[0].Proxy != "direct" ||
				got[0].Success != 7 || got[0].Fail != 2 || !got[0].RegistrationCompleted {
				t.Fatal("token-only delivery overwrote existing account data")
			}
		})
	}
}

func TestRegistrationDeliveryArrayPersistsTogetherAndDeduplicates(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	items := []registrationDeliveryPayload{
		{RegistrationID: "one", Email: "one@example.com", AccessToken: "token-one"},
		{RegistrationID: "two", Email: "two@example.com", AccessToken: "token-two", Password: "password-two", MFASecret: "mfa-two", SourceType: "codex"},
	}
	for repeat := 0; repeat < 3; repeat++ {
		if repeat == 1 {
			// Account IDs define idempotency independently of array order.
			items[0], items[1] = items[1], items[0]
		}
		if repeat == 2 {
			items[0].AccessToken = "rotated-token"
		}
		body, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		response := sendRegistrationDeliveryFixture(s, http.MethodPost, string(body), s.cfg.AuthKey, registrationDeliveryKey(items))
		if response.Code != http.StatusOK {
			t.Fatalf("array delivery status=%d body=%s", response.Code, response.Body.String())
		}
		var ack struct {
			Success bool `json:"success"`
			Added   int  `json:"added"`
			Updated int  `json:"updated"`
			Items   []struct {
				RegistrationID string `json:"registrationId"`
			} `json:"items"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &ack); err != nil || !ack.Success || len(ack.Items) != 2 {
			t.Fatal("missing array acknowledgement")
		}
		if (repeat == 0 && (ack.Added != 2 || ack.Updated != 0)) || (repeat > 0 && (ack.Added != 0 || ack.Updated != 2)) {
			t.Fatal("duplicate delivery created new accounts")
		}
		accounts := s.store.LoadAccounts()
		if len(accounts) != 2 {
			t.Fatal("array persistence lost accounts or created duplicates")
		}
		for i, item := range items {
			if ack.Items[i].RegistrationID != item.RegistrationID {
				t.Fatal("acknowledgement lost input order or registration IDs")
			}
			if strings.Contains(response.Body.String(), item.AccessToken) {
				t.Fatal("acknowledgement exposed token")
			}
			found := false
			for _, a := range accounts {
				if accountEmailKey(a.Email) == item.Email {
					found = a.AccessToken == item.AccessToken && a.RegistrationCompleted
				}
			}
			if !found {
				t.Fatal("array account was not saved")
			}
		}
	}
}

func TestRegistrationDeliveryRejectsInvalidArrayWithoutPartialWrites(t *testing.T) {
	valid := registrationDeliveryPayload{RegistrationID: "one", Email: "one@example.com", AccessToken: "token-one"}
	for _, kind := range []string{"invalidLast", "duplicateID", "duplicateEmail", "duplicateToken", "foreignToken", "wrongKey", "empty", "null", "object", "oversized", "method"} {
		t.Run(kind, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			email := "existing@example.com"
			if err := s.store.SaveAccounts([]Account{{Email: &email, AccessToken: "existing-token", Status: "active"}}); err != nil {
				t.Fatal(err)
			}
			items := []registrationDeliveryPayload{valid, {RegistrationID: "two", Email: "two@example.com", AccessToken: "token-two"}}
			key, method, want := "", http.MethodPost, http.StatusBadRequest
			switch kind {
			case "invalidLast":
				items[1].AccessToken = ""
			case "duplicateID":
				items[1].RegistrationID = items[0].RegistrationID
			case "duplicateEmail":
				items[1].Email = " ONE@EXAMPLE.COM "
			case "duplicateToken":
				items[1].AccessToken = items[0].AccessToken
				want = http.StatusOK
			case "foreignToken":
				items[1].AccessToken = "existing-token"
				want = http.StatusOK
			case "wrongKey":
				key = "not-the-array-key"
			case "empty":
				items = []registrationDeliveryPayload{}
			case "null":
				items = nil
			case "oversized":
				items = make([]registrationDeliveryPayload, 101)
			case "method":
				method, want = http.MethodGet, http.StatusMethodNotAllowed
			}
			body, _ := json.Marshal(items)
			if kind == "object" {
				body, _ = json.Marshal(valid)
			}
			response := sendRegistrationDeliveryFixture(s, method, string(body), s.cfg.AuthKey, key)
			if response.Code != want {
				t.Fatalf("status=%d want=%d body=%s", response.Code, want, response.Body.String())
			}
			accounts := s.store.LoadAccounts()
			if want == http.StatusOK {
				if len(accounts) != 3 || accountEmailKey(accounts[1].Email) != items[0].Email || accountEmailKey(accounts[2].Email) != items[1].Email {
					t.Fatal("shared token collapsed distinct emails")
				}
				accounts = accounts[:1]
			}
			if len(accounts) != 1 || accountEmailKey(accounts[0].Email) != email || accounts[0].AccessToken != "existing-token" {
				t.Fatal("invalid array partially changed account storage")
			}
		})
	}
}

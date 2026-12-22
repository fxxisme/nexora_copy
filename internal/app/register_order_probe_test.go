package app

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Live probe (not part of the default suite): claims a real mailbox and walks
// the current server-side registration order
// /email-verification -> /create-account/password -> profile, logging every
// response shape so the API path can be reordered with confidence.
// Run with: REGISTER_ORDER_PROBE=1 go test ./internal/app -run TestRegisterOrderProbe -v -count=1
func TestRegisterOrderProbe(t *testing.T) {
	if os.Getenv("REGISTER_ORDER_PROBE") != "1" {
		t.Skip("set REGISTER_ORDER_PROBE=1 to run the live registration order probe")
	}
	raw, err := os.ReadFile("../../data/register.json")
	if err != nil {
		t.Fatalf("read register config: %v", err)
	}
	var cfg RegisterConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse register config: %v", err)
	}
	proxy := strings.TrimSpace(os.Getenv("REGISTER_PROBE_PROXY"))
	if proxy == "" {
		proxy = strings.TrimSpace(cfg.Proxy)
	}
	if proxy == "" {
		proxy = "http://127.0.0.1:7897"
	}
	svc := newRegisterService(t.TempDir())
	provider, err := svc.createProviderWithProxy(cfg.Mail, proxy)
	if err != nil {
		t.Fatalf("create provider failed (%T)", err)
	}
	defer provider.Close()
	mailbox := &registerMailbox{Provider: "probe", Address: "probe@example.invalid"}
	if fixed := strings.TrimSpace(os.Getenv("REGISTER_PROBE_EMAIL")); fixed != "" {
		mailbox.Address = fixed
	} else {
		mailbox, err = provider.CreateMailbox("")
		if err != nil {
			t.Fatalf("claim mailbox failed (%T)", err)
		}
	}
	email := strings.TrimSpace(mailbox.Address)
	password := "Probe!" + randID(6)
	mailbox.CodeNotBefore = time.Now().UTC()
	t.Log("registration probe started")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sess, ok := provider.Session().(*registerSession)
	if !ok {
		t.Fatalf("unexpected session type %T", provider.Session())
	}
	deviceID := uuid4()
	verifier, err := sess.platformAuthorizeForRegistration(ctx, deviceID, email)
	if err != nil {
		t.Fatalf("authorize failed (%T, landing=%q)", err, sess.lastAuthorizeLanding)
	}
	t.Log("[1 authorize] completed")
	// 浏览器实测顺序：email-verification(过场) → 密码页填密码 → email-verification 填码
	if err := sess.registerUser(ctx, deviceID, email, password); err != nil {
		t.Fatalf("registerUser failed (%T)", err)
	}
	t.Log("[2 registerUser] completed")
	if err := sess.sendOTP(ctx, deviceID); err != nil {
		t.Fatalf("sendOTP failed (%T)", err)
	}
	t.Log("[3 sendOTP] accepted")
	code := ""
	if file := strings.TrimSpace(os.Getenv("REGISTER_PROBE_CODE_FILE")); file != "" {
		deadline := time.Now().Add(8 * time.Minute)
		for time.Now().Before(deadline) {
			if data, readErr := os.ReadFile(file); readErr == nil && strings.TrimSpace(string(data)) != "" {
				code = strings.TrimSpace(string(data))
				break
			}
			time.Sleep(3 * time.Second)
		}
		if code == "" {
			t.Fatal("waiting for the code file timed out")
		}
		t.Log("[4 codeFile] code received")
	} else {
		var waitErr error
		code, waitErr = provider.WaitForCode(ctx, mailbox)
		if waitErr != nil {
			t.Fatalf("WaitForCode failed (%T)", waitErr)
		}
		t.Log("[4 waitCode] code received")
	}
	nextURL, err := sess.validateOTP(ctx, deviceID, code)
	if err != nil {
		t.Fatalf("validateOTP failed (%T)", err)
	}
	t.Log("[5 validateOTP] completed")
	if nextURL != "" {
		if err := sess.visitAuthPage(ctx, nextURL, registerAuthBase+"/email-verification"); err != nil {
			t.Fatalf("visitAuthPage failed (%T)", err)
		}
		t.Log("[6 visitAuthPage] ok")
	}
	continueURL, err := sess.createAccount(ctx, deviceID, registerProfileConfig{Name: "Probe User", Birthdate: "1995-06-15"})
	if err != nil {
		t.Fatalf("createAccount failed (%T)", err)
	}
	t.Log("[7 createAccount] completed")
	oauthCode, code := oauthContinueURLFromPayload(map[string]any{"continue_url": continueURL})
	if code == "" {
		t.Fatal("no OAuth code after createAccount")
	}
	tokens, err := sess.exchangeTokens(ctx, verifier, oauthCode)
	if err != nil {
		t.Fatalf("exchangeTokens failed (%T)", err)
	}
	t.Logf("[8 exchangeTokens] has_access=%t has_refresh=%t has_id=%t", tokens["access_token"] != nil, tokens["refresh_token"] != nil, tokens["id_token"] != nil)
}

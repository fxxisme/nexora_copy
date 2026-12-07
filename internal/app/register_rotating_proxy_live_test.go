package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Explicitly requested diagnostics only. Read the saved credentials without
// printing them, use an isolated service, and send only three IP-lookup GETs.
// This does not change the running service or submit an account/OTP request.
func TestLiveRegisterRotatingProxyExit(t *testing.T) {
	if os.Getenv("CHATGPT2API_ROTATING_PROXY_SMOKE") != "1" {
		t.Skip("set CHATGPT2API_ROTATING_PROXY_SMOKE=1 for the requested supplier probe")
	}
	root, _ := filepath.Abs("../..")
	cfg, err := loadConfig(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal("load local service configuration failed")
	}
	request, _ := http.NewRequest("GET", "http://127.0.0.1:3000/api/register", nil)
	request.Header.Set("Authorization", "Bearer "+cfg.AuthKey)
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("read current registration configuration failed")
	}
	defer response.Body.Close()
	var current struct {
		Register RegisterConfig `json:"register"`
	}
	if response.StatusCode != 200 || json.NewDecoder(response.Body).Decode(&current) != nil {
		t.Fatal("read current registration configuration failed")
	}
	raw := strings.ReplaceAll(current.Register.ProxyAPI.Template, "{session}", "existing")
	gateway, err := url.Parse(raw)
	if err != nil || gateway.User == nil || !strings.HasSuffix(gateway.Hostname(), ".1024proxy.io") {
		t.Fatal("saved configuration is not a 1024proxy account/password gateway")
	}
	user, _, _ := strings.Cut(gateway.User.Username(), "-sid-")
	password, present := gateway.User.Password()
	if user == "" || !present || password == "" {
		t.Fatal("saved proxy credentials are incomplete")
	}
	gateway.User = url.UserPassword(user, password)
	service := newRegisterService(t.TempDir())
	service.server = &Server{cfg: cfg}
	service.cfg = current.Register
	service.cfg.ProxyAPI = RegisterProxyAPIConfig{Enabled: true, Mode: "rotating", Template: gateway.String()}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	route, err := service.resolveRegisterTaskProxy(ctx, service.cfg)
	if err != nil {
		t.Fatal("prepare rotating route failed")
	}
	session, err := service.newRegisterTaskSession(route.URL, 20, nil)
	if err != nil {
		t.Fatal("prepare system-to-residential proxy chain failed")
	}
	defer session.close()
	seen := map[string]bool{}
	failed := 0
	for i := 1; i <= 3; i++ {
		session.client.CloseIdleConnections()
		resp, err := session.doBytesOnce(ctx, http.MethodGet, "https://ipinfo.io/ip?check="+randID(8), nil, nil, nil)
		if err != nil {
			failed++
			message := session.diagnoseProxyError(err).Error()
			for _, secret := range []string{password, user, gateway.String()} {
				message = strings.ReplaceAll(message, secret, "[redacted]")
			}
			t.Logf("connection=%d failed=%s detail=%s", i, registerProxyAPIConnectionReason(err), message)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128))
		resp.Body.Close()
		exit := net.ParseIP(strings.TrimSpace(string(body)))
		if readErr != nil || resp.StatusCode != 200 || exit == nil {
			t.Fatalf("rotating connection %d did not return an IP (HTTP %d)", i, resp.StatusCode)
		}
		seen[exit.String()] = true
		t.Logf("connection=%d exit=%s", i, exit)
	}
	t.Logf("connections=3 failed=%d distinct_exits=%d", failed, len(seen))
	if len(seen) == 0 {
		t.Fatal("no rotating connection reached the IP lookup service")
	}
}

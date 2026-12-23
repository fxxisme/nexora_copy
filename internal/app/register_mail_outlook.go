package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type outlookTokenRegisterProvider struct {
	registerProviderBase
	entry       map[string]any
	statePath   string
	store       *Store
	stateMu     *sync.Mutex
	credentials []map[string]string
}

func (p *outlookTokenRegisterProvider) Name() string { return "outlook_token" }

func (p *outlookTokenRegisterProvider) Close() { p.sess.close() }

func (p *outlookTokenRegisterProvider) ReleaseMailbox(_ context.Context, mailbox *registerMailbox) error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	state := map[string]map[string]any{}
	if p.store != nil {
		if err := p.store.LoadDocument("outlook_token_used.json", &state); err != nil {
			return err
		}
	} else {
		state = loadOutlookState(p.statePath)
	}
	key := normalizeAccountEmail(mailbox.Address)
	if strAny(state[key]["state"], "") == "token_invalid" {
		return nil
	}
	delete(state, key)
	if p.store == nil {
		return writeJSONFile(p.statePath, state)
	}
	return p.store.SaveDocument("outlook_token_used.json", state)
}

func (p *outlookTokenRegisterProvider) ensurePool() {
	if p.credentials != nil {
		return
	}
	p.credentials = parseOutlookCredentials(strAny(p.entry["mailboxes"], ""))
}

func (p *outlookTokenRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	p.ensurePool()
	if len(p.credentials) == 0 {
		return nil, errors.New("OutlookToken 邮箱池为空")
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	state := p.loadState()
	var cred map[string]string
	for _, item := range p.credentials {
		if outlookCredentialAvailable(state[strings.ToLower(strings.TrimSpace(item["email"]))]) {
			cred = item
			break
		}
	}
	if cred == nil {
		return nil, fmt.Errorf("OutlookToken 邮箱池暂无可用邮箱（共 %d 个）", len(p.credentials))
	}
	state[strings.ToLower(strings.TrimSpace(cred["email"]))] = map[string]any{"state": "in_use", "reason": "", "updated_at": time.Now().UTC().Format(time.RFC3339Nano)}
	p.saveState(state)
	return &registerMailbox{
		Provider:    p.Name(),
		ProviderRef: strAny(p.entry["provider_ref"], ""),
		Address:     cred["email"],
		Token:       cred["refresh_token"],
		Password:    cred["password"],
		ClientID:    cred["client_id"],
		Label:       strAny(p.entry["label"], ""),
	}, nil
}

func (p *outlookTokenRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	clientID := strings.TrimSpace(mailbox.ClientID)
	refreshToken := strings.TrimSpace(mailbox.Token)
	if clientID == "" || refreshToken == "" {
		return "", errors.New("OutlookToken mailbox 缺少 client_id 或 refresh_token")
	}
	mode := strings.ToLower(strings.TrimSpace(strAny(p.entry["mode"], "graph")))
	if mode != "graph" {
		mode = "graph"
	}
	timeout := 30 * time.Second
	if v := intAny(p.entry["wait_timeout"], 0); v > 0 {
		timeout = time.Duration(v) * time.Second
	}
	interval := 2 * time.Second
	if v := intAny(p.entry["wait_interval"], 0); v > 0 {
		interval = time.Duration(v) * time.Second
	}
	accessToken, err := p.exchangeRefreshToken(clientID, refreshToken, "offline_access https://graph.microsoft.com/Mail.Read")
	if err != nil {
		p.markOutlookState(mailbox.Address, "token_invalid", err.Error())
		return "", err
	}
	deadline := time.Now().Add(timeout)
	lastCount := 0
	lastSkipped := 0
	lastContent := 0
	lastErr := ""
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		items, err := p.readGraphMessages(accessToken)
		if err != nil {
			lastErr = err.Error()
			if !sleepContext(ctx, interval) {
				return "", ctx.Err()
			}
			continue
		}
		lastErr = ""
		lastCount = len(items)
		lastSkipped = 0
		lastContent = 0
		for _, item := range items {
			if messageBeforeCodeBoundary(mailbox, item) {
				lastSkipped++
				continue
			}
			if registerMessageHasContent(item) {
				lastContent++
			}
			code := extractRegisterCode(item)
			if code != "" {
				p.markOutlookState(mailbox.Address, "used", "")
				return code, nil
			}
		}
		if !sleepContext(ctx, interval) {
			return "", ctx.Err()
		}
	}
	parts := []string{fmt.Sprintf("最近轮询邮件%d封", lastCount)}
	if lastSkipped > 0 {
		parts = append(parts, fmt.Sprintf("跳过旧邮件%d封", lastSkipped))
	}
	parts = append(parts, fmt.Sprintf("有内容邮件%d封", lastContent))
	if lastErr != "" {
		parts = append(parts, "最近错误: "+lastErr)
	}
	reason := fmt.Sprintf("等待注册验证码超时（%s）", strings.Join(parts, "，"))
	p.markOutlookState(mailbox.Address, "failed", reason)
	return "", errors.New(reason)
}

func (p *outlookTokenRegisterProvider) exchangeRefreshToken(clientID, refreshToken, scope string) (string, error) {
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("scope", scope)
	req, err := stdhttp.NewRequest(stdhttp.MethodPost, outlookTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", p.sess.userAgent)
	resp, err := p.sess.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("OutlookToken 刷新失败: HTTP %d", resp.StatusCode)
	}
	token := strings.TrimSpace(strAny(out["access_token"], ""))
	if token == "" {
		return "", errors.New("OutlookToken 刷新响应缺少 access_token")
	}
	return token, nil
}

func (p *outlookTokenRegisterProvider) readGraphMessages(accessToken string) ([]map[string]any, error) {
	rawURL := "https://graph.microsoft.com/v1.0/me/messages?$top=10&$orderby=receivedDateTime desc&$select=subject,receivedDateTime,from,body,bodyPreview"
	resp, err := p.sess.do(context.Background(), stdhttp.MethodGet, rawURL, map[string]string{
		"Authorization": "Bearer " + accessToken,
		"Accept":        "application/json",
	}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("OutlookToken Graph 失败: HTTP %d, %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	items := extractMessageItems(data)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, normalizeGraphItem(m))
		}
	}
	return out, nil
}

func (p *outlookTokenRegisterProvider) markOutlookState(address, state, reason string) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	store := p.loadState()
	key := strings.ToLower(strings.TrimSpace(address))
	store[key] = map[string]any{"state": state, "reason": reason, "updated_at": time.Now().UTC().Format(time.RFC3339Nano)}
	p.saveState(store)
}

func (p *outlookTokenRegisterProvider) loadState() map[string]map[string]any {
	if p.store == nil {
		return loadOutlookState(p.statePath)
	}
	state := map[string]map[string]any{}
	_ = p.store.LoadDocument("outlook_token_used.json", &state)
	return state
}

func (p *outlookTokenRegisterProvider) saveState(state map[string]map[string]any) {
	if p.store == nil {
		saveOutlookState(p.statePath, state)
		return
	}
	_ = p.store.SaveDocument("outlook_token_used.json", state)
}

func loadOutlookState(path string) map[string]map[string]any {
	out := map[string]map[string]any{}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

func saveOutlookState(path string, state map[string]map[string]any) {
	_ = writeJSONFile(path, state)
}

func (s *registerService) resetOutlookPoolState(scope string) int {
	s.outlookPoolMu.Lock()
	defer s.outlookPoolMu.Unlock()
	path := filepath.Join(filepath.Dir(s.path), "outlook_token_used.json")
	state := map[string]map[string]any{}
	if s.store != nil {
		_ = s.store.LoadDocument("outlook_token_used.json", &state)
	} else {
		state = loadOutlookState(path)
	}
	if len(state) == 0 {
		return 0
	}
	if strings.TrimSpace(scope) == "failed" {
		removed := 0
		for key, value := range state {
			switch strings.ToLower(strings.TrimSpace(strAny(value["state"], ""))) {
			case "failed", "token_invalid", "in_use":
				delete(state, key)
				removed++
			}
		}
		if s.store != nil {
			_ = s.store.SaveDocument("outlook_token_used.json", state)
		} else {
			saveOutlookState(path, state)
		}
		return removed
	}
	removed := len(state)
	if s.store != nil {
		_ = s.store.SaveDocument("outlook_token_used.json", map[string]map[string]any{})
	} else {
		saveOutlookState(path, map[string]map[string]any{})
	}
	return removed
}

func parseOutlookCredentials(raw string) []map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if json.Valid([]byte(raw)) {
		var arr []map[string]any
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			out := make([]map[string]string, 0, len(arr))
			for _, item := range arr {
				out = append(out, outlookCredentialFromAny(item))
			}
			return out
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if arrRaw, ok := obj["items"].([]any); ok {
				out := make([]map[string]string, 0, len(arrRaw))
				for _, item := range arrRaw {
					if m, ok := item.(map[string]any); ok {
						out = append(out, outlookCredentialFromAny(m))
					}
				}
				return out
			}
		}
	}
	lines := strings.Split(raw, "\n")
	out := make([]map[string]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "{") && strings.Contains(line, "}") {
			if cred := outlookCredentialFromLineObject(line); len(cred) > 0 {
				out = append(out, cred)
				continue
			}
		}
		if strings.Contains(line, "----") {
			fields := strings.SplitN(line, "----", 4)
			if len(fields) == 4 {
				cred := map[string]string{
					"email":         strings.TrimSpace(fields[0]),
					"password":      strings.TrimSpace(fields[1]),
					"client_id":     strings.TrimSpace(fields[2]),
					"refresh_token": strings.TrimSpace(fields[3]),
				}
				out = append(out, cred)
			}
			continue
		}
		fields := strings.FieldsFunc(line, func(r rune) bool {
			return r == ',' || r == '\t' || r == ';' || r == '|'
		})
		if len(fields) == 0 {
			continue
		}
		cred := map[string]string{}
		if len(fields) > 0 {
			cred["email"] = strings.TrimSpace(fields[0])
		}
		if len(fields) > 1 {
			cred["refresh_token"] = strings.TrimSpace(fields[1])
		}
		if len(fields) > 2 {
			cred["client_id"] = strings.TrimSpace(fields[2])
		}
		if len(fields) > 3 {
			cred["password"] = strings.TrimSpace(fields[3])
		}
		if len(fields) > 4 {
			cred["name"] = strings.TrimSpace(fields[4])
		}
		out = append(out, cred)
	}
	return out
}

func outlookCredentialFromAny(item map[string]any) map[string]string {
	out := map[string]string{}
	if item == nil {
		return out
	}
	for _, key := range []string{"email", "refresh_token", "client_id", "password", "name", "mailbox_name"} {
		if v := strings.TrimSpace(strAny(item[key], "")); v != "" {
			if key == "mailbox_name" {
				out["name"] = v
				continue
			}
			out[key] = v
		}
	}
	return out
}

func outlookCredentialFromLineObject(line string) map[string]string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return nil
	}
	return outlookCredentialFromAny(obj)
}

func outlookCredentialAvailable(entry map[string]any) bool {
	if entry == nil {
		return true
	}
	state := strings.ToLower(strings.TrimSpace(strAny(entry["state"], "")))
	switch state {
	case "used", "failed", "token_invalid":
		return false
	case "in_use":
		updated := strings.TrimSpace(strAny(entry["updated_at"], ""))
		if updated == "" {
			return true
		}
		ts, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return true
		}
		return time.Since(ts) >= time.Hour
	default:
		return true
	}
}

func normalizeGraphItem(item map[string]any) map[string]any {
	body := map[string]any{}
	if m, ok := item["body"].(map[string]any); ok {
		body = m
	}
	contentType := strings.ToLower(strings.TrimSpace(strAny(body["contentType"], "")))
	content := strAny(body["content"], "")
	textContent := content
	htmlContent := ""
	if contentType == "html" {
		htmlContent = content
		textContent = strAny(item["bodyPreview"], "")
	}
	from := ""
	if sender, ok := item["from"].(map[string]any); ok {
		if addr, ok := sender["emailAddress"].(map[string]any); ok {
			from = strAny(addr["address"], strAny(addr["name"], ""))
		}
	}
	return map[string]any{
		"subject":      strAny(item["subject"], ""),
		"sender":       from,
		"text_content": textContent,
		"html_content": htmlContent,
		"received_at":  strAny(item["receivedDateTime"], ""),
		"raw":          item,
	}
}

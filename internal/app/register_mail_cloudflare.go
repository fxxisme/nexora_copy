package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	stdhttp "net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
)

type cloudflareTempMailRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *cloudflareTempMailRegisterProvider) Name() string { return "cloudflare_temp_email" }

func (p *cloudflareTempMailRegisterProvider) Close() { p.sess.close() }

func (p *cloudflareTempMailRegisterProvider) request(ctx context.Context, method, path string, headers map[string]string, params url.Values, payload any, out any, expected ...int) error {
	apiBase := strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "")), "/")
	if apiBase == "" {
		return errors.New("CloudflareTempMail 缺少 api_base")
	}
	merged := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		merged[k] = v
	}
	rawURL := apiBase + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	return p.sess.requestJSON(ctx, method, rawURL, merged, payload, out, expected...)
}

func (p *cloudflareTempMailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	adminPassword := strings.TrimSpace(strAny(p.entry["admin_password"], ""))
	if adminPassword == "" {
		return nil, errors.New("CloudflareTempMail 缺少 admin_password")
	}
	payload := map[string]any{"enablePrefix": true, "name": firstNonEmpty(username, randomMailboxName())}
	if domains := normalizeStringList(p.entry["domain"]); len(domains) > 0 {
		payload["domain"] = domains[rand.Intn(len(domains))]
	}
	var data map[string]any
	if err := p.request(context.Background(), stdhttp.MethodPost, "/admin/new_address", map[string]string{"x-admin-auth": adminPassword}, nil, payload, &data, 200, 201); err != nil {
		return nil, err
	}
	address := strings.TrimSpace(strAny(data["address"], ""))
	token := strings.TrimSpace(strAny(data["jwt"], ""))
	if address == "" || token == "" {
		return nil, errors.New("CloudflareTempMail 缺少 address 或 jwt")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, Token: token}, nil
}

func (p *cloudflareTempMailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		var data any
		if err := p.request(ctx, stdhttp.MethodGet, "/api/mails", map[string]string{"Authorization": "Bearer " + mailbox.Token}, url.Values{"limit": []string{"10"}, "offset": []string{"0"}}, nil, &data, 200); err != nil {
			return nil, err
		}
		items := genericMailItems(data)
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if messageMatchesEmail(item, mailbox.Address) {
				out = append(out, normalizeGenericMailMessage(item))
			}
		}
		return out, nil
	})
}

type ddgMailRegisterProvider struct {
	registerProviderBase
	entry       map[string]any
	aliasesPath string
	store       *Store
	aliasMu     sync.Mutex
}

func (p *ddgMailRegisterProvider) Name() string { return "ddg_mail" }

func (p *ddgMailRegisterProvider) Close() { p.sess.close() }

func (p *ddgMailRegisterProvider) ddgRequest(ctx context.Context, method, path string, payload any, out any) error {
	token := strings.TrimSpace(strAny(p.entry["ddg_token"], ""))
	if token == "" {
		return errors.New("DDGMail 缺少 ddg_token")
	}
	return p.sess.requestJSON(ctx, method, "https://quack.duckduckgo.com"+path, map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
	}, payload, out, 200, 201)
}

func (p *ddgMailRegisterProvider) cfHeaders(contentType bool) map[string]string {
	headers := map[string]string{}
	if contentType {
		headers["Content-Type"] = "application/json"
	}
	apiKey := strings.TrimSpace(strAny(p.entry["cf_api_key"], ""))
	authMode := strings.ToLower(strings.TrimSpace(strAny(p.entry["cf_auth_mode"], "none")))
	if apiKey != "" {
		if authMode == "x-api-key" {
			headers["X-API-Key"] = apiKey
		} else if authMode != "none" && authMode != "query-key" {
			headers["Authorization"] = "Bearer " + apiKey
		}
	}
	return headers
}

func (p *ddgMailRegisterProvider) cfRequest(ctx context.Context, method, path string, headers map[string]string, params url.Values, payload any, out any, expected ...int) error {
	apiBase := strings.TrimRight(firstNonEmpty(strAny(p.entry["api_base"], ""), strAny(p.entry["cf_api_base"], "")), "/")
	if apiBase == "" {
		return errors.New("DDGMail 缺少 api_base/cf_api_base")
	}
	merged := p.cfHeaders(true)
	for k, v := range headers {
		merged[k] = v
	}
	if adminPassword := strings.TrimSpace(strAny(p.entry["admin_password"], "")); adminPassword != "" && strings.EqualFold(method, stdhttp.MethodPost) {
		merged["x-admin-auth"] = adminPassword
	}
	if apiKey := strings.TrimSpace(strAny(p.entry["cf_api_key"], "")); apiKey != "" && strings.EqualFold(strAny(p.entry["cf_auth_mode"], ""), "query-key") {
		if params == nil {
			params = url.Values{}
		}
		params.Set("key", apiKey)
	}
	rawURL := apiBase + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	return p.sess.requestJSON(ctx, method, rawURL, merged, payload, out, expected...)
}

func (p *ddgMailRegisterProvider) loadAliases() map[string]bool {
	out := map[string]bool{}
	if p.store != nil {
		var arr []string
		if err := p.store.LoadDocument("ddg_aliases.json", &arr); err != nil {
			return out
		}
		for _, item := range arr {
			if key := strings.ToLower(strings.TrimSpace(item)); key != "" {
				out[key] = true
			}
		}
		return out
	}
	b, err := os.ReadFile(p.aliasesPath)
	if err != nil || len(b) == 0 {
		return out
	}
	var arr []string
	if err := json.Unmarshal(b, &arr); err == nil {
		for _, item := range arr {
			if key := strings.ToLower(strings.TrimSpace(item)); key != "" {
				out[key] = true
			}
		}
	}
	return out
}

func (p *ddgMailRegisterProvider) recordAlias(address string) bool {
	address = strings.ToLower(strings.TrimSpace(address))
	if address == "" {
		return false
	}
	p.aliasMu.Lock()
	defer p.aliasMu.Unlock()
	aliases := p.loadAliases()
	if aliases[address] {
		return false
	}
	aliases[address] = true
	items := make([]string, 0, len(aliases))
	for item := range aliases {
		items = append(items, item)
	}
	sort.Strings(items)
	if p.store != nil {
		if err := p.store.SaveDocument("ddg_aliases.json", items); err != nil {
			return false
		}
	} else {
		if err := writeJSONFile(p.aliasesPath, items); err != nil {
			return false
		}
	}
	return true
}

func (p *ddgMailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	var data map[string]any
	if err := p.ddgRequest(context.Background(), stdhttp.MethodPost, "/api/email/addresses", map[string]any{}, &data); err != nil {
		return nil, err
	}
	part := strings.TrimSpace(strAny(data["address"], ""))
	if part == "" {
		return nil, errors.New("DDG API 返回无 address 字段")
	}
	address := part + "@duck.com"
	if !p.recordAlias(address) {
		return nil, fmt.Errorf("[%s] DDG日上限已达，别名 %s 已存在，自动切换邮箱提供商", firstNonEmpty(strAny(p.entry["label"], ""), strAny(p.entry["provider_ref"], "")), address)
	}
	token := strings.TrimSpace(strAny(p.entry["cf_inbox_jwt"], ""))
	if token == "" {
		return nil, errors.New("DDGMail 需要 cf_inbox_jwt")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Label: strAny(p.entry["label"], ""), Address: address, Token: token}, nil
}

func (p *ddgMailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		path := strings.TrimSpace(strAny(p.entry["cf_messages_path"], "/api/mails"))
		if path == "" {
			path = "/api/mails"
		}
		var data any
		if err := p.cfRequest(ctx, stdhttp.MethodGet, path, map[string]string{"Authorization": "Bearer " + mailbox.Token}, url.Values{"limit": []string{"30"}, "offset": []string{"0"}}, nil, &data, 200); err != nil {
			return nil, err
		}
		items := genericMailItems(data)
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if rawRecipient := parseRawRecipient(strAny(item["raw"], "")); rawRecipient != "" && !strings.Contains(rawRecipient, strings.ToLower(mailbox.Address)) {
				continue
			}
			out = append(out, normalizeGenericMailMessage(item))
		}
		return out, nil
	})
}

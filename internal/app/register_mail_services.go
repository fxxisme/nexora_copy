package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	stdhttp "net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type cloudMailTokenCacheItem struct {
	token     string
	expiresAt time.Time
}

var (
	cloudMailTokenMu    sync.Mutex
	cloudMailTokenCache = map[string]cloudMailTokenCacheItem{}
)

type tempMailLolRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *tempMailLolRegisterProvider) Name() string { return "tempmail_lol" }

func (p *tempMailLolRegisterProvider) Close() { p.sess.close() }

func (p *tempMailLolRegisterProvider) headers() map[string]string {
	headers := map[string]string{}
	if apiKey := strings.TrimSpace(strAny(p.entry["api_key"], "")); apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	return headers
}

func (p *tempMailLolRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	domains := normalizeStringList(p.entry["domain"])
	payload := map[string]any{}
	if len(domains) > 0 {
		domain := domains[rand.Intn(len(domains))]
		if strings.HasPrefix(strings.ToLower(domain), "*.") && len(domain) > 2 {
			payload["domain"] = randomSubdomainLabel() + "." + strings.TrimPrefix(strings.ToLower(domain), "*.")
			payload["prefix"] = randomMailboxName()
		} else {
			payload["domain"] = domain
		}
	}
	if username != "" && payload["prefix"] == nil {
		payload["prefix"] = username
	}
	var data map[string]any
	if err := p.sess.requestJSON(context.Background(), stdhttp.MethodPost, "https://api.tempmail.lol/v2/inbox/create", p.headers(), payload, &data, 200, 201); err != nil {
		return nil, err
	}
	address := strings.TrimSpace(strAny(data["address"], ""))
	token := strings.TrimSpace(strAny(data["token"], ""))
	if address == "" || token == "" {
		return nil, errors.New("TempMail.lol 缺少 address 或 token")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, Token: token}, nil
}

func (p *tempMailLolRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		var data map[string]any
		if err := p.sess.requestJSON(ctx, stdhttp.MethodGet, "https://api.tempmail.lol/v2/inbox?token="+url.QueryEscape(mailbox.Token), p.headers(), nil, &data, 200); err != nil {
			return nil, err
		}
		out := []map[string]any{}
		items := extractMessageItems(data)
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				out = append(out, normalizeGenericMailMessage(m))
			}
		}
		return out, nil
	})
}

type duckMailRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *duckMailRegisterProvider) Name() string { return "duckmail" }

func (p *duckMailRegisterProvider) Close() { p.sess.close() }

func (p *duckMailRegisterProvider) request(ctx context.Context, method, path, token string, useAPIKey bool, params url.Values, payload any, out any, expected ...int) error {
	headers := map[string]string{"Content-Type": "application/json"}
	if useAPIKey {
		token = strings.TrimSpace(strAny(p.entry["api_key"], ""))
	}
	if strings.TrimSpace(token) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(token)
	}
	rawURL := "https://api.duckmail.sbs" + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	return p.sess.requestJSON(ctx, method, rawURL, headers, payload, out, expected...)
}

func (p *duckMailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	apiKey := strings.TrimSpace(strAny(p.entry["api_key"], ""))
	if apiKey == "" {
		return nil, errors.New("DuckMail 缺少 api_key")
	}
	domain := strings.TrimSpace(strAny(p.entry["default_domain"], "duckmail.sbs"))
	if domain == "" {
		domain = "duckmail.sbs"
	}
	password := randomToken(12)
	address := fmt.Sprintf("%s@%s", firstNonEmpty(username, randomMailboxName()), domain)
	payload := map[string]any{"address": address, "password": password}
	var account map[string]any
	if err := p.request(context.Background(), stdhttp.MethodPost, "/accounts", "", true, nil, payload, &account, 200, 201); err != nil {
		return nil, err
	}
	var tokenData map[string]any
	if err := p.request(context.Background(), stdhttp.MethodPost, "/token", "", true, nil, payload, &tokenData, 200, 201); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(strAny(tokenData["token"], ""))
	if token == "" {
		return nil, errors.New("DuckMail 返回缺少 token")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, Token: token, Password: password, AccountID: strAny(account["id"], "")}, nil
}

func (p *duckMailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		var data any
		if err := p.request(ctx, stdhttp.MethodGet, "/messages", mailbox.Token, false, url.Values{"page": []string{"1"}}, nil, &data, 200, 201, 204); err != nil {
			return nil, err
		}
		items := duckMailItems(data)
		if len(items) == 0 {
			return nil, nil
		}
		item := items[0]
		messageID := strings.TrimPrefix(strAny(item["id"], strAny(item["@id"], "")), "/messages/")
		if messageID != "" {
			var detail map[string]any
			if err := p.request(ctx, stdhttp.MethodGet, "/messages/"+url.PathEscape(messageID), mailbox.Token, false, nil, nil, &detail, 200); err == nil && detail != nil {
				item = detail
			}
		}
		return []map[string]any{normalizeGenericMailMessage(item)}, nil
	})
}

type gptMailRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *gptMailRegisterProvider) Name() string { return "gptmail" }

func (p *gptMailRegisterProvider) Close() { p.sess.close() }

func (p *gptMailRegisterProvider) authHeaders() map[string]string {
	headers := map[string]string{"Content-Type": "application/json"}
	if apiKey := strings.TrimSpace(strAny(p.entry["api_key"], "")); apiKey != "" {
		headers["X-API-Key"] = apiKey
		authMode := strings.ToLower(strings.TrimSpace(strAny(p.entry["auth_mode"], "both")))
		if authMode == "" || authMode == "both" || authMode == "bearer" || authMode == "authorization" {
			headers["Authorization"] = "Bearer " + apiKey
		}
	}
	return headers
}

func (p *gptMailRegisterProvider) request(ctx context.Context, method, path string, params url.Values, payload any, out any) error {
	rawURL := "https://mail.chatgpt.org.uk" + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	headers := p.authHeaders()
	var data any
	if out == nil {
		out = &data
	}
	if err := p.sess.requestJSON(ctx, method, rawURL, headers, payload, out, 200); err != nil {
		return err
	}
	if ptr, ok := out.(*any); ok {
		*ptr = unwrapDataEnvelope(*ptr)
	}
	return nil
}

func (p *gptMailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	payload := map[string]any{}
	if strings.TrimSpace(username) != "" {
		payload["prefix"] = strings.TrimSpace(username)
	}
	if domain := strings.TrimSpace(strAny(p.entry["default_domain"], "")); domain != "" {
		payload["domain"] = domain
	}
	method := stdhttp.MethodGet
	var body any
	if len(payload) > 0 {
		method = stdhttp.MethodPost
		body = payload
	}
	var data any
	if err := p.request(context.Background(), method, "/api/generate-email", nil, body, &data); err != nil {
		return nil, err
	}
	m, _ := unwrapDataEnvelope(data).(map[string]any)
	address := strings.TrimSpace(strAny(m["email"], ""))
	if address == "" {
		return nil, errors.New("GPTMail 返回缺少 email")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address}, nil
}

func (p *gptMailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		var data any
		if err := p.request(ctx, stdhttp.MethodGet, "/api/emails", url.Values{"email": []string{mailbox.Address}}, nil, &data); err != nil {
			return nil, err
		}
		items := genericMailItems(unwrapDataEnvelope(data))
		if len(items) == 0 {
			return nil, nil
		}
		item := latestMailItem(items)
		if id := strings.TrimSpace(strAny(item["id"], "")); id != "" {
			var detail any
			if err := p.request(ctx, stdhttp.MethodGet, "/api/email/"+url.PathEscape(id), nil, nil, &detail); err == nil {
				if m, ok := unwrapDataEnvelope(detail).(map[string]any); ok {
					item = m
				}
			}
		}
		return []map[string]any{normalizeGenericMailMessage(item)}, nil
	})
}

type moEmailRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *moEmailRegisterProvider) Name() string { return "moemail" }

func (p *moEmailRegisterProvider) Close() { p.sess.close() }

func (p *moEmailRegisterProvider) request(ctx context.Context, method, path string, params url.Values, payload any, out any, expected ...int) error {
	apiBase := strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "")), "/")
	if apiBase == "" {
		return errors.New("MoEmail 缺少 api_base")
	}
	rawURL := apiBase + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	headers := map[string]string{"Content-Type": "application/json"}
	if apiKey := strings.TrimSpace(strAny(p.entry["api_key"], "")); apiKey != "" {
		headers["X-API-Key"] = apiKey
	}
	return p.sess.requestJSON(ctx, method, rawURL, headers, payload, out, expected...)
}

func (p *moEmailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	payload := map[string]any{"name": firstNonEmpty(username, randomMailboxName()), "expiryTime": intAny(p.entry["expiry_time"], 0)}
	if domains := normalizeStringList(p.entry["domain"]); len(domains) > 0 {
		payload["domain"] = domains[rand.Intn(len(domains))]
	}
	var data map[string]any
	if err := p.request(context.Background(), stdhttp.MethodPost, "/api/emails/generate", nil, payload, &data, 200, 201); err != nil {
		return nil, err
	}
	address := strings.TrimSpace(strAny(data["email"], ""))
	emailID := strings.TrimSpace(strAny(data["id"], strAny(data["email_id"], "")))
	if address == "" || emailID == "" {
		return nil, errors.New("MoEmail 缺少 email 或 id")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, AccountID: emailID, Extra: map[string]any{"email_id": emailID}}, nil
}

func (p *moEmailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		extraEmailID := ""
		if mailbox.Extra != nil {
			extraEmailID = strAny(mailbox.Extra["email_id"], "")
		}
		emailID := firstNonEmpty(mailbox.AccountID, extraEmailID)
		var data map[string]any
		if err := p.request(ctx, stdhttp.MethodGet, "/api/emails/"+url.PathEscape(emailID), nil, nil, &data, 200); err != nil {
			return nil, err
		}
		items := genericMailItems(data["messages"])
		if len(items) == 0 {
			return nil, nil
		}
		item := latestMailItem(items)
		messageID := strings.TrimSpace(strAny(item["id"], strAny(item["message_id"], strAny(item["_id"], ""))))
		if messageID != "" {
			var detail map[string]any
			if err := p.request(ctx, stdhttp.MethodGet, "/api/emails/"+url.PathEscape(emailID)+"/"+url.PathEscape(messageID), nil, nil, &detail, 200); err == nil && detail != nil {
				if msg, ok := detail["message"].(map[string]any); ok {
					item = msg
				} else {
					item = detail
				}
			}
		}
		return []map[string]any{normalizeGenericMailMessage(item)}, nil
	})
}

type inbucketRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *inbucketRegisterProvider) Name() string { return "inbucket" }

func (p *inbucketRegisterProvider) Close() { p.sess.close() }

func (p *inbucketRegisterProvider) request(ctx context.Context, method, path string, out any, expected ...int) error {
	apiBase := strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "")), "/")
	if apiBase == "" {
		return errors.New("Inbucket 缺少 api_base")
	}
	return p.sess.requestJSON(ctx, method, apiBase+path, map[string]string{}, nil, out, expected...)
}

func (p *inbucketRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	domains := normalizeStringList(p.entry["domain"])
	if len(domains) == 0 {
		return nil, errors.New("Inbucket 需要至少配置一个 domain")
	}
	domain := domains[rand.Intn(len(domains))]
	if boolAny(p.entry["random_subdomain"], true) {
		domain = randomSubdomainLabel() + "." + domain
	}
	localPart := firstNonEmpty(username, randomMailboxName())
	address := localPart + "@" + domain
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, MailboxName: localPart, Extra: map[string]any{"base_domain": domain}}, nil
}

func (p *inbucketRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		mailboxName := firstNonEmpty(mailbox.MailboxName, strings.Split(mailbox.Address, "@")[0])
		var data any
		if err := p.request(ctx, stdhttp.MethodGet, "/api/v1/mailbox/"+url.PathEscape(mailboxName), &data, 200); err != nil {
			return nil, err
		}
		items := genericMailItems(data)
		out := make([]map[string]any, 0, len(items))
		for _, summary := range items {
			messageID := strings.TrimSpace(strAny(summary["id"], ""))
			if messageID == "" {
				continue
			}
			var detail map[string]any
			if err := p.request(ctx, stdhttp.MethodGet, "/api/v1/mailbox/"+url.PathEscape(mailboxName)+"/"+url.PathEscape(messageID), &detail, 200); err != nil {
				continue
			}
			msg := normalizeInbucketMessage(summary, detail)
			if messageMatchesEmail(msg, mailbox.Address) {
				out = append(out, msg)
			}
		}
		return out, nil
	})
}

type yydsMailRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *yydsMailRegisterProvider) Name() string { return "yyds_mail" }

func (p *yydsMailRegisterProvider) Close() { p.sess.close() }

func (p *yydsMailRegisterProvider) request(ctx context.Context, method, path, token string, params url.Values, payload any, out any, expected ...int) error {
	apiBase := strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "https://maliapi.215.im/v1")), "/")
	headers := map[string]string{"Content-Type": "application/json"}
	if strings.TrimSpace(token) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(token)
	} else if apiKey := strings.TrimSpace(strAny(p.entry["api_key"], "")); apiKey != "" {
		headers["X-API-Key"] = apiKey
	}
	rawURL := apiBase + path
	if len(params) > 0 {
		rawURL += "?" + params.Encode()
	}
	var data any
	target := out
	if target == nil {
		target = &data
	}
	if err := p.sess.requestJSON(ctx, method, rawURL, headers, payload, target, expected...); err != nil {
		return err
	}
	return nil
}

func (p *yydsMailRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	payload := map[string]any{"localPart": firstNonEmpty(username, randomMailboxName())}
	if domains := normalizeStringList(p.entry["domain"]); len(domains) > 0 {
		payload["domain"] = domains[rand.Intn(len(domains))]
	}
	if subdomain := strings.TrimSpace(strAny(p.entry["subdomain"], "")); subdomain != "" {
		payload["subdomain"] = subdomain
	}
	path := "/accounts"
	if boolAny(p.entry["wildcard"], false) {
		path = "/accounts/wildcard"
	}
	var data any
	if err := p.request(context.Background(), stdhttp.MethodPost, path, "", nil, payload, &data, 200, 201, 204); err != nil {
		return nil, err
	}
	m, _ := unwrapDataEnvelope(data).(map[string]any)
	address := strings.TrimSpace(firstNonEmpty(strAny(m["address"], ""), strAny(m["email"], "")))
	token := strings.TrimSpace(firstNonEmpty(strAny(m["token"], ""), strAny(m["temp_token"], ""), strAny(m["tempToken"], ""), strAny(m["access_token"], "")))
	if address == "" || token == "" {
		return nil, errors.New("YYDSMail 缺少 address 或 token")
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address, Token: token, AccountID: strAny(m["id"], "")}, nil
}

func (p *yydsMailRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		var data any
		if err := p.request(ctx, stdhttp.MethodGet, "/messages", mailbox.Token, url.Values{"address": []string{mailbox.Address}}, nil, &data, 200, 201, 204); err != nil {
			return nil, err
		}
		items := genericMailItems(unwrapDataEnvelope(data))
		if len(items) == 0 {
			return nil, nil
		}
		item := latestMailItem(items)
		messageID := strings.TrimSpace(firstNonEmpty(strAny(item["id"], ""), strAny(item["message_id"], "")))
		if messageID != "" {
			var detail any
			if err := p.request(ctx, stdhttp.MethodGet, "/messages/"+url.PathEscape(messageID), mailbox.Token, url.Values{"address": []string{mailbox.Address}}, nil, &detail, 200, 201, 204); err == nil {
				if m, ok := unwrapDataEnvelope(detail).(map[string]any); ok {
					item = m
				}
			}
		}
		return []map[string]any{normalizeGenericMailMessage(item)}, nil
	})
}

type cloudMailGenRegisterProvider struct {
	registerProviderBase
	entry map[string]any
}

func (p *cloudMailGenRegisterProvider) Name() string { return "cloudmail_gen" }

func (p *cloudMailGenRegisterProvider) Close() { p.sess.close() }

func (p *cloudMailGenRegisterProvider) request(ctx context.Context, method, path string, headers map[string]string, payload any, out any, expected ...int) error {
	apiBase := strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "")), "/")
	if apiBase == "" {
		return errors.New("CloudMailGen 缺少 api_base")
	}
	merged := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		merged[k] = v
	}
	return p.sess.requestJSON(ctx, method, apiBase+path, merged, payload, out, expected...)
}

func (p *cloudMailGenRegisterProvider) tokenCacheKey() string {
	return strings.TrimRight(strings.TrimSpace(strAny(p.entry["api_base"], "")), "/") + "|" + strings.TrimSpace(strAny(p.entry["admin_email"], ""))
}

func (p *cloudMailGenRegisterProvider) clearTokenCache() {
	cloudMailTokenMu.Lock()
	defer cloudMailTokenMu.Unlock()
	delete(cloudMailTokenCache, p.tokenCacheKey())
}

func (p *cloudMailGenRegisterProvider) getToken(ctx context.Context) (string, error) {
	adminEmail := strings.TrimSpace(strAny(p.entry["admin_email"], ""))
	adminPassword := strings.TrimSpace(strAny(p.entry["admin_password"], ""))
	if adminEmail == "" || adminPassword == "" {
		return "", errors.New("CloudMailGen 缺少 admin_email 或 admin_password")
	}
	key := p.tokenCacheKey()
	cloudMailTokenMu.Lock()
	cached := cloudMailTokenCache[key]
	if cached.token != "" && time.Now().Before(cached.expiresAt.Add(-5*time.Minute)) {
		cloudMailTokenMu.Unlock()
		return cached.token, nil
	}
	cloudMailTokenMu.Unlock()
	var data map[string]any
	if err := p.request(ctx, stdhttp.MethodPost, "/api/public/genToken", nil, map[string]any{"email": adminEmail, "password": adminPassword}, &data, 200); err != nil {
		return "", err
	}
	token := ""
	if intAny(data["code"], 0) == 200 {
		if m, ok := data["data"].(map[string]any); ok {
			token = strings.TrimSpace(strAny(m["token"], ""))
		}
	}
	if token == "" {
		return "", fmt.Errorf("CloudMailGen genToken 返回异常: %v", data)
	}
	cloudMailTokenMu.Lock()
	cloudMailTokenCache[key] = cloudMailTokenCacheItem{token: token, expiresAt: time.Now().Add(24 * time.Hour)}
	cloudMailTokenMu.Unlock()
	return token, nil
}

func (p *cloudMailGenRegisterProvider) resolveAddress(username string) (string, error) {
	domains := normalizeStringList(p.entry["domain"])
	if len(domains) == 0 {
		return "", errors.New("CloudMailGen 需要至少配置一个 domain")
	}
	domain := domains[rand.Intn(len(domains))]
	if subdomains := normalizeStringList(p.entry["subdomain"]); len(subdomains) > 0 {
		domain = subdomains[rand.Intn(len(subdomains))] + "." + domain
	}
	localPart := strings.TrimSpace(username)
	if localPart == "" {
		if prefix := strings.TrimSpace(strAny(p.entry["email_prefix"], "")); prefix != "" {
			localPart = prefix + "_" + randomMailboxName()
		} else {
			localPart = randomMailboxName()
		}
	}
	return localPart + "@" + domain, nil
}

func (p *cloudMailGenRegisterProvider) CreateMailbox(username string) (*registerMailbox, error) {
	address, err := p.resolveAddress(username)
	if err != nil {
		return nil, err
	}
	token, err := p.getToken(context.Background())
	if err != nil {
		return nil, err
	}
	if err := p.request(context.Background(), stdhttp.MethodPost, "/api/public/addUser", map[string]string{"Authorization": token}, map[string]any{"list": []map[string]any{{"email": address}}}, nil, 200); err != nil {
		return nil, err
	}
	return &registerMailbox{Provider: p.Name(), ProviderRef: strAny(p.entry["provider_ref"], ""), Address: address}, nil
}

func (p *cloudMailGenRegisterProvider) WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error) {
	return waitForRegisterCode(ctx, mailbox, intAny(p.entry["wait_timeout"], 30), intAny(p.entry["wait_interval"], 2), func() ([]map[string]any, error) {
		token, err := p.getToken(ctx)
		if err != nil {
			return nil, err
		}
		var data map[string]any
		err = p.request(ctx, stdhttp.MethodPost, "/api/public/emailList", map[string]string{"Authorization": token}, map[string]any{"toEmail": mailbox.Address, "size": 20, "timeSort": "desc"}, &data, 200)
		if err != nil || intAny(data["code"], 0) != 200 {
			p.clearTokenCache()
			token, tokenErr := p.getToken(ctx)
			if tokenErr != nil {
				return nil, firstErr(err, tokenErr)
			}
			data = map[string]any{}
			if err = p.request(ctx, stdhttp.MethodPost, "/api/public/emailList", map[string]string{"Authorization": token}, map[string]any{"toEmail": mailbox.Address, "size": 20, "timeSort": "desc"}, &data, 200); err != nil {
				return nil, err
			}
		}
		if intAny(data["code"], 0) != 200 {
			return nil, fmt.Errorf("CloudMailGen emailList 返回异常: %v", data)
		}
		items := genericMailItems(data["data"])
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if messageMatchesEmail(item, mailbox.Address) {
				out = append(out, normalizeGenericMailMessage(item))
			}
		}
		return out, nil
	})
}

func firstErr(values ...error) error {
	for _, err := range values {
		if err != nil {
			return err
		}
	}
	return nil
}

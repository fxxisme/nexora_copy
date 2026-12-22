package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"time"
)

type registerMailbox struct {
	Provider      string
	ProviderRef   string
	Label         string
	Address       string
	Token         string
	Password      string
	ClientID      string
	AccountID     string
	RefreshToken  string
	MailboxName   string
	CodeNotBefore time.Time
	Extra         map[string]any
}

type registerProvider interface {
	Name() string
	CreateMailbox(username string) (*registerMailbox, error)
	WaitForCode(ctx context.Context, mailbox *registerMailbox) (string, error)
	ReleaseMailbox(ctx context.Context, mailbox *registerMailbox) error
	Session() registerProviderSession
	Close()
}

func randomMailboxName() string {
	chars := "abcdefghijklmnopqrstuvwxyz0123456789"
	b := strings.Builder{}
	for i := 0; i < 8; i++ {
		b.WriteByte(chars[rand.Intn(len(chars))])
	}
	return b.String()
}

func (s *registerService) nextProviderEntry(entries []map[string]any) map[string]any {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.providerIndex % len(entries)
	s.providerIndex = (s.providerIndex + 1) % len(entries)
	entry := map[string]any{}
	for k, v := range entries[idx] {
		entry[k] = v
	}
	if entry["type"] == nil {
		entry["type"] = "tempmail_lol"
	}
	return entry
}

func (s *registerService) enabledRegisterProviderCount(mail RegisterMailConfig) int {
	count := 0
	for _, raw := range mail.Providers {
		if raw == nil {
			continue
		}
		if enabled, ok := raw["enable"]; ok && !boolAny(enabled, true) {
			continue
		}
		count++
	}
	return count
}

type registerProviderSession interface {
	platformAuthorize(ctx context.Context, deviceID, email string) (string, error)
	platformAuthorizeForRegistration(ctx context.Context, deviceID, email string) (string, error)
	platformAuthorizeEmailOTP(ctx context.Context, deviceID, email string) (string, error)
	authorizeContinue(ctx context.Context, deviceID, email string) error
	preparePasswordSignup(ctx context.Context, deviceID string) error
	registerUser(ctx context.Context, deviceID, email, password string) error
	sendOTP(ctx context.Context, deviceID string) error
	validateOTP(ctx context.Context, deviceID, code string) (string, error)
	visitAuthPage(ctx context.Context, rawURL, referer string) error
	createAccount(ctx context.Context, deviceID string, profile registerProfileConfig) (string, error)
	exchangeTokens(ctx context.Context, codeVerifier, code string) (map[string]any, error)
}

type registerProviderBase struct {
	sess *registerSession
}

func (b *registerProviderBase) Session() registerProviderSession { return b.sess }

func (b *registerProviderBase) ReleaseMailbox(context.Context, *registerMailbox) error {
	// Disposable mail providers do not have a reusable mailbox pool.
	return nil
}

func (s *registerService) createProvider(mail RegisterMailConfig) (registerProvider, error) {
	route, err := s.resolveRegisterProxy(s.snapshot().Proxy)
	if err != nil {
		return nil, err
	}
	return s.createProviderWithProxy(mail, route.URL)
}

func (s *registerService) resolveRegisterProxy(raw string) (proxyRoute, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "group:") {
		if s.server == nil {
			return proxyRoute{}, errors.New("注册代理组需要服务器连接")
		}
		return s.server.resolveProxyRouteFiltered(proxyReference{Mode: "group", GroupID: strings.TrimPrefix(raw, "group:")}, allowRegisterProxyNode)
	}
	if raw == "" {
		return proxyRoute{}, nil
	}
	normalized, err := normalizeProxyURL(raw)
	if err != nil {
		return proxyRoute{}, err
	}
	return proxyRoute{URL: normalized}, nil
}

func (s *registerService) createProviderWithProxy(mail RegisterMailConfig, registerProxy string) (registerProvider, error) {
	entries := []map[string]any{}
	for _, raw := range mail.Providers {
		if raw == nil {
			continue
		}
		if enabled, ok := raw["enable"]; ok && !boolAny(enabled, true) {
			continue
		}
		item := map[string]any{}
		for k, v := range raw {
			item[k] = v
		}
		providerType := strings.ToLower(strings.TrimSpace(strAny(item["type"], "tempmail_lol")))
		if providerType == "" {
			providerType = "tempmail_lol"
		}
		if strings.TrimSpace(strAny(item["provider_ref"], "")) == "" {
			item["provider_ref"] = fmt.Sprintf("%s#%d", providerType, len(entries)+1)
		}
		if strings.TrimSpace(strAny(item["label"], "")) == "" {
			item["label"] = item["provider_ref"]
		}
		if item["wait_timeout"] == nil {
			item["wait_timeout"] = mail.WaitTimeout
		}
		if item["wait_interval"] == nil {
			item["wait_interval"] = mail.WaitInterval
		}
		entries = append(entries, item)
	}
	if len(entries) == 0 {
		return nil, errors.New("mail.providers 没有启用的 provider")
	}
	entry := s.nextProviderEntry(entries)
	if entry == nil {
		return nil, errors.New("mail.providers 没有可用 provider")
	}
	providerType := strings.ToLower(strings.TrimSpace(strAny(entry["type"], "")))
	if providerType == "" {
		providerType = "tempmail_lol"
	}
	proxy := ""
	if mail.APIUseRegisterProxy || providerType == "icloud_api" || s.snapshot().ProxyAPI.Enabled {
		proxy = registerProxy
	}
	var binGetter func() (string, error)
	if s.server != nil {
		binGetter = s.server.ensureCurlImpersonateBinary
	}
	sess, err := s.newRegisterTaskSession(proxy, mail.RequestTimeout, binGetter)
	if err != nil {
		return nil, err
	}
	s.bindRegisterNetworkRetry(sess)
	switch providerType {
	case "cloudflare_temp_email":
		return &cloudflareTempMailRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "ddg_mail":
		return &ddgMailRegisterProvider{
			registerProviderBase: registerProviderBase{sess: sess},
			entry:                entry,
			aliasesPath:          filepath.Join(filepath.Dir(s.path), "ddg_aliases.json"),
			store:                s.store,
		}, nil
	case "tempmail_lol":
		return &tempMailLolRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "duckmail":
		return &duckMailRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "gptmail":
		return &gptMailRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "moemail":
		return &moEmailRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "inbucket":
		return &inbucketRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "yyds_mail":
		return &yydsMailRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "cloudmail", "cloudmail_gen":
		return &cloudMailGenRegisterProvider{registerProviderBase{sess: sess}, entry}, nil
	case "icloud_api":
		provider := &iCloudAPIRegisterProvider{registerProviderBase: registerProviderBase{sess: sess}, entry: entry}
		if !mail.APIUseRegisterProxy {
			provider.mailSess, err = newRegisterSession("", mail.RequestTimeout, nil)
			if err != nil {
				sess.close()
				return nil, err
			}
		}
		return provider, nil
	case "outlook_token":
		return &outlookTokenRegisterProvider{
			registerProviderBase: registerProviderBase{sess: sess},
			entry:                entry,
			statePath:            filepath.Join(filepath.Dir(s.path), "outlook_token_used.json"),
			store:                s.store,
			stateMu:              &s.outlookPoolMu,
		}, nil
	default:
		return nil, fmt.Errorf("不支持的 mail.provider: %s", providerType)
	}
}

func randomSubdomainLabel() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 6)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

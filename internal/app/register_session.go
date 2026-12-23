package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	stdhttp "net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

type registerSession struct {
	client                         *stdhttp.Client
	curl                           upstreamHTTPDoer
	proxyRoute                     proxyRoute
	proxyURL                       string
	systemProxyURL                 string
	proxyRelay                     *proxyChainRelay
	browserAuthProxy               *browserAuthProxyRelay
	ownsProxyLease                 bool
	rotateProxy                    func(context.Context) error
	proxyRotationsRemaining        int
	networkRetryProxy              func(context.Context) error
	networkProxyRotationsRemaining int
	networkRetryProgress           func(string)
	userAgent                      string
	acceptLanguage                 string
	secCHUA                        string
	secCHUAArch                    string
	secCHUAPlatform                string
	secCHUAPlatformVer             string
	accessFlowID                   string
	documentNavigationID           string
	sentinelSOToken                string
	solverURL                      string
	solverKey                      string
	browser                        string
	lastAuthorizeLanding           string
	lastAuthorizeURL               string
	registerOTPURL                 string
	lastAuthorizeDebug             registerFlowDebug
	lastValidateOTPDebug           registerFlowDebug
	lastCreateDebug                registerFlowDebug
	passwordConfirmed              bool
	passwordLoginRejected          bool
	allowPasswordlessFallback      bool
	loginMFASecret                 string
	loginMFAConfirmed              bool
	onPasswordAccepted             func() error
	oauthClientID                  string
	oauthWorkspaceID               string
}

func resetRegisterAuthSession(s *registerSession) error {
	if s == nil || s.client == nil {
		return errors.New("注册会话不可重置")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	s.client.Jar = jar
	s.accessFlowID = uuid4()
	s.documentNavigationID = uuid4()
	s.lastAuthorizeLanding = ""
	s.lastAuthorizeURL = ""
	s.registerOTPURL = ""
	s.lastAuthorizeDebug = registerFlowDebug{}
	s.lastValidateOTPDebug = registerFlowDebug{}
	s.lastCreateDebug = registerFlowDebug{}
	s.passwordConfirmed = false
	s.passwordLoginRejected = false
	s.oauthWorkspaceID = ""
	return nil
}

func registerAuthSessionInvalid(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "invalid_state") || strings.Contains(text, "invalid_auth_step") || strings.Contains(text, "session is no longer valid")
}

func newRegisterSession(proxy string, timeout int, binGetter func() (string, error), solverConfig ...string) (*registerSession, error) {
	proxy = strings.TrimSpace(proxy)
	if proxy != "" {
		normalized, err := normalizeProxyURL(proxy)
		if err != nil {
			return nil, err
		}
		proxy = normalized
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport, err := newProxyHTTPTransport(proxy)
	if err != nil {
		return nil, err
	}
	client := &stdhttp.Client{
		Jar:       jar,
		Timeout:   time.Duration(maxInt(timeout, 30)) * time.Second,
		Transport: transport,
		CheckRedirect: func(req *stdhttp.Request, via []*stdhttp.Request) error {
			return nil
		},
	}
	fp := randomRegisterFingerprint()
	var curl upstreamHTTPDoer
	if binGetter != nil && !strings.EqualFold(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_CURL_IMPERSONATE")), "0") && !strings.EqualFold(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_CURL_IMPERSONATE")), "false") {
		binGetter = registerCurlBinaryGetter(binGetter, fp.browser)
		if c, err := newCurlImpersonateClient(proxy, binGetter); err == nil {
			curl = c
		}
	}
	solverURL := strings.TrimSpace(os.Getenv("CHATGPT2API_SENTINEL_SOLVER_URL"))
	solverKey := strings.TrimSpace(os.Getenv("CHATGPT2API_SENTINEL_SOLVER_KEY"))
	if len(solverConfig) > 0 && strings.TrimSpace(solverConfig[0]) != "" {
		solverURL = strings.TrimSpace(solverConfig[0])
	}
	if len(solverConfig) > 1 && strings.TrimSpace(solverConfig[1]) != "" {
		solverKey = strings.TrimSpace(solverConfig[1])
	}
	session := &registerSession{
		client:               client,
		curl:                 curl,
		proxyURL:             proxy,
		userAgent:            fp.userAgent,
		acceptLanguage:       fp.acceptLanguage,
		secCHUA:              fp.secCHUA,
		secCHUAArch:          fp.secCHUAArch,
		secCHUAPlatform:      fp.secCHUAPlatform,
		secCHUAPlatformVer:   fp.secCHUAPlatformVer,
		accessFlowID:         uuid4(),
		documentNavigationID: uuid4(),
		sentinelSOToken:      strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_SENTINEL_SO_TOKEN")),
		solverURL:            strings.TrimRight(solverURL, "/"),
		solverKey:            solverKey,
		browser:              fp.browser,
	}
	session.syncSentinelUserAgent()
	return session, nil
}

func (s *registerSession) syncSentinelUserAgent() {
	if s == nil || strings.TrimSpace(s.solverURL) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, s.solverURL+"/health", nil)
	if err != nil {
		return
	}
	resp, err := (&stdhttp.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != stdhttp.StatusOK {
		return
	}
	var health struct {
		Ready     bool   `json:"ready"`
		UserAgent string `json:"user_agent"`
	}
	if json.NewDecoder(resp.Body).Decode(&health) == nil && health.Ready && strings.TrimSpace(health.UserAgent) != "" {
		s.userAgent = strings.TrimSpace(health.UserAgent)
	}
}

func newProxyHTTPTransport(rawProxy string) (*stdhttp.Transport, error) {
	transport := &stdhttp.Transport{}
	if strings.TrimSpace(rawProxy) == "" {
		return transport, nil
	}
	normalized, err := normalizeProxyURL(rawProxy)
	if err != nil {
		return nil, err
	}
	proxyURL, err := url.Parse(normalized)
	if err != nil {
		return nil, err
	}
	if proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h" {
		transport.Proxy = stdhttp.ProxyURL(proxyURL)
		transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *stdhttp.Request, resp *stdhttp.Response) error {
			if resp.StatusCode != stdhttp.StatusOK {
				return proxyTunnelRejection(resp.StatusCode, nil)
			}
			return nil
		}
		return transport, nil
	}
	var auth *proxy.Auth
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		auth = &proxy.Auth{User: proxyURL.User.Username(), Password: password}
	}
	dialer, err := proxy.SOCKS5("tcp", proxyURL.Host, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("创建 SOCKS5 代理失败: %w", err)
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if contextDialer, ok := dialer.(proxy.ContextDialer); ok {
			return contextDialer.DialContext(ctx, network, address)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return dialer.Dial(network, address)
	}
	return transport, nil
}

type registerFingerprint struct {
	userAgent          string
	acceptLanguage     string
	secCHUA            string
	secCHUAArch        string
	secCHUAPlatform    string
	secCHUAPlatformVer string
	browser            string
}

func randomRegisterFingerprint() registerFingerprint {
	if ua := strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_USER_AGENT")); ua != "" {
		browser := strings.ToLower(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_BROWSER")))
		if browser != "chrome" {
			browser = "edge"
		}
		return registerFingerprint{
			userAgent:          ua,
			acceptLanguage:     firstNonEmpty(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_ACCEPT_LANGUAGE")), "en,zh-CN;q=0.9,zh-TW;q=0.8,zh;q=0.7"),
			secCHUA:            firstNonEmpty(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_SEC_CH_UA")), upstreamSecCHUA()),
			secCHUAArch:        firstNonEmpty(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_SEC_CH_UA_ARCH")), `"x86"`),
			secCHUAPlatform:    firstNonEmpty(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_SEC_CH_UA_PLATFORM")), `"macOS"`),
			secCHUAPlatformVer: firstNonEmpty(strings.TrimSpace(os.Getenv("CHATGPT2API_REGISTER_SEC_CH_UA_PLATFORM_VERSION")), `"15.7.4"`),
			browser:            browser,
		}
	}
	items := []registerFingerprint{
		{
			userAgent:          "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36",
			acceptLanguage:     "en,zh-CN;q=0.9,zh-TW;q=0.8,zh;q=0.7",
			secCHUA:            `"Not;A=Brand";v="8", "Chromium";v="150", "Google Chrome";v="150"`,
			secCHUAArch:        `"x86"`,
			secCHUAPlatform:    `"macOS"`,
			secCHUAPlatformVer: `"15.7.4"`,
			browser:            "chrome",
		},
	}
	return items[rand.Intn(len(items))]
}

func registerCurlBinaryGetter(binGetter func() (string, error), browser string) func() (string, error) {
	return func() (string, error) {
		bin, err := binGetter()
		if err != nil {
			return "", err
		}
		if preferred := findSiblingRegisterCurlBinary(bin, browser); preferred != "" {
			return preferred, nil
		}
		return bin, nil
	}
}

func findSiblingRegisterCurlBinary(bin, browser string) string {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return ""
	}
	names := []string{"curl_edge101"}
	if browser == "chrome" {
		names = []string{"curl-impersonate-chrome", "curl_chrome116", "curl_chrome110", "curl_chrome101"}
	}
	dir := filepath.Dir(bin)
	for _, name := range names {
		path := filepath.Join(dir, name)
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			return path
		}
	}
	lowerBase := strings.ToLower(filepath.Base(bin))
	if browser == "chrome" && strings.Contains(lowerBase, "chrome") {
		return bin
	}
	if browser == "edge" && strings.Contains(lowerBase, "edge") {
		return bin
	}
	return ""
}

func registerFullVersionList(s *registerSession) string {
	if s != nil && strings.EqualFold(strings.TrimSpace(s.browser), "chrome") && strings.Contains(s.secCHUA, `v="150"`) {
		return `"Not;A=Brand";v="8.0.0.0", "Chromium";v="150.0.7871.182", "Google Chrome";v="150.0.7871.182"`
	}
	if s != nil && strings.EqualFold(strings.TrimSpace(s.browser), "edge") {
		return `"Microsoft Edge";v="143.0.0.0", "Chromium";v="143.0.0.0", "Not A(Brand";v="24.0.0.0"`
	}
	return `"Chromium";v="145.0.0.0", "Not:A-Brand";v="99.0.0.0", "Google Chrome";v="145.0.0.0"`
}

func registerFullVersion(s *registerSession) string {
	if strings.Contains(registerFullVersionList(s), `150.0.7871.182`) {
		return `"150.0.7871.182"`
	}
	if s != nil && strings.EqualFold(strings.TrimSpace(s.browser), "edge") {
		return `"143.0.0.0"`
	}
	return `"145.0.0.0"`
}

func (s *registerSession) registerAcceptLanguage() string {
	if s == nil || strings.TrimSpace(s.acceptLanguage) == "" {
		return "en,zh-CN;q=0.9,zh-TW;q=0.8,zh;q=0.7"
	}
	return s.acceptLanguage
}

func (s *registerSession) registerSecCHUAArch() string {
	if s == nil || strings.TrimSpace(s.secCHUAArch) == "" {
		return `"x86"`
	}
	return s.secCHUAArch
}

func (s *registerSession) registerSecCHUAPlatform() string {
	if s == nil || strings.TrimSpace(s.secCHUAPlatform) == "" {
		return `"macOS"`
	}
	return s.secCHUAPlatform
}

func (s *registerSession) registerSecCHUAPlatformVersion() string {
	if s == nil || strings.TrimSpace(s.secCHUAPlatformVer) == "" {
		return `"15.7.4"`
	}
	return s.secCHUAPlatformVer
}

func (s *registerSession) setRegisterClientHintHeaders(headers stdhttp.Header) {
	headers.Set("Sec-Ch-Ua", s.secCHUA)
	headers.Set("Sec-Ch-Ua-Mobile", "?0")
	headers.Set("Sec-Ch-Ua-Platform", s.registerSecCHUAPlatform())
}

func (s *registerSession) close() {
	if s != nil && s.client != nil {
		s.client.CloseIdleConnections()
		s.browserAuthProxy.close()
		s.proxyRelay.close()
		if s.ownsProxyLease {
			s.proxyRoute.release()
		}
	}
}

func (s *registerSession) setAuthCookie(name, value string) {
	if s == nil || s.client == nil || s.client.Jar == nil {
		return
	}
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if name == "" || value == "" {
		return
	}
	u, err := url.Parse(registerAuthBase)
	if err != nil {
		return
	}
	s.client.Jar.SetCookies(u, []*stdhttp.Cookie{{Name: name, Value: value, Path: "/", Secure: true}})
}

func (s *registerSession) registerCookieNames() []string {
	names := map[string]bool{}
	if s != nil && s.client != nil && s.client.Jar != nil {
		for _, rawURL := range []string{registerAuthBase + "/", registerPlatformURL + "/"} {
			u, err := url.Parse(rawURL)
			if err != nil {
				continue
			}
			for _, cookie := range s.client.Jar.Cookies(u) {
				name := strings.TrimSpace(cookie.Name)
				if name != "" {
					names[name] = true
				}
			}
		}
	}
	if s == nil || s.curl == nil {
		return sortedRegisterCookieNames(names)
	}
	return sortedRegisterCookieNames(names)
}

func sortedRegisterCookieNames(names map[string]bool) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

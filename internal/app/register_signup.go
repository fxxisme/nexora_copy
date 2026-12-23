package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	stdhttp "net/http"
	"strings"
	"time"
)

func (s *registerSession) registerUser(ctx context.Context, deviceID, email, password string) error {
	sentinel, err := s.createSentinelToken(ctx, deviceID, "username_password_create")
	if err != nil {
		return err
	}
	headers := s.registerJSONHeaders(deviceID, registerAuthBase+"/create-account/password")
	headers["OpenAI-Sentinel-Token"] = sentinel
	body := map[string]any{"username": email, "password": password}
	text, response, err := s.requestTextResponse(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/user/register", headers, body, 200, 302)
	if err != nil {
		errText := strings.ToLower(err.Error())
		if strings.Contains(errText, "invalid_state") || strings.Contains(errText, "invalid_auth_step") {
			return fmt.Errorf("%w auth_debug={landing:%q,cookies:%v}", err, s.lastAuthorizeLanding, s.registerCookieNames())
		}
		return err
	}
	if err := registerUserResponseError(response, text); err != nil {
		return err
	}
	var resp map[string]any
	if strings.TrimSpace(text) != "" {
		_ = json.Unmarshal([]byte(text), &resp)
	}
	if msg := strings.TrimSpace(strAny(resp["message"], "")); msg != "" && strings.Contains(strings.ToLower(msg), "failed") {
		return errors.New(msg)
	}
	if page, ok := resp["page"].(map[string]any); ok {
		pageType := strings.TrimSpace(strAny(page["type"], ""))
		if pageType != "email_otp_send" {
			return fmt.Errorf("注册密码提交后返回意外步骤: %s", pageType)
		}
		s.registerOTPURL = strings.TrimSpace(strAny(resp["continue_url"], ""))
	} else if response.StatusCode == stdhttp.StatusOK {
		return errors.New("注册密码提交响应缺少下一步页面")
	}
	return nil
}

func (s *registerSession) preparePasswordSignup(ctx context.Context, deviceID string) error {
	sentinel, err := s.createSentinelToken(ctx, deviceID, "authorize_continue")
	if err != nil {
		return err
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/email-verification")
	headers["OpenAI-Sentinel-Token"] = sentinel
	text, err := s.requestText(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/passwordless/send-otp", headers, nil, 200)
	if err != nil {
		return err
	}
	var response struct {
		Page struct {
			Type string `json:"type"`
		} `json:"page"`
	}
	if err := json.Unmarshal([]byte(text), &response); err != nil {
		return fmt.Errorf("邮箱验证码步骤响应解析失败: %w", err)
	}
	if response.Page.Type != "email_otp_verification" {
		return fmt.Errorf("邮箱验证码步骤不匹配: %s", response.Page.Type)
	}
	return nil
}

type registerAuthStepError struct {
	pageType string
}

func (e *registerAuthStepError) Error() string {
	return fmt.Sprintf("接续注册需要邮箱验证，当前步骤为 %q", e.pageType)
}

func (s *registerSession) authorizeContinue(ctx context.Context, deviceID, email string) error {
	sentinel, err := s.createSentinelToken(ctx, deviceID, "authorize_continue")
	if err != nil {
		return err
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/log-in")
	headers["OpenAI-Sentinel-Token"] = sentinel
	text, err := s.requestText(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/authorize/continue", headers, map[string]any{
		"username": map[string]string{"kind": "email", "value": email},
	}, 200)
	if err != nil {
		return err
	}
	var response struct {
		Page struct {
			Type string `json:"type"`
		} `json:"page"`
	}
	if err := json.Unmarshal([]byte(text), &response); err != nil {
		return fmt.Errorf("接续注册响应解析失败: %w", err)
	}
	if response.Page.Type != "email_otp_verification" {
		return &registerAuthStepError{pageType: response.Page.Type}
	}
	return nil
}

func registerUserResponseError(resp *stdhttp.Response, body string) error {
	if resp == nil {
		return errors.New("注册密码提交未返回响应")
	}
	landingURL := strings.TrimSpace(resp.Header.Get("Location"))
	if landingURL == "" && resp.Request != nil && resp.Request.URL != nil {
		landingURL = resp.Request.URL.String()
	}
	landing := authorizeLandingSummary(landingURL, body)
	if strings.HasPrefix(landing, "login") {
		return fmt.Errorf("注册密码提交后进入登录页，未确认密码设置成功: %s", landing)
	}
	return nil
}

func (s *registerSession) sendOTP(ctx context.Context, deviceID string) error {
	if s.registerOTPURL != "" {
		otpURL := s.registerOTPURL
		s.registerOTPURL = ""
		if otpURL != registerAuthBase+"/api/accounts/email-otp/send" {
			return fmt.Errorf("注册验证码发送地址不匹配")
		}
		_, err := s.requestText(ctx, stdhttp.MethodGet, otpURL, map[string]string{
			"Referer":       registerAuthBase + "/create-account/password",
			"Oai-Device-Id": deviceID,
		}, nil, 200, 302)
		return err
	}
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/email-verification")
	delete(headers, "Content-Type")
	if _, err := s.requestText(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/email-otp/resend", headers, nil, 200, 302); err == nil {
		return nil
	}
	_, err := s.requestText(ctx, stdhttp.MethodGet, registerAuthBase+"/api/accounts/email-otp/send", map[string]string{
		"Referer":       registerAuthBase + "/create-account/password",
		"Oai-Device-Id": deviceID,
	}, nil, 200, 302)
	return err
}

func (s *registerSession) validateOTP(ctx context.Context, deviceID, code string) (string, error) {
	return s.validateOTPContinueURL(ctx, deviceID, code)
}

func (s *registerSession) validateOTPContinueURL(ctx context.Context, deviceID, code string) (string, error) {
	rawURL := registerAuthBase + "/api/accounts/email-otp/validate"
	headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/email-verification")
	sentinelPresent := false
	if sentinel, sentinelErr := s.createSentinelToken(ctx, deviceID, "email_otp_validate"); sentinelErr == nil {
		headers["OpenAI-Sentinel-Token"] = sentinel
		sentinelPresent = strings.TrimSpace(sentinel) != ""
	}
	s.lastValidateOTPDebug = registerFlowDebug{
		Referer:              registerAuthBase + "/email-verification",
		Flow:                 "email_otp_validate",
		SOTokenPresent:       strings.TrimSpace(s.sentinelSOToken) != "",
		SentinelTokenPresent: sentinelPresent,
		AccessFlowIDPresent:  strings.TrimSpace(s.accessFlowID) != "",
	}
	text, resp, err := s.requestTextResponse(ctx, stdhttp.MethodPost, rawURL, headers, map[string]any{"code": code}, 200, 302)
	if err != nil {
		headers = s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/email-verification")
		s.lastValidateOTPDebug.SentinelTokenPresent = false
		text, resp, err = s.requestTextResponse(ctx, stdhttp.MethodPost, rawURL, headers, map[string]any{"code": code}, 200, 302)
		if err != nil {
			return "", err
		}
	}
	return continueURLFromResponse(resp, text)
}

func (s *registerSession) visitAuthPage(ctx context.Context, rawURL, referer string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		rawURL = registerAuthBase + "/about-you"
	}
	if strings.HasPrefix(rawURL, "/") {
		rawURL = registerAuthBase + rawURL
	}
	if referer == "" {
		referer = registerAuthBase + "/email-verification"
	}
	_, _, err := s.requestTextResponse(ctx, stdhttp.MethodGet, rawURL, map[string]string{
		"Accept":                      "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
		"DNT":                         "1",
		"Referer":                     referer,
		"Sec-GPC":                     "1",
		"Sec-CH-UA-Arch":              s.registerSecCHUAArch(),
		"Sec-CH-UA-Bitness":           `"64"`,
		"Sec-CH-UA-Full-Version-List": registerFullVersionList(s),
		"Sec-CH-UA-Model":             `""`,
		"Sec-CH-UA-Platform-Version":  s.registerSecCHUAPlatformVersion(),
		"Sec-Fetch-Dest":              "document",
		"Sec-Fetch-Mode":              "navigate",
		"Sec-Fetch-Site":              "same-origin",
		"Sec-Fetch-User":              "?1",
		"Upgrade-Insecure-Requests":   "1",
		"X-Curl-Follow-Redirect":      "1",
	}, nil, 200)
	return err
}

func (s *registerSession) createAccount(ctx context.Context, deviceID string, profile registerProfileConfig) (string, error) {
	birthdate := profile.birthdate()
	if _, err := registerProfileAge(birthdate, time.Now().UTC()); err != nil {
		return "", err
	}
	body := map[string]any{"name": profile.name(), "birthdate": birthdate}
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		sentinel, err := s.createSentinelToken(ctx, deviceID, "oauth_create_account")
		if err != nil {
			return "", err
		}
		headers := s.registerCommonJSONHeaders(deviceID, registerAuthBase+"/about-you")
		headers["OpenAI-Sentinel-Token"] = sentinel
		s.lastCreateDebug = registerFlowDebug{
			Referer:              registerAuthBase + "/about-you",
			Flow:                 "oauth_create_account",
			SOTokenPresent:       strings.TrimSpace(s.sentinelSOToken) != "",
			SentinelTokenPresent: strings.TrimSpace(sentinel) != "",
			AccessFlowIDPresent:  strings.TrimSpace(s.accessFlowID) != "",
		}
		text, resp, err := s.requestTextResponse(ctx, stdhttp.MethodPost, registerAuthBase+"/api/accounts/create_account", headers, body, 200, 302)
		if err != nil {
			lastErr = err
			if attempt < 3 && ctx.Err() == nil && registerShouldRetryCreateAccount(err) {
				if !sleepContext(ctx, time.Duration(attempt)*time.Second) {
					return "", ctx.Err()
				}
				continue
			}
			return "", err
		}
		continueURL, err := continueURLFromResponse(resp, text)
		if err != nil {
			return "", err
		}
		if continueURL == "" {
			lastErr = fmt.Errorf(
				"create account response missing continue_url status=%d location=%q headers=%v body=%s",
				responseStatusCode(resp),
				responseLocation(resp),
				responseHeaderNames(resp),
				truncateText(strings.TrimSpace(text), 800),
			)
			if attempt < 3 {
				time.Sleep(time.Duration(attempt) * time.Second)
				continue
			}
			return "", lastErr
		}
		return continueURL, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("create account failed")
}

func registerShouldRetryCreateAccount(err error) bool {
	var exhausted *accountNetworkRetryExhaustedError
	if err == nil || errors.As(err, &exhausted) {
		return false
	}
	text := strings.ToLower(err.Error())
	return isTransientRegisterNetworkError(err) ||
		strings.Contains(text, "status=500") ||
		strings.Contains(text, "status=502") ||
		strings.Contains(text, "status=503") ||
		strings.Contains(text, "status=504")
}

func randomBirthdate() string {
	now := time.Now().UTC()
	start := time.Date(now.Year()-40, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Leave one day of margin at the lower age boundary so leap-year day-of-year
	// comparisons cannot classify an exact birthday as one year too young.
	end := time.Date(now.Year()-18, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	days := int(end.Sub(start).Hours() / 24)
	if days <= 0 {
		return end.Format("2006-01-02")
	}
	return start.AddDate(0, 0, rand.Intn(days+1)).Format("2006-01-02")
}

type registerProfileConfig struct {
	Name      string
	Birthdate string
}

func registerProfileAge(birthdate string, now time.Time) (int, error) {
	birthday, err := time.Parse("2006-01-02", birthdate)
	if err != nil {
		return 0, errors.New("注册生日格式无效")
	}
	age := now.Year() - birthday.Year()
	if now.Month() < birthday.Month() || (now.Month() == birthday.Month() && now.Day() < birthday.Day()) {
		age--
	}
	if age < 18 || age > 40 {
		return 0, errors.New("注册年龄必须在 18～40 岁之间")
	}
	return age, nil
}

func (p registerProfileConfig) name() string {
	if name := strings.TrimSpace(p.Name); name != "" {
		return name
	}
	first, last := randomName()
	return first + " " + last
}

func (p registerProfileConfig) birthdate() string {
	if birthdate := strings.TrimSpace(p.Birthdate); birthdate != "" {
		return birthdate
	}
	return randomBirthdate()
}

func randomName() (string, string) {
	firsts := []string{"James", "Robert", "John", "Michael", "David", "Mary", "Emma", "Olivia"}
	lasts := []string{"Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller"}
	return firsts[rand.Intn(len(firsts))], lasts[rand.Intn(len(lasts))]
}

func isWrongEmailOTPCode(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "wrong_email_otp_code") || strings.Contains(text, "wrong code")
}

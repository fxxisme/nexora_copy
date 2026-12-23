package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

// Use a fresh ChatGPT Web authorization, as in qweqwe.har. A candidate password
// is submitted only when the actual page offers signup or password verification.
// The browser runs the page's own CSRF, Sentinel and callback code.
func registerPendingInBrowser(ctx context.Context, session *registerSession, email, password string, profile registerProfileConfig, waitCode func(context.Context, time.Time) (string, error)) (map[string]any, error) {
	if email == "" || password == "" || waitCode == nil {
		return nil, errors.New("ChatGPT Web 接续缺少邮箱、候选密码或取码方式")
	}
	browserProxy, err := session.registerBrowserProxyURL(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("打开 ChatGPT Web 注册浏览器: %w", err)
	}
	solver := &browserSentinelSolver{proxy: browserProxy, userAgent: session.userAgent}
	defer solver.close()
	if err := solver.ensurePage(ctx); err != nil {
		return nil, fmt.Errorf("打开 ChatGPT Web 注册浏览器: %w", session.diagnoseProxyError(err))
	}
	runCtx, cancel := solver.runContext(ctx, 8*time.Minute)
	defer cancel()
	if progress, ok := ctx.Value(accountRepairProgressKey{}).(func(string)); ok {
		runCtx = context.WithValue(runCtx, accountRepairProgressKey{}, progress)
	}
	trace, err := observeRegisterBrowser(runCtx, email)
	if err != nil {
		return nil, err
	}
	flow := &webRegisterFlow{ctx: runCtx, email: email, password: password, profile: profile, waitCode: waitCode, trace: trace}
	if err := flow.authorize(); err != nil {
		return nil, err
	}
	lastPath := ""
	pathSince := time.Now()
	// Bound unexpected redirect loops without preventing a legitimate return to
	// a previously visited page after an intervening verification step.
	visits := map[string]int{}
	for runCtx.Err() == nil {
		state, err := chromedp.Run(runCtx, chromedp.Evaluate[webRegisterPage](webRegisterPageScript))
		if err != nil {
			if !sleepContext(runCtx, 250*time.Millisecond) {
				break
			}
			continue
		}
		if state.Host+state.Path != lastPath {
			lastPath = state.Host + state.Path
			pathSince = time.Now()
			visits[lastPath]++
			reportAccountRepairProgress(ctx, "ChatGPT Web 页面判断："+webRegisterPageDecision(state))
			if visits[lastPath] > 3 {
				return nil, fmt.Errorf("ChatGPT Web 页面重复进入过多：%s，保留待接续记录", state.Path)
			}
		}
		if state.Host == "chatgpt.com" && !strings.HasPrefix(state.Path, "/api/auth/callback/") {
			// Callback/session cookies may take a short time to become visible.
			return flow.session()
		} else if state.Host == "auth.openai.com" {
			if err := registerIdentityVerificationError(state.Path); err != nil {
				return nil, err
			}
			handled := true
			switch {
			case state.EmailReady && !strings.Contains(state.Path, "password"):
				err = flow.submitEmail(state)
			case state.Path == "/create-account/password" && state.PasswordReady:
				err = flow.submitPassword(state, true)
			case state.Path == "/log-in/password" && state.PasswordReady:
				err = flow.submitPassword(state, false)
			case state.Path == "/email-verification" && state.OTPReady:
				err = flow.verifyEmail(state)
			case state.Path == "/about-you" && state.NameReady:
				err = flow.submitProfile(state)
			default:
				handled = false
			}
			if err != nil {
				return nil, err
			}
			if !handled && (state.Error != "" || time.Since(pathSince) > 45*time.Second) {
				return nil, webRegisterPageError(state, email, password)
			}
		} else if time.Since(pathSince) > 45*time.Second {
			return nil, errors.New("ChatGPT Web 未进入可识别的接续页面，保留原记录")
		}
		if !sleepContext(runCtx, 300*time.Millisecond) {
			break
		}
	}
	return nil, fmt.Errorf("ChatGPT Web 注册接续中断: %w", runCtx.Err())
}

type webRegisterPage struct {
	Host          string `json:"host"`
	Path          string `json:"path"`
	EmailReady    bool   `json:"email_ready"`
	PasswordReady bool   `json:"password_ready"`
	OTPReady      bool   `json:"otp_ready"`
	NameReady     bool   `json:"name_ready"`
	Error         string `json:"error"`
}

func webRegisterPageDecision(state webRegisterPage) string {
	if state.Host != "auth.openai.com" {
		return firstNonEmpty(state.Host+state.Path, "未知页面")
	}
	switch state.Path {
	case "/log-in-or-create-account":
		return state.Path + "（账号状态待邮箱确认）"
	case "/log-in/password":
		return state.Path + "（检测到已有账号，尝试保存密码登录）"
	case "/create-account/password":
		return state.Path + "（检测到未完成注册，提交候选密码）"
	case "/email-verification":
		return state.Path + "（等待邮箱验证码）"
	case "/about-you":
		return state.Path + "（账号已创建，补全资料）"
	case "/verify-your-identity":
		return state.Path + "（身份验证未完成，已暂停自动修复）"
	default:
		return firstNonEmpty(state.Path, "未知页面") + "（等待页面分支）"
	}
}

const webRegisterPageScript = `(()=>{
 const ready=s=>[...document.querySelectorAll(s)].some(e=>!e.disabled&&e.getClientRects().length>0);
 return {host:location.hostname,path:location.pathname,email_ready:ready('input[type="email"]'),password_ready:ready('input[type="password"]'),otp_ready:ready('input[name="code"]'),name_ready:ready('input[name="name"]'),error:[...document.querySelectorAll('[role="alert"]')].map(e=>e.innerText).filter(Boolean).join(' ').slice(0,300)};
})()`

const webRegisterSessionScript = `(async()=>{const r=await fetch('/api/auth/session',{credentials:'include'});if(!r.ok)return {};const j=await r.json();return {access_token:j.accessToken||'',email:j.user?.email||''}})()`

func webRegisterPageError(state webRegisterPage, email, password string) error {
	message := strings.ReplaceAll(strings.ReplaceAll(state.Error, password, "[redacted]"), email, "[email]")
	return fmt.Errorf("ChatGPT Web 注册未完成，当前步骤 %s: %s", state.Path, firstNonEmpty(message, "页面未进入下一步，保留原记录"))
}

func fillWebRegisterProfile(ctx context.Context, profile registerProfileConfig) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	birthdateText := profile.birthdate()
	age, err := registerProfileAge(birthdateText, time.Now().UTC())
	if err != nil {
		return err
	}
	birthdate, _ := time.Parse("2006-01-02", birthdateText)
	if err := fillWebRegisterProfileField(ctx, `input[name="name"]`, profile.name()); err != nil {
		return fmt.Errorf("填写账号姓名失败: %w", err)
	}
	// Some versions ask for age and derive the hidden birthday themselves.
	ageInput, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(()=>{const e=document.querySelector('input[name="age"]');return !!e&&!e.disabled&&e.getClientRects().length>0})()`))
	if err != nil {
		return fmt.Errorf("读取账号资料控件失败: %w", err)
	}
	if ageInput {
		if err := fillWebRegisterProfileField(ctx, `input[name="age"]`, fmt.Sprint(age)); err != nil {
			return fmt.Errorf("填写账号年龄失败: %w", err)
		}
		return nil
	}
	// The auth page uses an accessible segmented date input on some versions.
	for _, part := range []struct{ name, value string }{{"month", birthdate.Format("01")}, {"day", birthdate.Format("02")}, {"year", birthdate.Format("2006")}} {
		selector := `[role="spinbutton"][data-type="` + part.name + `"]`
		selectorJSON, _ := json.Marshal(selector)
		found, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`!!document.querySelector(`+string(selectorJSON)+`)`))
		if err != nil || !found {
			controls, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`JSON.stringify([...document.querySelectorAll('input,select,[role="spinbutton"]')].map(e=>({tag:e.tagName,name:e.name,type:e.type,role:e.getAttribute('role'),part:e.getAttribute('data-type'),placeholder:e.getAttribute('placeholder'),label:e.getAttribute('aria-label'),visible:e.getClientRects().length>0})))`))
			return fmt.Errorf("账号生日输入控件与预期不符，保留待接续记录; controls=%s", controls)
		}
		if err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS(selector)), chromedp.SendKeys(chromedp.CSS(selector), part.value)); err != nil {
			return fmt.Errorf("填写生日 %s 失败: %w", part.name, err)
		}
	}
	return nil
}

// Clear through the native setter so controlled inputs observe the change.
// Selecting alone does not replace a number input's existing value.
func fillWebRegisterProfileField(ctx context.Context, selector, value string) error {
	if err := markRegisterBrowserField(ctx, selector); err != nil {
		return err
	}
	_, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(()=>{
 const e=document.querySelector('[data-nexora-step-field="true"]');
 if(!e)return false;
 Object.getOwnPropertyDescriptor(HTMLInputElement.prototype,'value').set.call(e,'');
 e.dispatchEvent(new Event('input',{bubbles:true}));
 e.dispatchEvent(new Event('change',{bubbles:true}));
 return true;
 })()`))
	if err != nil {
		return err
	}
	return fillRegisterBrowserField(ctx, selector, value)
}

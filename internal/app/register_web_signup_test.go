package app

import (
	"strings"
	"testing"
)

func TestWebRegisterPageDecision(t *testing.T) {
	for _, tc := range []struct {
		path, want string
	}{
		{"/log-in/password", "已有账号"},
		{"/create-account/password", "未完成注册"},
		{"/email-verification", "邮箱验证码"},
		{"/about-you", "账号已创建"},
		{"/verify-your-identity", "身份验证未完成"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got := webRegisterPageDecision(webRegisterPage{Host: "auth.openai.com", Path: tc.path})
			if !strings.Contains(got, tc.want) {
				t.Fatalf("decision=%q, want it to contain %q", got, tc.want)
			}
		})
	}
}

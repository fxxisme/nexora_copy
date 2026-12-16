package app

// AccountStatus is the shared SQL, JSON and export representation.
type AccountStatus string

const (
	AccountActive   AccountStatus = "active"
	AccountLimited  AccountStatus = "limited"
	AccountAbnormal AccountStatus = "abnormal"
	AccountBanned   AccountStatus = "banned"
	AccountDisabled AccountStatus = "disabled"
)

func (s AccountStatus) valid() bool {
	switch s {
	case AccountActive, AccountLimited, AccountAbnormal, AccountBanned, AccountDisabled:
		return true
	}
	return false
}

func (s AccountStatus) protected() bool {
	return s == AccountDisabled || s == AccountBanned
}

func (s AccountStatus) available() bool {
	return s == AccountActive || s == AccountLimited
}

func (a Account) repairWriteBlocked() bool {
	return a.Status.protected() || a.Status == AccountLimited || a.StatusReason == reasonIdentity
}

// Successful authorization resolves the authentication failure, but does
// not remove unrelated diagnostics or confirm a new quota.
func (a *Account) finishAuthorization() {
	if a.repairWriteBlocked() {
		return
	}
	a.Status, a.StatusReason = AccountActive, ""
	for _, reason := range []AccountStatusReason{reasonAuth, reasonOAuthClient, reasonModel} {
		if a.LastRefreshError == reason.label() {
			a.LastRefreshError, a.RefreshFailures = "", 0
		}
		if a.LastError == reason.label() {
			a.LastError, a.LastErrorAt = "", ""
		}
	}
}

type AccountStatusReason string

const (
	reasonDeactivated AccountStatusReason = "account_deactivated"
	reasonIdentity    AccountStatusReason = "identity_verification"
	reasonOAuthClient AccountStatusReason = "invalid_client"
	reasonAuth        AccountStatusReason = "authorization_invalid"
	reasonQuota       AccountStatusReason = "image_quota_exhausted"
	reasonRate        AccountStatusReason = "rate_limited"
	reasonModel       AccountStatusReason = "model_unavailable"
)

func (r AccountStatusReason) status() AccountStatus {
	switch r {
	case reasonDeactivated:
		return AccountBanned
	case reasonIdentity, reasonOAuthClient, reasonAuth, reasonModel:
		return AccountAbnormal
	case reasonQuota, reasonRate:
		return AccountLimited
	}
	return ""
}

func (r AccountStatusReason) label() string {
	switch r {
	case reasonDeactivated:
		return "账号已停用"
	case reasonIdentity:
		return "身份验证未完成"
	case reasonOAuthClient:
		return "OAuth 客户端认证失败（invalid_client）"
	case reasonAuth:
		return "授权失效"
	case reasonQuota:
		return "图片额度耗尽"
	case reasonRate:
		return "请求受限"
	case reasonModel:
		return "默认对话模型不可用"
	}
	return ""
}

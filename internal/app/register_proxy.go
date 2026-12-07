package app

import "strings"

// Apply to registration/repair selection and failover, without modifying the
// saved group or the proxy choices for ordinary account requests.
func allowRegisterProxyNode(node ProxyNode) bool {
	name := strings.ToLower(node.Name)
	for _, marker := range []string{"香港", "台湾", "台灣", "臺灣", "hk", "tw", "hong kong", "hongkong", "taiwan", "🇭🇰", "🇹🇼", "不代理", "官网", "官網"} {
		if strings.Contains(name, marker) {
			return false
		}
	}
	return true
}

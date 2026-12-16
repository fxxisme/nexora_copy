package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

type accountPool struct {
	mu           sync.Mutex
	index        int
	lastTextID   int64
	refreshSlots chan struct{}
	cfg          *Config
}

func newAccountPool(cfg *Config) *accountPool {
	return &accountPool{refreshSlots: make(chan struct{}, 8), cfg: cfg}
}

func ptrString(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

func isSignupAccessToken(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Auth struct {
			IsSignup bool `json:"is_signup"`
		} `json:"https://api.openai.com/auth"`
	}
	return json.Unmarshal(payload, &claims) == nil && claims.Auth.IsSignup
}

func parseAccountTime(value string) (time.Time, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return time.Time{}, errors.New("empty time")
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, nil
	}
	if strings.HasSuffix(text, "Z") {
		return time.Parse(time.RFC3339Nano, text)
	}
	return time.Parse(time.RFC3339Nano, text)
}

func (p *accountPool) pickTextToken(accounts []Account, planType string) (string, error) {
	return p.pickTextTokenExcluding(accounts, planType, nil)
}

func (p *accountPool) pickTextTokenExcluding(accounts []Account, planType string, excluded map[string]bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	premium := map[string]bool{"plus": true, "pro": true, "team": true}
	for signupPass := 0; signupPass < 2; signupPass++ {
		for offset := 0; offset < len(accounts); offset++ {
			idx := (p.index + offset) % len(accounts)
			a := accounts[idx]
			if a.AccessToken == "" || excluded[a.AccessToken] || !a.Status.available() || isSignupAccessToken(a.AccessToken) != (signupPass == 1) {
				continue
			}
			lower := strings.ToLower(a.Type)
			if planType == "free" {
				if premium[lower] {
					continue
				}
			} else if planType != "" {
				if lower != planType && (!premium[lower] || lower != planType) {
					continue
				}
			}
			p.index = (idx + 1) % len(accounts)
			return a.AccessToken, nil
		}
	}
	return "", errors.New("no available text account")
}

func (s *Server) pickAccountExcluding(model, resolution string, excluded map[string]bool) (Account, error) {
	return s.store.acquireImageAccount(context.Background(), isCodexImageRequest(model, resolution), codexPlanTypeFromModel(model), excluded, imageAccountConcurrency(s.cfg.ImageAccountConcurrency), s.imageRequestTimeout()+time.Minute)
}

func (s *Server) pickTextToken() (string, error) {
	account, err := s.pickTextAccountExcluding(nil, "")
	return account.AccessToken, err
}

func (s *Server) pickTextAccountExcluding(excluded map[int64]bool, planType string) (Account, error) {
	p := s.accountPool
	p.mu.Lock()
	defer p.mu.Unlock()
	where := "WHERE " + servingAccountSQL
	args := []any{}
	bind := func(v any) string { args = append(args, v); return s.store.bind(len(args)) }
	if planType == "free" {
		where += " AND LOWER(type) NOT IN ('plus','pro','team')"
	} else if planType != "" {
		where += " AND LOWER(type)=" + bind(planType)
	}
	for id, skip := range excluded {
		if skip {
			where += " AND id<>" + bind(id)
		}
	}
	for _, signup := range []string{"FALSE", "TRUE"} {
		base := where + " AND is_signup_token=" + signup
		for _, cursor := range []int64{p.lastTextID, 0} {
			items, err := readAccountRecords(s.store.db, base+" AND id>"+s.store.bind(len(args)+1)+" ORDER BY id LIMIT 1", append(args, cursor)...)
			if err != nil {
				return Account{}, err
			}
			if len(items) > 0 {
				p.lastTextID = items[0].ID
				return items[0], nil
			}
			if cursor == 0 {
				break
			}
		}
	}
	return Account{}, errors.New("no available text account")
}

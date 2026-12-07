package app

import (
	"sync"
	"testing"
)

func TestImageAccountConcurrencyOneDoesNotQueueSameAccount(t *testing.T) {
	cfg := Config{ImageAccountConcurrency: 1}
	pool := newAccountPool(&cfg)
	accounts := []Account{{AccessToken: "account-1", Status: "正常", Quota: 10}}

	start := make(chan struct{})
	results := make(chan string, 3)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, err := pool.pickTokenExcluding(accounts, false, "", nil)
			if err != nil {
				results <- "error"
				return
			}
			results <- token
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	errors := 0
	for result := range results {
		if result == "account-1" {
			successes++
		} else if result == "error" {
			errors++
		}
	}
	if successes != 1 || errors != 2 {
		t.Fatalf("same-account concurrency=1: successes=%d errors=%d, want 1/2", successes, errors)
	}
	if got := pool.inflight["account-1"]; got != 1 {
		t.Fatalf("inflight=%d, want 1", got)
	}
	pool.releaseToken("account-1")
}

func TestImageAccountConcurrencyOneAllowsOneRequestPerAccount(t *testing.T) {
	cfg := Config{ImageAccountConcurrency: 1}
	pool := newAccountPool(&cfg)
	accounts := []Account{
		{AccessToken: "account-1", Status: "正常", Quota: 10},
		{AccessToken: "account-2", Status: "正常", Quota: 10},
		{AccessToken: "account-3", Status: "正常", Quota: 10},
	}

	start := make(chan struct{})
	results := make(chan string, len(accounts))
	var wg sync.WaitGroup
	for range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, err := pool.pickTokenExcluding(accounts, false, "", nil)
			if err != nil {
				results <- "error"
				return
			}
			results <- token
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	seen := map[string]bool{}
	for result := range results {
		if result == "error" {
			t.Fatal("three available accounts should accept three concurrent requests")
		}
		if seen[result] {
			t.Fatalf("account %q was selected more than once", result)
		}
		seen[result] = true
	}
	if len(seen) != 3 {
		t.Fatalf("selected accounts=%v, want all three accounts", seen)
	}
	for token := range seen {
		pool.releaseToken(token)
	}
}

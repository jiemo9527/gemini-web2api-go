package app

import (
	"context"
	"testing"
	"time"
)

func TestAccountUsageGetDoesNotWaitForPost(t *testing.T) {
	id := addTestAccount(t, "usage-nonblocking")
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	started, release := make(chan struct{}), make(chan struct{})
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		close(started)
		<-release
		return AccountUsage{Status: "ok"}, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); accountUsageCached(context.Background(), *accountByID(id)) }()
	<-started
	readDone := make(chan struct{})
	go func() { defer close(readDone); cachedAccountUsage(*accountByID(id)) }()
	select {
	case <-readDone:
	case <-time.After(100 * time.Millisecond):
		close(release)
		<-done
		t.Fatal("GET blocked on upstream query")
	}
	close(release)
	<-done
}

func TestAccountUsageCancellationDoesNotPoisonCache(t *testing.T) {
	id := addTestAccount(t, "usage-cancel")
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	ctx, cancel := context.WithCancel(context.Background())
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		cancel()
		return AccountUsage{}, context.Canceled
	}
	accountUsageCached(ctx, *accountByID(id))
	u := cachedAccountUsage(*accountByID(id))
	if u.Status != "not_fetched" {
		t.Fatalf("cancel cached: %+v", u)
	}
}

func TestAccountUsageProxyPrefersAutomatic(t *testing.T) {
	a, b := withTwoProxies(t, false)
	setProxyField(a, func(p *Proxy) { p.SourceID = 1; p.CreatedAt = 10 })
	setProxyField(b, func(p *Proxy) { p.CreatedAt = 20 })
	p, err := accountUsageProxy(0, nil)
	if err != nil || p.ID != a {
		t.Fatalf("manual selected over automatic: %d err=%v", p.ID, err)
	}
}

func TestAccountUsageProxyRoundRobinsManual(t *testing.T) {
	a, b := withTwoProxies(t, false)
	seen := map[int64]bool{}
	for range 4 {
		p, err := accountUsageProxy(0, nil)
		if err != nil {
			t.Fatal(err)
		}
		seen[p.ID] = true
	}
	if !seen[a] || !seen[b] {
		t.Fatalf("manual pool not rotated: %v", seen)
	}
}

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type usageTransport func(*http.Request) (*http.Response, error)

func (f usageTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func slotSnapshot(id int64) [3]int {
	s := getSlot(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	return [3]int{s.inflight, len(s.minuteWin), len(s.hourWin)}
}

func TestAccountUsageRealRouteAndTransport(t *testing.T) {
	id := addTestAccount(t, "usage-route")
	_ = accountSetAuthUser(id, 2)
	p1, p2 := withTwoProxies(t, false)
	_ = p1
	bindAccountProxy(id, p2)
	proxyURL := "http://127.0.0.1:1"
	key := fmt.Sprintf("%s|%d", proxyURL, rtCfg().RequestTimeout)
	old, had := stdlibClientCache.Load(key)
	var paths, cookies []string
	body := usageFixture(`[{"data":{"viewer":{"rpcs":{"getUsageInfo":{"pools":[{"poolType":"GXU_FIVE_HOURLY","percentageUsed":0.25,"gxu":{"windowRefreshesAt":"2030-12-02T07:33:52.814742Z"}}]}}}}}]`)
	stdlibClientCache.Store(key, &http.Client{Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.String())
		cookies = append(cookies, r.Header.Get("Cookie"))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})})
	defer func() {
		if had {
			stdlibClientCache.Store(key, old)
		} else {
			stdlibClientCache.Delete(key)
		}
	}()
	before := slotSnapshot(p2)
	for range 2 {
		rec := httptest.NewRecorder()
		r := usagePostRequest()
		r.URL.Path = fmt.Sprintf("/admin/api/cookies/%d/usage", id)
		requireAuth(handleAdminCookieItem)(rec, r)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"used_percent":25`) {
			t.Fatalf("route %d %s", rec.Code, rec.Body.String())
		}
	}
	if len(paths) != 1 || paths[0] != "https://gemini.google.com/u/2/usage" || cookies[0] != accountByID(id).Cookie {
		t.Fatalf("transport routing: %v, requests=%d", paths, len(cookies))
	}
	after := slotSnapshot(p2)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("usage query consumed generation slot: before=%v after=%v", before, after)
	}
}

func TestAccountUsageRejectsCrossSite(t *testing.T) {
	id := addTestAccount(t, "usage-csrf")
	for _, r := range []*http.Request{httptest.NewRequest("POST", "/", nil), usagePostRequest()} {
		if r.Header.Get("X-Requested-With") != "" {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		rec := httptest.NewRecorder()
		handleAccountUsage(rec, r, accountByID(id))
		if rec.Code != 403 {
			t.Fatalf("cross-site status %d", rec.Code)
		}
	}
}

func TestAccountUsageGlobalConcurrency(t *testing.T) {
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	var active, peak atomic.Int32
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		n := active.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
		return AccountUsage{Status: "ok"}, nil
	}
	var wg sync.WaitGroup
	for range 6 {
		id := addTestAccount(t, "usage-parallel")
		a := *accountByID(id)
		wg.Go(func() { accountUsageCached(context.Background(), a) })
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("global concurrency %d", peak.Load())
	}
}

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const accountUsageTTL = 5 * time.Minute
const accountUsageRetryDelay = 30 * time.Second

type accountUsageEntry struct {
	mu      sync.RWMutex // guards value only; never held across network I/O
	fetchMu sync.Mutex   // serializes upstream queries for one account
	value   AccountUsage
}

var accountUsageCache = struct {
	sync.Mutex
	entries map[string]*accountUsageEntry
}{entries: map[string]*accountUsageEntry{}}
var fetchAccountUsageFn = fetchAccountUsage
var accountUsageSlots = make(chan struct{}, 2)

// Cookie/authuser replacement must never display another login's cached usage.
func accountUsageKey(a CookieAccount) string {
	return strconv.FormatInt(a.ID, 10) + ":" + xsrfKey(a.Cookie, a.AuthUser)
}

func accountUsageEntryFor(a CookieAccount, create bool) *accountUsageEntry {
	key := accountUsageKey(a)
	accountUsageCache.Lock()
	defer accountUsageCache.Unlock()
	e := accountUsageCache.entries[key]
	if e == nil && create {
		if len(accountUsageCache.entries) >= 1024 {
			accountUsageCache.entries = map[string]*accountUsageEntry{}
		}
		e = &accountUsageEntry{}
		accountUsageCache.entries[key] = e
	}
	return e
}

func notFetchedUsage() AccountUsage {
	return AccountUsage{Status: "not_fetched", Pools: []AccountUsagePool{}}
}

func (e *accountUsageEntry) snapshot() AccountUsage {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.value.CheckedAt == 0 {
		return notFetchedUsage()
	}
	return e.value
}

// cachedAccountUsage never blocks on an in-flight upstream query and never goes online.
func cachedAccountUsage(a CookieAccount) AccountUsage {
	if e := accountUsageEntryFor(a, false); e != nil {
		return e.snapshot()
	}
	return notFetchedUsage()
}

func accountUsageFresh(u AccountUsage, now int64) bool {
	if u.CheckedAt == 0 {
		return false
	}
	ttl := int64(accountUsageTTL.Seconds())
	if u.Status == "error" {
		return now-u.CheckedAt < int64(accountUsageRetryDelay.Seconds())
	}
	for _, p := range u.Pools {
		if p.ResetAt > 0 && now >= p.ResetAt {
			return false // a window has reset since this snapshot
		}
	}
	return now-u.CheckedAt < ttl
}

func accountUsageCached(ctx context.Context, a CookieAccount) AccountUsage {
	e := accountUsageEntryFor(a, true)
	e.fetchMu.Lock()
	defer e.fetchMu.Unlock()
	now := time.Now().Unix()
	if cur := e.snapshot(); accountUsageFresh(cur, now) {
		return cur
	}
	select {
	case accountUsageSlots <- struct{}{}:
		defer func() { <-accountUsageSlots }()
	case <-ctx.Done():
		// Requester gave up; don't record anything shared.
		u := e.snapshot()
		u.Status, u.Error = "error", "用量查询繁忙，请重试"
		return u
	}
	u, err := fetchAccountUsageFn(ctx, a)
	now = time.Now().Unix()
	if err != nil {
		cur := e.snapshot()
		if cur.Status == "not_fetched" {
			cur = AccountUsage{Pools: []AccountUsagePool{}}
		}
		cur.Status = "error"
		// No raw transport errors: these may contain proxy passwords or cookie material.
		cur.Error = accountUsageErrorText(err)
		if ctx.Err() != nil {
			// Client disconnect/timeout is this requester's problem, not shared state.
			return cur
		}
		cur.CheckedAt = now
		e.mu.Lock()
		e.value = cur
		e.mu.Unlock()
		return cur
	}
	u.FetchedAt, u.CheckedAt = now, now
	e.mu.Lock()
	e.value = u
	e.mu.Unlock()
	return u
}

// accountUsageErrorText 只给分类后的固定文案，不透出原始错误（可能含代理密码或 cookie）。
func accountUsageErrorText(err error) string {
	var pe *appPageStatusError
	switch {
	case errors.Is(err, errUsageNotSignedIn):
		return "Cookie 已失效（页面没有登录态），请重新导入"
	case errors.As(err, &pe) && strings.HasPrefix(pe.Location, "accounts.google.com"):
		return "Cookie 已失效（跳转到登录页），请重新导入"
	case isProxyError(err) || isMidStreamTransportErr(err):
		return "出口连接失败，请稍后重试"
	}
	return "无法读取官方用量，请检查登录态或出口后重试"
}

func handleAccountUsage(w http.ResponseWriter, r *http.Request, a *CookieAccount) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if a == nil {
		writeJSON(w, 404, map[string]string{"error": "account not found"})
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, cachedAccountUsage(*a))
		return
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeJSON(w, 403, map[string]string{"error": "cross-site usage query denied"})
		return
	}
	if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
		writeJSON(w, 403, map[string]string{"error": "X-Requested-With required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	writeJSON(w, 200, accountUsageCached(ctx, *a))
}

func fetchAccountUsage(ctx context.Context, a CookieAccount) (AccountUsage, error) {
	avoid := map[int64]bool{}
	for attempt := 0; attempt < maxProxyRetries; attempt++ {
		p, err := accountUsageProxy(a.ProxyID, avoid)
		if err != nil {
			return AccountUsage{}, err
		}
		body, err := fetchAccountUsagePage(ctx, a, p.URL)
		if err == nil {
			return parseAccountUsage(body)
		}
		if ctx.Err() != nil || (!isProxyError(err) && !isMidStreamTransportErr(err)) || p.ID == 0 {
			return AccountUsage{}, err
		}
		avoid[p.ID] = true
		recordProxyResult(p.ID, false, "usage page: proxy connection failed")
	}
	return AccountUsage{}, fmt.Errorf("usage proxy retries exhausted")
}

var accountUsageProxyCursor uint64

// accountUsageProxy mirrors pickProxyPreferring's order (bound manual proxy,
// else newest automatic proxy, else round-robin manual) but only checks
// availability: usage queries have their own global semaphore and must not
// spend the generation RPM/RPH windows.
func accountUsageProxy(prefer int64, avoid map[int64]bool) (Proxy, error) {
	proxyMu.RLock()
	n := len(proxyCache)
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	var pool []Proxy
	var bound *Proxy
	for _, p := range proxyCache {
		if avoid[p.ID] {
			continue
		}
		if p.ID == prefer && p.Enabled {
			cp := p
			bound = &cp
		}
		if proxyUsable(p, now, cd) {
			pool = append(pool, p)
		}
	}
	proxyMu.RUnlock()
	if bound != nil && rtCfg().StrictProxyBinding {
		if proxyUsable(*bound, now, cd) {
			return *bound, nil
		}
		return Proxy{}, fmt.Errorf("bound proxy unavailable")
	}
	if bound != nil && bound.SourceID == 0 && proxyUsable(*bound, now, cd) {
		return *bound, nil
	}
	if len(pool) > 0 {
		if hasAutoProxy(pool) {
			sort.SliceStable(pool, func(i, j int) bool {
				ai, aj := pool[i].SourceID > 0, pool[j].SourceID > 0
				if ai != aj {
					return ai
				}
				return pool[i].CreatedAt > pool[j].CreatedAt
			})
			return pool[0], nil
		}
		i := atomic.AddUint64(&accountUsageProxyCursor, 1) - 1
		return pool[int(i%uint64(len(pool)))], nil
	}
	if (n == 0 && !anyProxySourceEnabled()) || rtCfg().FallbackDirect {
		return Proxy{}, nil
	}
	kickProxySources()
	return Proxy{}, fmt.Errorf("proxy unavailable")
}

// One read-only document GET per cache miss, no /app request, RPC or generation.
// Idle cost is zero: only the manual 「用量」 button (POST) triggers it.
func fetchAccountUsagePage(ctx context.Context, a CookieAccount, proxyURL string) ([]byte, error) {
	ep := geminiBase(a.AuthUser) + "/usage"
	headers := appPageHeaders()
	headers["Cookie"] = a.Cookie
	var reader io.ReadCloser
	var status int
	var location string
	if proxyURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return nil, err
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return nil, err
		}
		reader, status, location = resp.Body, resp.StatusCode, resp.Header.Get("Location")
	} else {
		req, err := fhttp.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return nil, err
		}
		applyBrowserFHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getTLSClient().Do(req)
		if err != nil {
			return nil, err
		}
		reader, status, location = resp.Body, resp.StatusCode, resp.Header.Get("Location")
	}
	defer reader.Close()
	if status != http.StatusOK {
		return nil, appPageError(status, location, a.Cookie)
	}
	const maxPage = 8 << 20
	b, err := io.ReadAll(io.LimitReader(reader, maxPage+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxPage {
		return nil, fmt.Errorf("usage page too large")
	}
	return b, nil
}

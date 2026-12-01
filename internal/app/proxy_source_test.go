package app

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseProxyListFormats(t *testing.T) {
	cases := []struct {
		name, body, scheme string
		want               []string
	}{
		{"crlf lines", "1.2.3.4:8080\r\n5.6.7.8:9090\r\n", "http",
			[]string{"http://1.2.3.4:8080", "http://5.6.7.8:9090"}},
		{"comma + dup", "1.2.3.4:8080,1.2.3.4:8080;9.9.9.9:1", "socks5",
			[]string{"socks5://1.2.3.4:8080", "socks5://9.9.9.9:1"}},
		{"ip:port:user:pass", "1.2.3.4:8080:u1:p1", "http",
			[]string{"http://u1:p1@1.2.3.4:8080"}},
		{"user:pass@ip:port", "u2:p2@1.2.3.4:8080", "http",
			[]string{"http://u2:p2@1.2.3.4:8080"}},
		{"full url keeps own scheme+auth", "socks5h://u:p@1.2.3.4:1080", "http",
			[]string{"socks5h://u:p@1.2.3.4:1080"}},
		{"json objects", `{"code":0,"data":[{"ip":"1.2.3.4","port":8080},{"host":"5.6.7.8","port":"81","user":"a","pass":"b"}]}`, "http",
			[]string{"http://1.2.3.4:8080", "http://a:b@5.6.7.8:81"}},
		{"json strings", `{"data":["1.2.3.4:8080","x"]}`, "http",
			[]string{"http://1.2.3.4:8080"}},
		{"json protocol field", `[{"ip":"1.2.3.4","port":1080,"protocol":"SOCKS5"}]`, "http",
			[]string{"socks5://1.2.3.4:1080"}},
		{"error text", `{"code":113,"msg":"白名单未添加"}`, "http", nil},
		{"plain error", "余额不足", "http", nil},
		{"bad port", "1.2.3.4:99999", "http", nil},
	}
	for _, c := range cases {
		got := parseProxyList(c.body, c.scheme)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestMaskProxyURL(t *testing.T) {
	if got := maskProxyURL("http://u:secret@1.2.3.4:80"); strings.Contains(got, "secret") {
		t.Fatalf("password leaked: %s", got)
	}
	if got := maskProxyURL("http://1.2.3.4:80"); got != "http://1.2.3.4:80" {
		t.Fatalf("got %s", got)
	}
}

func TestProxyUsableExpired(t *testing.T) {
	now := time.Now().Unix()
	if proxyUsable(Proxy{Enabled: true, ExpiresAt: now - 1}, now, 120) {
		t.Fatal("expired auto proxy must not be usable")
	}
	if !proxyUsable(Proxy{Enabled: true, ExpiresAt: now + 60}, now, 120) {
		t.Fatal("unexpired auto proxy should be usable")
	}
	if !proxyUsable(Proxy{Enabled: true}, now, 120) {
		t.Fatal("manual proxy (no expiry) should be usable")
	}
}

// withProxySourceEnv 清空代理池 / 提取源，打桩验活，结束后恢复。
func withProxySourceEnv(t *testing.T, verify func(string) error) {
	t.Helper()
	clean := func() {
		_, _ = getDB().Exec(`DELETE FROM proxies`)
		_, _ = getDB().Exec(`DELETE FROM proxy_sources`)
		loadProxies()
	}
	clean()
	old := verifyProxyFn
	if verify == nil {
		verify = func(string) error { return nil }
	}
	verifyProxyFn = verify
	rtMu.Lock()
	oldCfg := rtVal
	rtVal = RuntimeConfig{PerIPConcurrent: 5, PerIPRPM: 30, PerIPRPH: 80, ProxyCooldownMin: 120, RequestTimeout: 5}
	rtMu.Unlock()
	t.Cleanup(func() {
		verifyProxyFn = old
		rtMu.Lock()
		rtVal = oldCfg
		rtMu.Unlock()
		clean()
	})
}

// fakeExtractAPI 每次调用返回 n 个新的 ip:port。
func fakeExtractAPI(t *testing.T, n int) (*httptest.Server, *int64) {
	t.Helper()
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := atomic.AddInt64(&calls, 1)
		for i := 0; i < n; i++ {
			fmt.Fprintf(w, "10.%d.0.%d:%d\r\n", c, i+1, 8000+i)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func sourceProxies(id int64) []Proxy {
	var out []Proxy
	for _, p := range listProxies() {
		if p.SourceID == id {
			out = append(out, p)
		}
	}
	return out
}

func TestProxySourceRefillAndReplace(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, calls := fakeExtractAPI(t, 1)
	id, err := proxySourceCreate(ProxySource{Name: "jp", APIURL: srv.URL, PoolSize: 3, TTLSec: 600, MaxFails: 2, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	maintainProxySources()
	ps := sourceProxies(id)
	if len(ps) != 3 {
		t.Fatalf("want 3 auto proxies, got %d", len(ps))
	}
	if *calls != 3 {
		t.Fatalf("num=1 API should be called 3 times, got %d", *calls)
	}
	for _, p := range ps {
		if p.ExpiresAt == 0 || !strings.HasPrefix(p.URL, "http://10.") {
			t.Fatalf("bad auto proxy %+v", p)
		}
	}

	// 一个到期、一个连续失败够数 → 下一轮各换掉一个
	_, _ = getDB().Exec(`UPDATE proxies SET expires_at=? WHERE id=?`, time.Now().Unix()-1, ps[0].ID)
	loadProxies()
	recordProxyResult(ps[1].ID, false, "boom")
	recordProxyResult(ps[1].ID, false, "boom")
	maintainProxySources()
	now := sourceProxies(id)
	if len(now) != 3 {
		t.Fatalf("pool should be refilled to 3, got %d", len(now))
	}
	for _, p := range now {
		if p.ID == ps[0].ID || p.ID == ps[1].ID {
			t.Fatalf("expired/failed proxy #%d should have been replaced", p.ID)
		}
	}
	if *calls != 5 {
		t.Fatalf("want 5 API calls total, got %d", *calls)
	}
}

func TestProxySourceVerifyRejects(t *testing.T) {
	withProxySourceEnv(t, func(u string) error {
		if strings.Contains(u, ".0.1:") {
			return errors.New("验活失败: 超时")
		}
		return nil
	})
	srv, _ := fakeExtractAPI(t, 2) // 每批里 .0.1 坏、.0.2 好
	id, _ := proxySourceCreate(ProxySource{Name: "v", APIURL: srv.URL, PoolSize: 2, TTLSec: 600, Verify: true})
	proxySourceMu.Lock()
	res, err := refillProxySource(*proxySourceByID(id))
	proxySourceMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 2 || res.Calls != 2 || len(res.Rejected) != 2 {
		t.Fatalf("unexpected result %+v", res)
	}
	for _, p := range sourceProxies(id) {
		if strings.Contains(p.URL, ".0.1:") {
			t.Fatalf("bad proxy got into pool: %s", p.URL)
		}
	}
}

func TestProxySourceAPIErrorBacksOff(t *testing.T) {
	withProxySourceEnv(t, nil)
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		w.Write([]byte(`{"code":113,"msg":"请添加白名单"}`))
	}))
	defer srv.Close()
	id, _ := proxySourceCreate(ProxySource{Name: "e", APIURL: srv.URL, PoolSize: 2})
	maintainProxySources()
	maintainProxySources() // 退避中，不应再打
	if calls != 1 {
		t.Fatalf("want 1 call under backoff, got %d", calls)
	}
	s := proxySourceByID(id)
	if !strings.Contains(s.LastError, "白名单") {
		t.Fatalf("last_error should carry API message, got %q", s.LastError)
	}
}

func TestProxySourceEmptyPoolDoesNotFallBackDirect(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("no ip"))
	}))
	defer srv.Close()
	if _, err := proxySourceCreate(ProxySource{Name: "x", APIURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	_, ok, err := acquireSlot(0)
	if ok || err == nil || !strings.Contains(err.Error(), "proxy_unavailable") {
		t.Fatalf("empty source-backed pool must not go direct: ok=%v err=%v", ok, err)
	}
	if _, err := keepaliveProxyURL(); err == nil {
		t.Fatal("keepalive must not go direct when a source is configured")
	}
}

func TestProxySourceDeleteRemovesAutoProxies(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, _ := fakeExtractAPI(t, 2)
	id, _ := proxySourceCreate(ProxySource{Name: "d", APIURL: srv.URL, PoolSize: 2})
	if _, err := proxyCreate("manual", "http://127.0.0.1:1", 1); err != nil {
		t.Fatal(err)
	}
	maintainProxySources()
	if len(sourceProxies(id)) != 2 {
		t.Fatal("setup: want 2 auto proxies")
	}
	if err := proxySourceDelete(id); err != nil {
		t.Fatal(err)
	}
	all := listProxies()
	if len(all) != 1 || all[0].SourceID != 0 {
		t.Fatalf("only the manual proxy should remain, got %+v", all)
	}
}

func TestNormalizeProxySource(t *testing.T) {
	bad := []ProxySource{
		{Name: "", APIURL: "http://a"},
		{Name: "a", APIURL: "ftp://a"},
		{Name: "a", APIURL: "http://a", Scheme: "socks4"},
		{Name: "a", APIURL: "http://a", PoolSize: 999},
	}
	for _, s := range bad {
		if err := normalizeProxySource(&s); err == nil {
			t.Errorf("want error for %+v", s)
		}
	}
	s := ProxySource{Name: " a ", APIURL: " http://a ", Scheme: "SOCKS5"}
	if err := normalizeProxySource(&s); err != nil || s.Scheme != "socks5" || s.PoolSize != 3 || s.MaxFails != 2 {
		t.Fatalf("normalize: %+v %v", s, err)
	}
}

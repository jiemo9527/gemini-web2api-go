package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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

// withProxySourceEnv 清空代理池 / 提取源，打桩验活和探测，结束后恢复。
func withProxySourceEnv(t *testing.T, verify func(string) error) {
	t.Helper()
	clean := func() {
		_, _ = getDB().Exec(`DELETE FROM proxies`)
		_, _ = getDB().Exec(`DELETE FROM proxy_sources`)
		loadProxies()
		proxySourceSchedMu.Lock()
		proxySourceNextFetch = map[int64]time.Time{}
		proxySourceNextProbe = map[int64]time.Time{}
		proxySourceSchedMu.Unlock()
	}
	clean()
	proxyDemandAt.Store(time.Now().Unix())
	oldV, oldP := verifyProxyFn, probeProxyFn
	oldIP := proxyExitIPFn
	proxyExitIPFn = func(context.Context, string) (string, error) { return "8.8.4.4", nil }
	t.Cleanup(func() { proxyExitIPFn = oldIP })
	if verify == nil {
		verify = func(string) error { return nil }
	}
	verifyProxyFn = verify
	probeProxyFn = func(string) error { return nil }
	rtMu.Lock()
	oldCfg := rtVal
	rtVal = RuntimeConfig{PerIPConcurrent: 5, PerIPRPM: 30, PerIPRPH: 80, ProxyCooldownMin: 120, RequestTimeout: 5}
	rtMu.Unlock()
	t.Cleanup(func() {
		verifyProxyFn, probeProxyFn = oldV, oldP
		rtMu.Lock()
		rtVal = oldCfg
		rtMu.Unlock()
		clean()
	})
}

// fakeExtractAPI 每次调用按 num 参数返回 num 个新的 ip:port（不带 num 时 1 个）。
func fakeExtractAPI(t *testing.T) (*httptest.Server, *int64) {
	t.Helper()
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := atomic.AddInt64(&calls, 1)
		n := 1
		fmt.Sscanf(r.URL.Query().Get("num"), "%d", &n)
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

func TestWithBatchSize(t *testing.T) {
	got := withBatchSize("http://a/iplist?custom=1&num=1&region=jp", 3)
	if !strings.Contains(got, "num=3") || !strings.Contains(got, "region=jp") || !strings.Contains(got, "custom=1") {
		t.Fatalf("num not rewritten: %s", got)
	}
	if got := withBatchSize("http://a/iplist?count=1", 3); got != "http://a/iplist?count=1" {
		t.Fatalf("URL without num must be left alone: %s", got)
	}
}

// 滚动提取：没到间隔不提；到了提一批；到上限不提。
func TestProxySourceRollingFetch(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, calls := fakeExtractAPI(t)
	id, err := proxySourceCreate(ProxySource{Name: "jp", APIURL: srv.URL + "/?num=1", BatchSize: 2,
		FetchInterval: 60, MaxPool: 4, SoftTTL: 240, HardTTL: 360, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	maintainProxySources() // 第一轮：池子空，马上提一批 2 个
	if n := len(sourceProxies(id)); n != 2 || *calls != 1 {
		t.Fatalf("first round: want 2 proxies / 1 call, got %d / %d", n, *calls)
	}
	maintainProxySources() // 还没到间隔、可用 2 个不算快空 → 不提
	if *calls != 1 {
		t.Fatalf("should wait for fetch interval, calls=%d", *calls)
	}
	// 拨快调度时钟：到间隔了 → 再提一批，到上限 4
	proxySourceSchedMu.Lock()
	proxySourceNextFetch[id] = time.Now().Add(-time.Second)
	proxySourceSchedMu.Unlock()
	maintainProxySources()
	if n := len(sourceProxies(id)); n != 4 || *calls != 2 {
		t.Fatalf("second batch: want 4 / 2, got %d / %d", n, *calls)
	}
	proxySourceSchedMu.Lock()
	proxySourceNextFetch[id] = time.Now().Add(-time.Second)
	proxySourceSchedMu.Unlock()
	maintainProxySources() // 到上限了，不提
	if *calls != 2 {
		t.Fatalf("pool is full; should not fetch, calls=%d", *calls)
	}
	// 两批的到期时间要能错开（同批相同、不同批不同由入池时刻决定，这里只验有值）
	for _, p := range sourceProxies(id) {
		if p.SoftExpiresAt == 0 || p.ExpiresAt == 0 || p.SoftExpiresAt > p.ExpiresAt {
			t.Fatalf("bad expiry %+v", p)
		}
	}
}

func TestProxySoftAndHardExpiry(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "e", APIURL: srv.URL + "/?num=1", BatchSize: 2, MaxPool: 10,
		SoftTTL: 240, HardTTL: 360})
	maintainProxySources()
	ps := sourceProxies(id)
	if len(ps) != 2 {
		t.Fatalf("setup: want 2, got %d", len(ps))
	}
	now := time.Now().Unix()
	_, _ = getDB().Exec(`UPDATE proxies SET soft_expires_at=? WHERE id=?`, now-1, ps[0].ID)
	_, _ = getDB().Exec(`UPDATE proxies SET soft_expires_at=?, expires_at=? WHERE id=?`, now-10, now-1, ps[1].ID)
	loadProxies()
	if proxyUsableByID(ps[0].ID) {
		t.Fatal("soft-expired proxy must not get new requests")
	}
	reapAutoProxies(map[int64]ProxySource{id: *proxySourceByID(id)})
	left := map[int64]bool{}
	for _, p := range sourceProxies(id) {
		left[p.ID] = true
	}
	if !left[ps[0].ID] || left[ps[1].ID] {
		t.Fatalf("soft-expired should stay until hard expiry; hard-expired should be deleted: %v", left)
	}
	if s := proxySourceByID(id); s.Retired != 1 {
		t.Fatalf("retired count: %+v", s)
	}
}

func TestProxySourceVerifyRejectsOnce(t *testing.T) {
	var verifyCalls int64
	withProxySourceEnv(t, func(u string) error {
		atomic.AddInt64(&verifyCalls, 1)
		if strings.Contains(u, ".0.1:") {
			return errors.New("验活失败: 超时")
		}
		return nil
	})
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "v", APIURL: srv.URL + "/?num=1", BatchSize: 3, MaxPool: 10, Verify: true})
	proxySourceMu.Lock()
	res, err := fetchProxyBatch(*proxySourceByID(id), 10)
	proxySourceMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 2 || len(res.Rejected) != 1 || verifyCalls != 3 {
		t.Fatalf("each candidate verified once, bad dropped: %+v verifyCalls=%d", res, verifyCalls)
	}
}

func TestProxyProbeRemovesDead(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "p", APIURL: srv.URL + "/?num=1", BatchSize: 3, MaxPool: 10, ProbeInterval: 30})
	maintainProxySources()
	if len(sourceProxies(id)) != 3 {
		t.Fatal("setup: want 3")
	}
	probeProxyFn = func(u string) error {
		if strings.Contains(u, ".0.2:") {
			return errors.New("代理拒绝 CONNECT：HTTP 611 白名单不存在")
		}
		return nil
	}
	probeSourceProxies(*proxySourceByID(id))
	for _, p := range sourceProxies(id) {
		if strings.Contains(p.URL, ".0.2:") {
			t.Fatal("dead proxy should be removed by probe")
		}
	}
	if len(sourceProxies(id)) != 2 {
		t.Fatal("healthy proxies must stay")
	}
}

func TestAutoProxyFailOnceRemoved(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "f", APIURL: srv.URL + "/?num=1", BatchSize: 2, MaxPool: 2})
	maintainProxySources()
	ps := sourceProxies(id)
	recordProxyResult(ps[0].ID, false, "upstream returned no content frame")
	if proxyUsableByID(ps[0].ID) {
		t.Fatal("auto proxy should leave rotation after one failure")
	}
	reapAutoProxies(map[int64]ProxySource{id: *proxySourceByID(id)})
	for _, p := range sourceProxies(id) {
		if p.ID == ps[0].ID {
			t.Fatal("failed auto proxy should be deleted")
		}
	}
}

func TestPickPrefersNewestAutoProxy(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "n", APIURL: srv.URL + "/?num=1", BatchSize: 1, MaxPool: 10})
	src := *proxySourceByID(id)
	old, _ := autoProxyCreate(src, "http://10.99.0.1:1")
	_, _ = getDB().Exec(`UPDATE proxies SET created_at=created_at-100 WHERE id=?`, old)
	loadProxies()
	newer, _ := autoProxyCreate(src, "http://10.99.0.2:1")
	manual, _ := proxyCreate("m", "http://10.99.0.3:1", 1)
	p, ok, _ := pickProxyPreferring(old, nil) // 即使账号绑着旧的，也挑最新的
	if !ok || p.ID != newer {
		t.Fatalf("want newest auto proxy #%d, got #%d", newer, p.ID)
	}
	releaseSlot(p.ID)
	_ = manual
}

func TestProxySourceAPIErrorBacksOff(t *testing.T) {
	withProxySourceEnv(t, nil)
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		w.Write([]byte(`{"code":113,"msg":"请添加白名单"}`))
	}))
	defer srv.Close()
	id, _ := proxySourceCreate(ProxySource{Name: "e", APIURL: srv.URL})
	maintainProxySources()
	maintainProxySources() // 退避中，不应再打
	if calls != 1 {
		t.Fatalf("want 1 call under backoff, got %d", calls)
	}
	if s := proxySourceByID(id); !strings.Contains(s.LastError, "白名单") {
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
	srv, _ := fakeExtractAPI(t)
	id, _ := proxySourceCreate(ProxySource{Name: "d", APIURL: srv.URL + "/?num=1", BatchSize: 2, MaxPool: 2})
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
		{Name: "a", APIURL: "http://a", MaxPool: 999},
		{Name: "a", APIURL: "http://a", FetchInterval: 5},
		{Name: "a", APIURL: "http://a", SoftTTL: 500, HardTTL: 300},
		{Name: "a", APIURL: "http://a", ProbeInterval: 3},
	}
	for _, s := range bad {
		if err := normalizeProxySource(&s); err == nil {
			t.Errorf("want error for %+v", s)
		}
	}
	s := ProxySource{Name: " a ", APIURL: " http://a ", Scheme: "SOCKS5"}
	if err := normalizeProxySource(&s); err != nil || s.Scheme != "socks5" || s.BatchSize != 2 ||
		s.FetchInterval != 60 || s.MaxPool != 8 {
		t.Fatalf("normalize: %+v %v", s, err)
	}
}

func TestIdlePoolShrinksAndRecovers(t *testing.T) {
	withProxySourceEnv(t, nil)
	srv, calls := fakeExtractAPI(t)
	id, err := proxySourceCreate(ProxySource{Name: "i", APIURL: srv.URL + "/?num=1", BatchSize: 2,
		FetchInterval: 60, MaxPool: 6, IdlePool: 2, IdleAfter: 600, SoftTTL: 240, HardTTL: 360})
	if err != nil {
		t.Fatal(err)
	}
	due := func() {
		proxySourceSchedMu.Lock()
		proxySourceNextFetch[id] = time.Now().Add(-time.Second)
		proxySourceSchedMu.Unlock()
	}
	// 空闲：最后一次请求在 20 分钟前 → 只补到 2 个
	proxyDemandAt.Store(time.Now().Add(-20 * time.Minute).Unix())
	maintainProxySources()
	due()
	maintainProxySources()
	if n := len(sourceProxies(id)); n != 2 {
		t.Fatalf("idle: want 2 proxies, got %d (calls %d)", n, *calls)
	}
	if s := proxySourceByID(id); !s.Idle || s.Target != 2 {
		t.Fatalf("idle state wrong: %+v", s)
	}
	before := *calls
	due()
	maintainProxySources()
	if *calls != before {
		t.Fatal("idle pool already at idle_pool; must not fetch")
	}
	// 来请求了 → 立刻按上限补，不等间隔
	markProxyDemand()
	maintainProxySources()
	if n := len(sourceProxies(id)); n != 4 {
		t.Fatalf("after demand: one batch should land immediately, got %d", n)
	}
	if s := proxySourceByID(id); s.Idle || s.Target != 6 {
		t.Fatalf("busy state wrong: %+v", s)
	}
}

func TestIdleAfterZeroMeansAlwaysBusy(t *testing.T) {
	s := ProxySource{MaxPool: 8, IdlePool: 2, IdleAfter: 0}
	proxyDemandAt.Store(time.Now().Add(-48 * time.Hour).Unix())
	defer proxyDemandAt.Store(time.Now().Unix())
	if n, idle := s.poolTarget(time.Now()); n != 8 || idle {
		t.Fatalf("idle_after=0 should never shrink: %d %v", n, idle)
	}
}

// 验活只做 CONNECT + TLS 握手：经一个真的 CONNECT 代理连到本地 TLS 服务器，
// 断言握手成功且服务器一个 HTTP 请求都没收到。
func TestVerifyIsHandshakeOnly(t *testing.T) {
	var httpHits int64
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&httpHits, 1)
	}))
	defer tlsSrv.Close()
	target := strings.TrimPrefix(tlsSrv.URL, "https://")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				up, err := net.Dial("tcp", target) // 不管客户端要连哪，都接到本地 TLS 服务器
				if err != nil {
					return
				}
				defer up.Close()
				io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				go io.Copy(up, br)
				io.Copy(c, up)
			}(c)
		}
	}()
	proxyURL := "http://" + ln.Addr().String()
	// 本地证书不是 gemini.google.com 的，握手会因证书校验失败——但这证明隧道通了、
	// 走到了 TLS 这一步；把校验失败和「代理拒绝 / 连不上」区分开即可。
	err = verifyProxyReal(proxyURL)
	if err == nil || !strings.Contains(err.Error(), "TLS 握手") {
		t.Fatalf("want TLS-stage error through a working tunnel, got %v", err)
	}
	if atomic.LoadInt64(&httpHits) != 0 {
		t.Fatal("verify must not send any HTTP request")
	}
	// 代理拒绝 CONNECT：在隧道阶段就失败
	bad := fakeConnectProxy(t, "611 Authentication Required", "白名单不存在")
	if err := verifyProxyReal(bad); err == nil || !strings.Contains(err.Error(), "611") {
		t.Fatalf("want 611 rejection, got %v", err)
	}
	if err := probeProxyReal(bad); err == nil || !strings.Contains(err.Error(), "白名单不存在") {
		t.Fatalf("probe: want rejection body, got %v", err)
	}
	if err := probeProxyReal(proxyURL); err != nil {
		t.Fatalf("probe through working proxy should pass: %v", err)
	}
}

// 空闲时池子空了：一轮只提一次，验不过不 10 秒后补提，等提取间隔。
func TestIdleEmptyPoolFetchesOncePerInterval(t *testing.T) {
	withProxySourceEnv(t, func(string) error { return errors.New("dead") })
	srv, calls := fakeExtractAPI(t)
	id, err := proxySourceCreate(ProxySource{Name: "e", APIURL: srv.URL + "/?num=1", BatchSize: 4,
		FetchInterval: 60, MaxPool: 8, IdlePool: 2, IdleAfter: 600, SoftTTL: 240, HardTTL: 360, Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	proxyDemandAt.Store(time.Now().Add(-20 * time.Minute).Unix())
	maintainProxySources()
	if *calls != 1 {
		t.Fatalf("idle empty pool: want 1 extract call, got %d", *calls)
	}
	// 模拟 10 秒后再巡检（last_fetch 往前推），空闲时不该提前补提
	_, _ = getDB().Exec(`UPDATE proxy_sources SET last_fetch=? WHERE id=?`, time.Now().Add(-15*time.Second).Unix(), id)
	maintainProxySources()
	if *calls != 1 {
		t.Fatalf("idle: must wait for fetch interval, got %d calls", *calls)
	}
	// 忙时同样的情况：一轮连提 3 次，之后 10 秒可提前补
	proxyDemandAt.Store(time.Now().Unix())
	proxySourceSchedMu.Lock()
	proxySourceNextFetch[id] = time.Now().Add(-time.Second)
	proxySourceSchedMu.Unlock()
	maintainProxySources()
	if *calls != 1+proxySourceUrgentCalls {
		t.Fatalf("busy empty pool: want %d calls, got %d", 1+proxySourceUrgentCalls, *calls)
	}
}

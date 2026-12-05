package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestProxyCheckReportsWithoutMutating(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, err := proxyCreate("disabled", "http://user:secret@proxy.example:8080", 1)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	_ = proxyUpdate(id, "", "", &off, nil)
	before := listProxies()
	old := proxyHealthCheckFn
	t.Cleanup(func() { proxyHealthCheckFn = old })
	var calls atomic.Int32
	proxyHealthCheckFn = func(ctx context.Context, raw string) error {
		calls.Add(1)
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("missing deadline")
		}
		if raw != before[0].URL {
			return errors.New("wrong proxy")
		}
		return nil
	}
	w := proxyToolsRequest(t, fmt.Sprintf("/admin/api/proxies/%d/check", id), "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) || calls.Load() != 1 {
		t.Fatalf("%d %s calls=%d", w.Code, w.Body.String(), calls.Load())
	}
	if !reflect.DeepEqual(before, listProxies()) {
		t.Fatal("health check mutated pool")
	}
	w = proxyToolsRequest(t, "/admin/api/proxies/999999/check", "")
	if w.Code != 404 || calls.Load() != 1 {
		t.Fatalf("missing id: %d", w.Code)
	}
	proxyHealthCheckFn = func(context.Context, string) error { return errors.New("dial secret@proxy.example failed") }
	w = proxyToolsRequest(t, fmt.Sprintf("/admin/api/proxies/%d/check", id), "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret") || !strings.Contains(w.Body.String(), `"ok":false`) {
		t.Fatalf("unsafe failure: %d %s", w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(before, listProxies()) {
		t.Fatal("failed health check mutated pool")
	}
}

func TestProxyImportLimitsAndGuards(t *testing.T) {
	withProxySourceEnv(t, nil)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"text":""}`, 400},
		{`{"text":"one"} {}`, 400},
		{`{"text":"` + strings.Repeat("x", proxyImportMaxBytes) + `"}`, 400},
		{fmt.Sprintf(`{"text":%q}`, strings.Repeat("http://p.example:80\n", 201)), 400},
	} {
		w := proxyToolsRequest(t, "/admin/api/proxies/import", tc.body)
		if w.Code != tc.want {
			t.Errorf("got=%d want=%d", w.Code, tc.want)
		}
	}
	if len(listProxies()) != 0 {
		t.Fatal("rejected input changed pool")
	}
	for _, path := range []string{"/admin/api/proxies/import", "/admin/api/proxies/1/check"} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(method, path, strings.NewReader(`{"text":"http://p.example:80"}`))
			handleAdminProxyItem(w, r)
			want := 403
			if method == http.MethodGet {
				want = 405
			}
			if w.Code != want {
				t.Errorf("%s %s=%d want %d", method, path, w.Code, want)
			}
		}
	}
}

func TestProxyImportConcurrentDedup(t *testing.T) {
	withProxySourceEnv(t, nil)
	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			r := httptest.NewRequest(http.MethodPost, "/admin/api/proxies/import", strings.NewReader(`{"text":"http://p.example:80#node"}`))
			r.Header.Set("X-Requested-With", "XMLHttpRequest")
			w := httptest.NewRecorder()
			handleAdminProxyItem(w, r)
			done <- w.Code
		}()
	}
	for i := 0; i < 2; i++ {
		if code := <-done; code != 200 {
			t.Fatalf("code=%d", code)
		}
	}
	if len(listProxies()) != 1 {
		t.Fatalf("count=%d", len(listProxies()))
	}
}

func TestProxyCheckGlobalConcurrencyAndCancel(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, _ := proxyCreate("node", "http://p.example:80", 1)
	old := proxyHealthCheckFn
	defer func() { proxyHealthCheckFn = old }()
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	defer close(release)
	proxyHealthCheckFn = func(ctx context.Context, _ string) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 4)
	for i := 0; i < 4; i++ {
		go func() {
			r := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/api/proxies/%d/check", id), nil).WithContext(ctx)
			r.Header.Set("X-Requested-With", "XMLHttpRequest")
			w := httptest.NewRecorder()
			handleAdminProxyItem(w, r)
			done <- w.Code
		}()
	}
	for i := 0; i < 4; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("checks did not enter")
		}
	}
	w := proxyToolsRequest(t, fmt.Sprintf("/admin/api/proxies/%d/check", id), "")
	if w.Code != 429 {
		t.Fatalf("fifth=%d", w.Code)
	}
	cancel()
	for i := 0; i < 4; i++ {
		select {
		case code := <-done:
			if code != 200 {
				t.Errorf("code %d", code)
			}
		case <-time.After(time.Second):
			t.Fatal("cancel did not release check")
		}
	}
	if len(proxyHealthSlots) != 0 {
		t.Fatal("slot leaked")
	}
}

func TestProxyImportVmessDedupsDisplayNames(t *testing.T) {
	withProxySourceEnv(t, nil)
	makeLink := func(ps string) string {
		raw, _ := json.Marshal(map[string]any{"add": "vm.example", "port": 443, "id": testUUID, "net": "tcp", "ps": ps})
		return "vmess://" + base64.StdEncoding.EncodeToString(raw)
	}
	a, b := makeLink("原节点"), makeLink("新备注")
	body, _ := json.Marshal(map[string]string{"text": a + "\n" + b})
	w := proxyToolsRequest(t, "/admin/api/proxies/import", string(body))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(listProxies()) != 1 || listProxies()[0].Name != "原节点" {
		t.Fatalf("duplicate vmess: %+v", listProxies())
	}
}

func TestProxyCheckCancelsStalledConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		c, e := ln.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		close(accepted)
		_, _ = io.Copy(io.Discard, c)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- verifyProxyContext(ctx, "http://"+ln.Addr().String()) }()
	<-accepted
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected canceled check")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("stalled CONNECT ignored cancellation")
	}
}

func TestProxyCheckXrayDoesNotPopulateRuntimeCache(t *testing.T) {
	withProxySourceEnv(t, nil)
	link := fmt.Sprintf("vless://%s@127.0.0.1:%d?type=tcp", testUUID, freePort(t))
	defer dropXrayInstance(link)
	id, _ := proxyCreate("disabled-xray", link, 1)
	off := false
	_ = proxyUpdate(id, "", "", &off, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/api/proxies/%d/check", id), nil).WithContext(ctx)
	r.Header.Set("X-Requested-With", "XMLHttpRequest")
	w := httptest.NewRecorder()
	handleAdminProxyItem(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	xrayMu.Lock()
	_, found := xrayInstances[link]
	xrayMu.Unlock()
	if found {
		t.Fatal("manual health check cached a production xray instance")
	}
}

func TestProxyImportNamesUTF8AndSecrets(t *testing.T) {
	withProxySourceEnv(t, nil)
	raw := "http://p.example:80#" + url.PathEscape("a"+strings.Repeat("汉", 80))
	raw2 := "http://p.example:81#" + url.PathEscape("http://user:password@p.example:80?custom=sensitive")
	body, _ := json.Marshal(map[string]string{"text": raw + "\n" + raw2})
	w := proxyToolsRequest(t, "/admin/api/proxies/import", string(body))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	for _, p := range listProxies() {
		if !utf8.ValidString(p.Name) {
			t.Fatal("name has invalid UTF8")
		}
		if strings.Contains(p.Name, "password") || strings.Contains(p.Name, "sensitive") {
			t.Fatal("name leaked secret")
		}
	}
	if strings.Contains(w.Body.String(), "password") || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatal("response leaked secret")
	}
}

func TestProxyCheckXrayCancelsActualOutbound(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	closed := make(chan struct{})
	go func() {
		c, e := ln.Accept()
		if e != nil {
			return
		}
		accepted <- c
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
		close(closed)
	}()
	link := fmt.Sprintf("vless://%s@%s?type=tcp", testUUID, ln.Addr())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := dialXrayCheck(ctx, link, "gemini.google.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("TLS probe"))
	var server net.Conn
	select {
	case server = <-accepted:
		defer server.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("outbound not opened")
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("canceled health check left actual outbound alive")
	}
}

func TestProxyCheckDefaultHTTPProxyPorts(t *testing.T) {
	old := dialProxyRaw
	defer func() { dialProxyRaw = old }()
	for _, tc := range []struct{ link, want string }{{"http://p.example", "p.example:80"}, {"https://p.example", "p.example:443"}} {
		got := ""
		dialProxyRaw = func(_ context.Context, _ *net.Dialer, addr string) (net.Conn, error) {
			got = addr
			return nil, errors.New("fixture")
		}
		_, _ = dialThroughProxy(context.Background(), tc.link, proxyProbeTarget)
		if got != tc.want {
			t.Errorf("%s dial=%q want=%q", tc.link, got, tc.want)
		}
	}
}

func TestProxyImportNameRejectsInvalidDecodedBytes(t *testing.T) {
	for _, raw := range []string{"http://p.example:80#%FF", "http://p.example:80#%00"} {
		name := proxyImportName(raw, 1)
		if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
			t.Fatal("unsafe decoded name")
		}
	}
}

func TestProxyCheckProcessKillsStalledHTTPUpgrade(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	closed := make(chan struct{})
	go func() {
		c, e := ln.Accept()
		if e != nil {
			return
		}
		accepted <- c
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
		close(closed)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	link := fmt.Sprintf("vless://%s@%s?type=httpupgrade&path=%%2Fray", testUUID, ln.Addr())
	go func() { done <- verifyXrayProcess(ctx, link) }()
	select {
	case c := <-accepted:
		defer c.Close()
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("worker did not start outbound")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not exit")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("worker left HTTPUpgrade socket alive")
	}
}

func TestProxyImportRejectsControlURLAndHidesSpacedSecrets(t *testing.T) {
	withProxySourceEnv(t, nil)
	link := fmt.Sprintf("vless://%s@p.example:443#bad\x00", testUUID)
	body, _ := json.Marshal(map[string]string{"text": "http://p.example:80#ok\n" + link})
	w := proxyToolsRequest(t, "/admin/api/proxies/import", string(body))
	if w.Code != 200 || len(listProxies()) != 1 {
		t.Fatalf("bad row prevented valid append: %d", w.Code)
	}
	for _, s := range []string{"node password=first second third", "node custom=first second third", "node password=first@host second third", "node custom=first@host second third"} {
		n := safeProxyImportName(s)
		if strings.Contains(n, "first") || strings.Contains(n, "second") || strings.Contains(n, "third") {
			t.Fatal("spaced secret leaked")
		}
	}
}

func TestProxyCheckWorkerEscapedLongRemark(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, e := ln.Accept()
		if e == nil {
			accepted <- c
		}
	}()
	raw, _ := json.Marshal(map[string]any{"add": "127.0.0.1", "port": ln.Addr().(*net.TCPAddr).Port, "id": testUUID, "net": "tcp"})
	link := "vmess://" + base64.StdEncoding.EncodeToString(raw) + "#" + strings.Repeat("<", 6000)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- verifyXrayProcess(ctx, link) }()
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("worker rejected escaped remark before dialing")
	}
	cancel()
	<-done
}

func proxyToolsRequest(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("X-Requested-With", "XMLHttpRequest")
	w := httptest.NewRecorder()
	handleAdminProxyItem(w, r)
	return w
}

func TestProxyImportAppendsAndPreservesExisting(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, err := proxyCreate("old", "http://user:secret@proxy.example:8080", 3)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	if err := proxyUpdate(id, "", "", &off, nil); err != nil {
		t.Fatal(err)
	}
	before := listProxies()[0]
	body, _ := json.Marshal(map[string]string{"text": "http://user:secret@proxy.example:8080#renamed\r\nhttp://new.example:8080#新增节点\nhttp://new.example:8080#duplicate\nvless://bad\n"})
	w := proxyToolsRequest(t, "/admin/api/proxies/import", string(body))
	if w.Code != 200 {
		t.Fatalf("want append import, got %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Added, Skipped, Failed int
		Items                  []struct {
			Status string
			Line   int
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 || res.Skipped != 2 || res.Failed != 1 || len(res.Items) != 4 {
		t.Fatalf("summary %+v", res)
	}
	after := listProxies()
	if len(after) != 2 || !reflect.DeepEqual(before, after[0]) {
		t.Fatalf("existing changed: before=%+v after=%+v", before, after)
	}
	if after[1].Name != "新增节点" {
		t.Fatalf("name=%q", after[1].Name)
	}
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("import response leaks credentials")
	}
}

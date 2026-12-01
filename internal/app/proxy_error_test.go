package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fakeConnectProxy 起一个只会回 CONNECT 拒绝的「代理」，模拟提取代理过期后的 611。
func fakeConnectProxy(t *testing.T, status string, body string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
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
				if err != nil {
					return
				}
				_ = req
				fmt.Fprintf(c, "HTTP/1.1 %s\r\nContent-Length: %d\r\n\r\n%s", status, len(body), body)
			}(c)
		}
	}()
	return "http://" + ln.Addr().String()
}

// fakeEOFProxy 收到 CONNECT 就直接断开。
func fakeEOFProxy(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_, _ = http.ReadRequest(bufio.NewReader(c))
				c.Close()
			}(c)
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestProxyConnectRejectIsProxyError(t *testing.T) {
	for name, p := range map[string]string{
		"611":  fakeConnectProxy(t, "611 Authentication Required", "白名单不存在"),
		"407":  fakeConnectProxy(t, "407 Proxy Authentication Required", ""),
		"eof":  fakeEOFProxy(t),
		"dead": "http://127.0.0.1:1",
	} {
		_, err := fetchAppPage("SAPISID=x; SID=y", 0, p)
		if err == nil || !isProxyError(err) {
			t.Fatalf("%s: want proxy error, got %v", name, err)
		}
		if xsrfErrBlamesCookie(err) {
			t.Fatalf("%s: proxy failure must not blame the cookie: %v", name, err)
		}
		if !strings.Contains(explainCookieFailure(err), "不是 cookie 的问题") {
			t.Fatalf("%s: explanation should say it's the proxy: %s", name, explainCookieFailure(err))
		}
	}
}

func TestProxyErrorNotForUpstreamResponse(t *testing.T) {
	// 代理通、上游回 4xx：不是代理错误
	if isProxyError(errors.New("fetch /app: HTTP 302")) {
		t.Fatal("upstream status must not be a proxy error")
	}
	if !isProxyError(&ProxyError{Proxy: "http://u:secret@1.2.3.4:1", Err: io.EOF}) {
		t.Fatal("ProxyError should be detected")
	}
	if strings.Contains((&ProxyError{Proxy: "http://u:secret@1.2.3.4:1", Err: io.EOF}).Error(), "secret") {
		t.Fatal("proxy password leaked into error")
	}
}

func TestAutoProxyDiesOnFirstProxyError(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, err := proxySourceCreate(ProxySource{Name: "s", APIURL: "http://127.0.0.1:1/x", MaxPool: 1})
	if err != nil {
		t.Fatal(err)
	}
	src := proxySourceByID(id)
	pid, err := autoProxyCreate(*src, "http://10.9.9.9:1")
	if err != nil {
		t.Fatal(err)
	}
	recordProxyResult(pid, false, (&ProxyError{Proxy: "http://10.9.9.9:1", Err: errors.New("x")}).Error())
	if proxyUsableByID(pid) {
		t.Fatal("auto proxy with a connect failure should be out of rotation at once")
	}
	// 手工代理：一次代理错误只 +1，不熔断
	mid, _ := proxyCreate("m", "http://10.9.9.8:1", 1)
	recordProxyResult(mid, false, (&ProxyError{Proxy: "http://10.9.9.8:1", Err: errors.New("x")}).Error())
	if !proxyUsableByID(mid) {
		t.Fatal("manual proxy should survive a single failure")
	}
}

// 端到端：池子里第一个出口回 611，请求应熔断它并换到第二个出口，
// 账号不能被记失败，报错也不能是「cookie 池里 N 个账号都不可用」。
func TestRequestSwitchesProxyOnConnectReject(t *testing.T) {
	withProxySourceEnv(t, nil)
	bad := fakeConnectProxy(t, "611 Authentication Required", "白名单不存在")
	good := fakeConnectProxy(t, "611 Authentication Required", "白名单不存在") // 第二个也坏，验证会一路换下去
	b1, _ := proxyCreate("bad", bad, 1)
	b2, _ := proxyCreate("bad2", good, 1)
	acct := addTestAccount(t, "proxyswitch")
	bindAccountProxy(acct, b1)

	start := time.Now()
	_, err := streamGenerateWithFiles("hi", "hi", Models["gemini-3.6-flash"], nil, nil, nil)
	if err == nil {
		t.Fatal("all proxies are broken; request should fail")
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("proxy failures should fail fast, took %s", time.Since(start))
	}
	if strings.Contains(err.Error(), "个账号都不可用") {
		t.Fatalf("proxy failure reported as cookie failure: %v", err)
	}
	// 两个出口都被试过（各记了失败）= 请求确实换了出口，而不是在第一个上反复撞
	for _, p := range listProxies() {
		if (p.ID == b1 || p.ID == b2) && (p.FailCount == 0 || !strings.Contains(p.LastError, proxyErrPrefix)) {
			t.Fatalf("proxy #%d should have recorded a proxy failure: %+v", p.ID, p)
		}
	}
	if !isProxyError(err) {
		t.Fatalf("final error should be a proxy error, got %v", err)
	}
	if a := accountByID(acct); a == nil || a.FailCount != 0 {
		t.Fatalf("account must not be blamed for proxy failures: %+v", a)
	}
}

func TestMidStreamTransportErrClassification(t *testing.T) {
	yes := []error{
		errIdleTimeout,
		io.ErrUnexpectedEOF,
		errors.New("local error: tls: bad record MAC"),
		errors.New("read tcp 1.2.3.4:5->6.7.8.9:10: connection reset by peer"),
		fmt.Errorf("wrap: %w", io.ErrUnexpectedEOF),
	}
	no := []error{
		nil,
		errUpstreamFailureReply,
		&ModelDowngradedError{Reported: "3.5 Flash-Lite"},
		errors.New("upstream returned no content frame (raw 270 bytes)"),
		errors.New("upstream HTTP 429: rate"),
	}
	for _, e := range yes {
		if !isMidStreamTransportErr(e) {
			t.Errorf("want transport error: %v", e)
		}
	}
	for _, e := range no {
		if isMidStreamTransportErr(e) {
			t.Errorf("must not be transport error: %v", e)
		}
	}
}

func TestAutoProxyTimeouts(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, _ := proxySourceCreate(ProxySource{Name: "t", APIURL: "http://127.0.0.1:1/x"})
	src := *proxySourceByID(id)
	if _, err := autoProxyCreate(src, "http://10.88.0.1:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := proxyCreate("m", "http://10.88.0.2:1", 1); err != nil {
		t.Fatal(err)
	}
	if !proxyIsAuto("http://10.88.0.1:1") || proxyIsAuto("http://10.88.0.2:1") || proxyIsAuto("") {
		t.Fatal("proxyIsAuto wrong")
	}
	if headerTimeoutFor("http://10.88.0.1:1") != autoProxyHeaderTimeout || headerTimeoutFor("http://10.88.0.2:1") != 0 {
		t.Fatal("header timeout only for auto proxies")
	}
}

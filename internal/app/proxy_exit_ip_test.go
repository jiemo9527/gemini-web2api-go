package app

import (
	"context"
	"encoding/json"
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

func TestProxyCheckReportsExitIPWithoutLosingTLSResult(t *testing.T) {
	withProxySourceEnv(t, nil)
	id, _ := proxyCreate("egress", "http://p.example:80", 1)
	oldH, oldIP := proxyHealthCheckFn, proxyExitIPFn
	defer func() { proxyHealthCheckFn = oldH; proxyExitIPFn = oldIP }()
	proxyHealthCheckFn = func(context.Context, string) error { return nil }
	proxyExitIPFn = func(_ context.Context, link string) (string, error) {
		if link != "http://p.example:80" {
			return "", errors.New("wrong route")
		}
		return "8.8.4.4", nil
	}
	w := proxyToolsRequest(t, fmt.Sprintf("/admin/api/proxies/%d/check", id), "")
	var j map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &j)
	if j["exit_ip"] != "8.8.4.4" || j["ok"] != true {
		t.Fatalf("missing exit: %v", j)
	}
	proxyExitIPFn = func(context.Context, string) (string, error) { return "", errors.New("provider failed with secret") }
	w = proxyToolsRequest(t, fmt.Sprintf("/admin/api/proxies/%d/check", id), "")
	_ = json.Unmarshal(w.Body.Bytes(), &j)
	if j["ok"] != true || j["exit_ip_error"] == nil || strings.Contains(w.Body.String(), "secret") {
		t.Fatal("IP failure should not change TLS success or expose provider error")
	}
}

func TestExitIPEchoUsesProxyAndNoCookie(t *testing.T) {
	var hits int
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie leak")
		}
		io.WriteString(w, `{"ip":"8.8.4.4"}`)
	}))
	defer target.Close()
	client := target.Client()
	got, err := readExitIP(context.Background(), client, target.URL)
	if err != nil || got != "8.8.4.4" || hits != 1 {
		t.Fatal(got, err, hits)
	}
}

func TestExitIPEchoActuallyTraversesProxy(t *testing.T) {
	var tunnels atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"ip":"8.8.4.4"}`) }))
	defer target.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", 405)
			return
		}
		tunnels.Add(1)
		up, e := net.Dial("tcp", target.Listener.Addr().String())
		if e != nil {
			http.Error(w, "fixture", 502)
			return
		}
		c, b, _ := w.(http.Hijacker).Hijack()
		_, _ = b.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		_ = b.Flush()
		go func() { _, _ = io.Copy(up, c); up.Close() }()
		_, _ = io.Copy(c, up)
		c.Close()
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := exitIPClient(ctx, proxy.URL)
	defer c.CloseIdleConnections()
	c.Transport.(*http.Transport).TLSClientConfig = target.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	got, err := readExitIP(ctx, c, target.URL)
	if err != nil || got != "8.8.4.4" || tunnels.Load() != 1 {
		t.Fatal("did not use selected proxy", got, err, tunnels.Load())
	}
}

func TestExitIPUsesXrayTunnelWithoutCookie(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("credential header reached echo target")
		}
		io.WriteString(w, `{"ip":"8.8.4.4"}`)
	}))
	defer target.Close()
	p := freePort(t)
	startXrayServer(t, map[string]any{"protocol": "vless", "listen": "127.0.0.1", "port": p, "settings": map[string]any{"clients": []any{map[string]any{"id": testUUID}}, "decryption": "none"}, "streamSettings": map[string]any{"network": "ws", "wsSettings": map[string]any{"path": "/ray"}}})
	link := fmt.Sprintf("vless://%s@127.0.0.1:%d?type=ws&path=%%2Fray", testUUID, p)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := exitIPClient(ctx, link)
	defer c.CloseIdleConnections()
	c.Transport.(*http.Transport).TLSClientConfig = target.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	got, err := readExitIP(ctx, c, target.URL)
	if err != nil || got != "8.8.4.4" {
		t.Fatal(got, err)
	}
	xrayMu.Lock()
	_, cached := xrayInstances[link]
	xrayMu.Unlock()
	if cached {
		t.Fatal("echo contaminated production cache")
	}
}

func TestExitIPRejectsRedirectAndOversizeReply(t *testing.T) {
	for _, mode := range []string{"redirect", "oversize", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "redirect":
					http.Redirect(w, r, "https://example.invalid/", 302)
				case "oversize":
					io.WriteString(w, strings.Repeat("x", 1025))
				default:
					io.WriteString(w, `{"ip":"127.0.0.1"}`)
				}
			}))
			defer s.Close()
			c := s.Client()
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			if _, err := readExitIP(context.Background(), c, s.URL); err == nil {
				t.Fatal("unsafe echo response accepted")
			}
		})
	}
}

func TestExitIPValidation(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "192.168.1.1", "198.18.0.1", "100.64.0.1", "2001:4860:4860::8888%eth0", "<script>", "8.8.8.8\nsecret", ""} {
		if validExitIP(ip) != "" {
			t.Errorf("accepted invalid %q", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		if validExitIP(ip) != ip {
			t.Errorf("rejected public IP")
		}
	}
}

func TestExitIPCannotFallBackToDirect(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("direct request reached backend") }))
	defer target.Close()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	c := exitIPClient(context.Background(), "http://"+addr)
	_, err := readExitIP(context.Background(), c, target.URL)
	if err == nil {
		t.Fatal("dead proxy unexpectedly passed")
	}
}

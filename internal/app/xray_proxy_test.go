package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"

	// 只有测试要的服务端组件
	_ "github.com/xtls/xray-core/proxy/freedom"
	_ "github.com/xtls/xray-core/proxy/vless/inbound"
	_ "github.com/xtls/xray-core/proxy/vmess/inbound"
)

const testUUID = "b831381d-6324-4d53-ad4f-8cda48b30811"

func TestXrayLinkParse(t *testing.T) {
	vmessJSON, _ := json.Marshal(map[string]any{
		"v": "2", "ps": "x", "add": "vm.example.com", "port": "443", "id": testUUID,
		"aid": "0", "net": "ws", "type": "none", "host": "cdn.example.com", "path": "/ws", "tls": "tls",
	})
	ok := []string{
		"vless://" + testUUID + "@1.2.3.4:443?encryption=none&security=reality&sni=www.microsoft.com&fp=chrome&pbk=" +
			"Z84J2IelR9ch3k8VtlVhhs5ycBUlXA7wHBWcBrjqnAw&sid=6ba85179e30d4fc2&type=tcp&flow=xtls-rprx-vision#jp",
		"vless://" + testUUID + "@v.example.com:443?security=tls&type=ws&path=%2Fray&host=v.example.com",
		"vless://" + testUUID + "@v.example.com:443?security=tls&type=grpc&serviceName=gun&mode=multi",
		"vless://" + testUUID + "@v.example.com:443?security=tls&type=xhttp&path=%2Fx&mode=auto",
		"vmess://" + base64.StdEncoding.EncodeToString(vmessJSON),
		"trojan://pass@t.example.com:443?sni=t.example.com#t",
		"ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:pw")) + "@1.2.3.4:8388#ss",
		"ss://" + base64.StdEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:pw@1.2.3.4:8388")),
		"ss://2022-blake3-aes-128-gcm:" + "AAAAAAAAAAAAAAAAAAAAAA%3D%3D" + "@1.2.3.4:8388",
		"hysteria2://auth@h.example.com:443/?sni=h.example.com&obfs=salamander&obfs-password=o",
		"hy2://auth@h.example.com:443",
	}
	for _, l := range ok {
		if err := validateProxyURL(l); err != nil {
			t.Errorf("%s: %v", l[:20], err)
		}
	}
	bad := map[string]string{
		"vless://" + testUUID + "@1.2.3.4:443?security=reality": "pbk",
		"vless://@1.2.3.4:443":                              "UUID",
		"trojan://p@t.example.com:443?allowInsecure=1":      "pcs",
		"hysteria2://a@h.example.com:20000-30000":           "端口",
		"ss://YWVzLTI1Ni1nY206cHc@1.2.3.4:8388?plugin=obfs": "plugin",
		"vmess://not-base64!!":                              "vmess",
		"vless://" + testUUID + "@1.2.3.4:443?type=kcp":     "传输",
		"ftp://1.2.3.4:21":                                  "必须",
	}
	for l, want := range bad {
		err := validateProxyURL(l)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", l, want, err)
		}
	}
}

func TestMaskXrayLinkHidesSecrets(t *testing.T) {
	links := []string{
		"vless://" + testUUID + "@1.2.3.4:443?security=reality&pbk=Z84J2IelR9ch3k8VtlVhhs5ycBUlXA7wHBWcBrjqnAw&sid=ab",
		"trojan://s3cret@t.example.com:443",
		"ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:s3cret")) + "@1.2.3.4:8388",
		"hy2://s3cret@h.example.com:443?obfs=salamander&obfs-password=s3cret",
		"vless://garbage",
	}
	for _, l := range links {
		m := maskProxyURL(l)
		for _, s := range []string{testUUID, "s3cret", "Z84J2", "YWVz"} {
			if strings.Contains(m, s) {
				t.Errorf("mask leaked %q: %s", s, m)
			}
		}
	}
	if got := maskProxyURL("trojan://s3cret@t.example.com:443"); got != "trojan://***@t.example.com:443" {
		t.Errorf("got %s", got)
	}
}

func TestExtractSourceIgnoresShareLinks(t *testing.T) {
	got := parseProxyList("vless://"+testUUID+"@1.2.3.4:443\n5.6.7.8:80", "http")
	if len(got) != 1 || got[0] != "http://5.6.7.8:80" {
		t.Fatalf("got %v", got)
	}
}

// ─── 端到端：进程内起 xray 服务端，经分享链接访问本地 HTTP 服务 ─────────────────

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func startXrayServer(t *testing.T, inbound map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"log":       map[string]any{"loglevel": "none", "access": "none"},
		"inbounds":  []any{inbound},
		"outbounds": []any{map[string]any{"protocol": "freedom"}},
	})
	jc, err := serial.DecodeJSONConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jc.Build()
	if err != nil {
		t.Fatal(err)
	}
	inst, err := core.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inst.Close() })
}

func TestXrayProxyEndToEnd(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello via "+r.Host)
	}))
	defer backend.Close()

	ssKey := base64.RawURLEncoding.EncodeToString([]byte("aes-128-gcm:pw"))
	vmessPort := freePort(t)
	vmessJSON, _ := json.Marshal(map[string]any{"add": "127.0.0.1", "port": vmessPort, "id": testUUID, "net": "tcp"})
	cases := []struct {
		name    string
		inbound func(port int) map[string]any
		link    func(port int) string
	}{
		{"vless", func(p int) map[string]any {
			return map[string]any{"protocol": "vless", "listen": "127.0.0.1", "port": p,
				"settings": map[string]any{"clients": []any{map[string]any{"id": testUUID}}, "decryption": "none"}}
		}, func(p int) string {
			return fmt.Sprintf("vless://%s@127.0.0.1:%d?encryption=none&type=tcp", testUUID, p)
		}},
		{"vless-ws", func(p int) map[string]any {
			return map[string]any{"protocol": "vless", "listen": "127.0.0.1", "port": p,
				"settings":       map[string]any{"clients": []any{map[string]any{"id": testUUID}}, "decryption": "none"},
				"streamSettings": map[string]any{"network": "ws", "wsSettings": map[string]any{"path": "/ray"}}}
		}, func(p int) string { return fmt.Sprintf("vless://%s@127.0.0.1:%d?type=ws&path=%%2Fray", testUUID, p) }},
		{"vmess", func(p int) map[string]any {
			return map[string]any{"protocol": "vmess", "listen": "127.0.0.1", "port": p,
				"settings": map[string]any{"clients": []any{map[string]any{"id": testUUID}}}}
		}, func(int) string { return "vmess://" + base64.StdEncoding.EncodeToString(vmessJSON) }},
		{"trojan", func(p int) map[string]any {
			return map[string]any{"protocol": "trojan", "listen": "127.0.0.1", "port": p,
				"settings": map[string]any{"clients": []any{map[string]any{"password": "pw"}}}}
		}, func(p int) string { return fmt.Sprintf("trojan://pw@127.0.0.1:%d?security=none", p) }},
		{"ss", func(p int) map[string]any {
			return map[string]any{"protocol": "shadowsocks", "listen": "127.0.0.1", "port": p,
				"settings": map[string]any{"method": "aes-128-gcm", "password": "pw", "network": "tcp"}}
		}, func(p int) string { return fmt.Sprintf("ss://%s@127.0.0.1:%d", ssKey, p) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port := freePort(t)
			if tc.name == "vmess" {
				port = vmessPort
			}
			startXrayServer(t, tc.inbound(port))
			link := tc.link(port)
			if err := validateProxyURL(link); err != nil {
				t.Fatal(err)
			}
			defer dropProxyRuntime(0, link)
			resp, err := getStdlibClient(link).Get(backend.URL)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.HasPrefix(string(b), "hello via") {
				t.Fatalf("body %q", b)
			}
			// 探测 / 验活走的 dialThroughProxy
			c, err := dialThroughProxy(context.Background(), link, backend.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			// 不发 Connection: close：ws 传输下服务端先关时，xray 会把 close 1000 当错误、丢掉还没读的数据
			// （xray-core 自身行为）。实际流量是 keep-alive 的 HTTPS，读完再由客户端关。
			fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: probe\r\n\r\n")
			r, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err == nil {
				_, err = io.ReadAll(r.Body)
			}
			c.Close()
			if err != nil || r.StatusCode != 200 {
				t.Fatalf("tunnel: %v %v", r, err)
			}
		})
	}
}

// 出口不通（服务端不存在）要归为代理错误：换出口重试、不记 cookie 失败。
func TestXrayDeadExitIsProxyError(t *testing.T) {
	link := fmt.Sprintf("vless://%s@127.0.0.1:%d?type=tcp", testUUID, freePort(t))
	defer dropProxyRuntime(0, link)
	start := time.Now()
	// 实际流量都是 https：出口不通会在 TLS 握手阶段暴露，GotConn 之前。
	_, err := getStdlibClient(link).Get("https://gemini.google.com/")
	if err == nil {
		t.Fatal("expected error")
	}
	if !isProxyError(err) {
		t.Fatalf("want ProxyError, got %v", err)
	}
	if strings.Contains(err.Error(), testUUID) {
		t.Fatalf("error leaked uuid: %v", err)
	}
	if time.Since(start) > 2*proxySetupTimeout+5*time.Second {
		t.Fatalf("took too long: %v", time.Since(start))
	}
}

func TestDeadlineConnClosesOnExpiry(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := newDeadlineConn(a)
	_ = c.SetDeadline(time.Now().Add(50 * time.Millisecond))
	done := make(chan error, 1)
	go func() { _, err := c.Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("read should fail after deadline")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deadline did not fire")
	}
	// 撤掉 deadline 后不应再关
	x, y := net.Pipe()
	defer y.Close()
	c2 := newDeadlineConn(x)
	_ = c2.SetDeadline(time.Now().Add(50 * time.Millisecond))
	_ = c2.SetDeadline(time.Time{})
	time.Sleep(120 * time.Millisecond)
	go func() { _, _ = y.Write([]byte("k")) }()
	buf := make([]byte, 1)
	if _, err := c2.Read(buf); err != nil {
		t.Fatalf("cleared deadline still closed conn: %v", err)
	}
	c2.Close()
}

// https:// 代理（客户端先跟代理握 TLS，再 CONNECT）：请求链路和探测链路都要通。
func TestHTTPSProxyEndToEnd(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer backend.Close()
	proxySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect only", 405)
			return
		}
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		hj, _ := w.(http.Hijacker)
		w.WriteHeader(200)
		cc, buf, _ := hj.Hijack()
		_ = buf.Flush()
		go func() { _, _ = io.Copy(up, cc); up.Close() }()
		_, _ = io.Copy(cc, up)
		cc.Close()
	}))
	proxySrv.StartTLS()
	defer proxySrv.Close()
	// httptest 的自签证书：代理和目标用的是同一张，信任它的证书池对两边握手都有效。
	link := "https://" + proxySrv.Listener.Addr().String()
	defer dropProxyRuntime(0, link)
	cl := getStdlibClient(link)
	tr := cl.Transport.(*proxyRoundTripper).t
	tr.TLSClientConfig = &tls.Config{RootCAs: proxySrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	resp, err := cl.Get(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Fatalf("body %q", b)
	}
}

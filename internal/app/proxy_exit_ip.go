package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const proxyExitIPURL = "https://api64.ipify.org?format=json"
const proxyExitIPWorkerArg = "--internal-proxy-egress-worker"

var proxyExitIPFn = fetchProxyExitIP

// One explicit user-triggered GET, through the selected proxy only. Never scheduled.
// A few KB of TLS traffic plus a <=1KiB reply; no Cookies, model call or direct fallback.
func fetchProxyExitIP(ctx context.Context, link string) (string, error) {
	if isXrayProxy(link) {
		return xrayExitIPProcess(ctx, link)
	}
	return fetchProxyExitIPLocal(ctx, link)
}

func fetchProxyExitIPLocal(ctx context.Context, link string) (string, error) {
	if strings.TrimSpace(link) == "" {
		return "", errors.New("empty proxy")
	}
	c := exitIPClient(ctx, link)
	defer c.CloseIdleConnections()
	return readExitIP(ctx, c, proxyExitIPURL)
}

// No shared cookie jar, transport cache, environment proxies, redirects or credentials.
func exitIPClient(ctx context.Context, link string) *http.Client {
	tr := &http.Transport{TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 3 * time.Second,
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			if link == "" {
				return nil, errors.New("empty proxy")
			}
			var c net.Conn
			var err error
			if isXrayProxy(link) {
				c, err = dialXrayCheck(ctx, link, addr)
			} else {
				c, err = dialThroughProxy(ctx, link, addr)
			}
			return c, err
		}, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return &http.Client{Transport: tr, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func readExitIP(ctx context.Context, c *http.Client, target string) (string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	r.Header.Set("Accept", "application/json")
	res, err := c.Do(r)
	if err != nil {
		return "", errors.New("出口 IP 查询连接失败")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("出口 IP 查询返回异常")
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1025))
	if err != nil || len(b) > 1024 {
		return "", errors.New("出口 IP 查询响应无效")
	}
	var v struct {
		IP string `json:"ip"`
	}
	if json.Unmarshal(b, &v) != nil {
		return "", errors.New("出口 IP 查询响应无效")
	}
	ip := validExitIP(v.IP)
	if ip == "" {
		return "", errors.New("出口 IP 查询响应无效")
	}
	return ip, nil
}

func validExitIP(s string) string {
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	if ip.Zone() != "" {
		return ""
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return ""
	}
	for _, p := range []string{"100.64.0.0/10", "198.18.0.0/15", "192.0.0.0/24", "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32"} {
		if netip.MustParsePrefix(p).Contains(ip) {
			return ""
		}
	}
	return ip.String()
}

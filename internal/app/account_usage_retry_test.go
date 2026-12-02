package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type usageBrokenBody struct{}

func (usageBrokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (usageBrokenBody) Close() error             { return nil }
func TestAccountUsageRetriesTruncatedProxyResponse(t *testing.T) {
	a, b := withTwoProxies(t, false)
	setProxyField(a, func(p *Proxy) { p.URL = "http://usage-a.invalid:80" })
	setProxyField(b, func(p *Proxy) { p.URL = "http://usage-b.invalid:80" })
	keys := []string{}
	old := map[string]any{}
	var trace []string
	body := usageFixture(`[{"data":{"viewer":{"rpcs":{"getUsageInfo":{"pools":[{"poolType":"GXU_WEEKLY","percentageUsed":0,"gxu":{"windowRefreshesAt":"2030-12-08T11:33:52Z"}}]}}}}}]`)
	for _, host := range []string{"a", "b"} {
		host := host
		key := fmt.Sprintf("http://usage-%s.invalid:80|%d", host, rtCfg().RequestTimeout)
		keys = append(keys, key)
		if v, ok := stdlibClientCache.Load(key); ok {
			old[key] = v
		}
		stdlibClientCache.Store(key, &http.Client{Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
			trace = append(trace, host)
			var rd io.ReadCloser = io.NopCloser(strings.NewReader(body))
			if host == "a" {
				rd = usageBrokenBody{}
			}
			return &http.Response{StatusCode: 200, Body: rd, Header: make(http.Header)}, nil
		})})
	}
	defer func() {
		for _, k := range keys {
			if v, ok := old[k]; ok {
				stdlibClientCache.Store(k, v)
			} else {
				stdlibClientCache.Delete(k)
			}
		}
	}()
	u, err := fetchAccountUsage(context.Background(), CookieAccount{ProxyID: a, Cookie: "SAPISID=test"})
	if err != nil || u.Status != "ok" || strings.Join(trace, ",") != "a,b" {
		t.Fatalf("retry: status=%s err=%v trace=%v", u.Status, err, trace)
	}
}

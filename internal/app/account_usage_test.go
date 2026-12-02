package app

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func usageFixture(chunks ...string) string {
	var out strings.Builder
	for _, chunk := range chunks {
		b, _ := json.Marshal(map[string]any{"events": []any{map[string]string{"id": "usage:0", "kind": "chunk", "chunk": chunk}}})
		out.WriteString(`<script type="application/json" data-bg3-relay-preload>` + string(b) + `</script>`)
	}
	return out.String()
}

func TestParseAccountUsageMissingDataIsNotZero(t *testing.T) {
	for _, body := range []string{`<html>Sign in</html>`, usageFixture(`[]`), usageFixture(`[{broken`)} {
		if u, err := parseAccountUsage([]byte(body)); err == nil {
			t.Fatalf("missing data treated as usage: %+v", u)
		}
	}
}

func TestParseAccountUsageDeferredChunksAndZero(t *testing.T) {
	body := usageFixture(`[{"data":{"viewer":{"rpcs":{"getUsageInfo":{"pools":[{"poolType":"GXU_FIVE_HOURLY","percentageUsed":0,"gxu":{"windowRefreshesAt":"2026-12-02T07:33:52Z"}}]}}}}}`, `,{"data":{"unrelated":"ignored"}}`, `]`)
	u, err := parseAccountUsage([]byte(body))
	if err != nil || len(u.Pools) != 1 || u.Pools[0].UsedPercent != 0 {
		t.Fatalf("zero/deferred: %+v %v", u, err)
	}
}

func TestParseAccountUsageMissingPercentageIsError(t *testing.T) {
	body := usageFixture(`[{"data":{"viewer":{"status":{"featureGates":{"canSeeUsageLimits":true}},"rpcs":{"getUsageInfo":{"pools":[{"poolType":"GXU_WEEKLY","gxu":{"windowRefreshesAt":"2026-12-08T11:33:52Z"}}]}}}}}]`)
	if _, err := parseAccountUsage([]byte(body)); err == nil {
		t.Fatal("missing percentage mislabeled unsupported")
	}
}

func TestParseAccountUsageUnsupportedAndInvalidValues(t *testing.T) {
	u, err := parseAccountUsage([]byte(usageFixture(`[{"data":{"viewer":{"status":{"featureGates":{"canSeeUsageLimits":false}},"rpcs":{"getUsageInfo":{"pools":[]}}}}}]`)))
	if err != nil || u.Status != "unsupported" {
		t.Fatalf("empty pools: %+v %v", u, err)
	}
	for _, p := range []string{
		`{"poolType":"GXU_WEEKLY","percentageUsed":-0.1,"gxu":{"windowRefreshesAt":"2026-12-08T11:33:52Z"}}`,
		`{"poolType":"GXU_WEEKLY","percentageUsed":1.1,"gxu":{"windowRefreshesAt":"2026-12-08T11:33:52Z"}}`,
		`{"poolType":"GXU_WEEKLY","percentageUsed":0.2,"gxu":{"windowRefreshesAt":"garbled"}}`,
	} {
		if _, err := parseAccountUsage([]byte(usageFixture(`[{"data":{"viewer":{"rpcs":{"getUsageInfo":{"pools":[` + p + `]}}}}}]`))); err == nil {
			t.Fatalf("invalid value accepted: %s", p)
		}
	}
}

func TestParseAccountUsageRelay(t *testing.T) {
	// Sanitized shape captured from GET https://gemini.google.com/usage.
	body := `<html><script type="application/json" data-bg3-relay-preload>{"events":[{"id":"usage:0","kind":"chunk","chunk":"[{\"data\":{\"viewer\":{\"status\":{\"featureGates\":{\"canSeeUsageLimits\":true}},\"rpcs\":{\"getUsageInfo\":{\"subscriptionTier\":\"TIER1\",\"pools\":[{\"poolType\":\"GXU_WEEKLY\",\"percentageUsed\":0.08483465,\"gxu\":{\"windowRefreshesAt\":\"2026-12-08T11:33:52.814851Z\"}},{\"poolType\":\"GXU_FIVE_HOURLY\",\"percentageUsed\":1,\"gxu\":{\"windowRefreshesAt\":\"2026-12-02T07:33:52.814742Z\"}}]}},\"if_extra_usage_enabled\":{\"rpcs\":{\"getUsageInfo\":{\"pools\":[{\"poolType\":\"GXU_WEEKLY\",\"remainingCredits\":\"44279\"}]}}}}},\"path\":[]}"}]}</script></html>`
	got, err := parseAccountUsage([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got.SubscriptionTier != "TIER1" || len(got.Pools) != 2 {
		t.Fatalf("unexpected usage: %+v", got)
	}
	if got.Pools[0].PoolType != "GXU_WEEKLY" || math.Abs(got.Pools[0].UsedPercent-8.483465) > 1e-8 {
		t.Fatalf("weekly: %+v", got.Pools[0])
	}
	want, _ := time.Parse(time.RFC3339Nano, "2026-12-02T07:33:52.814742Z")
	if got.Pools[1].UsedPercent != 100 || got.Pools[1].ResetAt != want.Unix() {
		t.Fatalf("five hourly: %+v", got.Pools[1])
	}
}

// Workspace（Dasher）账号：/usage 页里 getUsageInfo 为 null + PERMISSION_DENIED，
// canSeeUsageLimits=false。结构取自 2026-12-02 真实 Workspace 号页面（脱敏）。
func TestParseAccountUsageWorkspaceIsUnsupported(t *testing.T) {
	body := `<html><script>window.WIZ_global_data={"SNlM0e":"x"}</script>` + usageFixture(`[{"data":{"viewer":{"status":{"featureGates":{"canSeeUsageLimits":false,"canSeeEnterpriseBusinessUi":true},"accountAttributes":{"isDasherAccount":true,"isTier1ConsumerAccount":false}},"rpcs":{"id":"ViewerRpcs__viewer_rpcs_v1","getUsageInfo":null},"if_extra_usage_enabled":{"rpcs":{"getUsageInfo":null}}}},"errors":[{"message":"The caller does not have permission","path":["viewer","rpcs","getUsageInfo"]}],"path":[]}`, `]`) + `</html>`
	u, err := parseAccountUsage([]byte(body))
	if err != nil || u.Status != "unsupported" || !u.Workspace || len(u.Pools) != 0 {
		t.Fatalf("workspace: %+v %v", u, err)
	}
	// gate 缺失时不能猜成 unsupported
	noGate := usageFixture(`[{"data":{"viewer":{"rpcs":{"getUsageInfo":null}}}}]`)
	if _, err := parseAccountUsage([]byte(noGate)); err == nil {
		t.Fatal("missing gate must stay an error")
	}
}

// 匿名页面（cookie 失效）：没有 Relay 用量块也没有 SNlM0e，要报「未登录」而不是「格式变了」。
func TestParseAccountUsageAnonymousPage(t *testing.T) {
	_, err := parseAccountUsage([]byte(`<html><a href="https://accounts.google.com/ServiceLogin">Sign in</a></html>`))
	if !errors.Is(err, errUsageNotSignedIn) {
		t.Fatalf("anonymous page: %v", err)
	}
	if got := accountUsageErrorText(err); !strings.Contains(got, "Cookie 已失效") {
		t.Fatalf("error text: %q", got)
	}
	_, err = parseAccountUsage([]byte(`<html>"SNlM0e":"tok"</html>`))
	if err == nil || errors.Is(err, errUsageNotSignedIn) {
		t.Fatalf("signed-in page without usage must be a format error: %v", err)
	}
	if got := accountUsageErrorText(appPageError(302, "https://accounts.google.com/ServiceLogin?x=1", "SID=1; OSID=2")); !strings.Contains(got, "跳转到登录页") {
		t.Fatalf("redirect text: %q", got)
	}
}

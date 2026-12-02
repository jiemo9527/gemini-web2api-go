package app

import (
	"encoding/json"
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

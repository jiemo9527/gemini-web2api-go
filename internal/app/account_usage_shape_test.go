package app

import "testing"

// 2026-12-02 起 /usage 把用量挪到 viewer.if_can_see_usage_limits.rpcs.getUsageInfo
// （真实个人号页面结构，数值脱敏）。旧的 viewer.rpcs 位置不再出现。
func TestParseAccountUsageGatedRelayShape(t *testing.T) {
	body := usageFixture(`[{"data":{"viewer":{"status":{"featureGates":{"canSeeUsageLimits":true},"accountAttributes":{"isDasherAccount":false,"isTier1ConsumerAccount":true}},"rpcs":{"id":"ViewerRpcs__viewer_rpcs_v1"},"if_can_see_usage_limits":{"rpcs":{"getUsageInfo":{"subscriptionTier":"TIER1","pools":[{"poolType":"GXU_FIVE_HOURLY","percentageUsed":0.0,"gxu":{"windowRefreshesAt":"2026-12-02T17:33:52.814742Z"}},{"poolType":"GXU_WEEKLY","percentageUsed":0.1181731,"gxu":{"windowRefreshesAt":"2026-12-08T11:33:52.814851Z"}}],"advancedSettings":null,"useOverageAiCredits":false},"id":"ViewerRpcs__viewer_rpcs_v1"},"if_extra_usage_enabled":{"rpcs":{"getUsageInfo":{"pools":[{"poolType":"GXU_FIVE_HOURLY","remainingCredits":"2400"}]}}}}}}}]`)
	u, err := parseAccountUsage([]byte(body))
	if err != nil || u.Status != "ok" || u.SubscriptionTier != "TIER1" || len(u.Pools) != 2 || u.Workspace {
		t.Fatalf("gated relay shape: %+v %v", u, err)
	}
	if u.Pools[1].PoolType != "GXU_WEEKLY" || u.Pools[1].UsedPercent < 11.8 || u.Pools[1].UsedPercent > 11.82 {
		t.Fatalf("weekly pool: %+v", u.Pools[1])
	}
}

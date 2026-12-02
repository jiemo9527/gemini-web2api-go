package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// Official /usage data, not locally counted requests. Never return raw page data.
type AccountUsagePool struct {
	PoolType    string  `json:"pool_type"`
	UsedPercent float64 `json:"used_percent"`
	ResetAt     int64   `json:"reset_at"`
	ResetTime   string  `json:"reset_time"`
}
type AccountUsage struct {
	Status           string             `json:"status"`
	SubscriptionTier string             `json:"subscription_tier,omitempty"`
	Pools            []AccountUsagePool `json:"pools"`
	FetchedAt        int64              `json:"fetched_at"`
	CheckedAt        int64              `json:"checked_at"`
	Error            string             `json:"error,omitempty"`
}

// Gemini streams JSON in inert Relay preload script tags. Only decode JSON;
// do not evaluate scripts or scrape translated date strings.
func parseAccountUsage(body []byte) (AccountUsage, error) {
	z := html.NewTokenizer(bytes.NewReader(body))
	var chunks strings.Builder
	inPreload := false
	for {
		switch z.Next() {
		case html.ErrorToken:
			if z.Err() != io.EOF {
				return AccountUsage{}, fmt.Errorf("usage page parse failed")
			}
			goto parsed
		case html.StartTagToken:
			tok := z.Token()
			inPreload = false
			if tok.Data == "script" {
				for _, a := range tok.Attr {
					if a.Key == "data-bg3-relay-preload" {
						inPreload = true
					}
				}
			}
		case html.TextToken:
			if !inPreload {
				continue
			}
			var envelope struct {
				Events []struct{ ID, Kind, Chunk string } `json:"events"`
			}
			if json.Unmarshal(z.Text(), &envelope) != nil {
				continue
			}
			for _, e := range envelope.Events {
				if strings.HasPrefix(e.ID, "usage:") && e.Kind == "chunk" {
					chunks.WriteString(e.Chunk)
				}
			}
		case html.EndTagToken:
			inPreload = false
		}
	}
parsed:
	var frames []struct {
		Data struct {
			Viewer struct {
				Status struct {
					FeatureGates struct {
						CanSeeUsageLimits *bool `json:"canSeeUsageLimits"`
					} `json:"featureGates"`
				} `json:"status"`
				Rpcs struct {
					Usage *struct {
						SubscriptionTier string `json:"subscriptionTier"`
						Pools            []struct {
							PoolType       string   `json:"poolType"`
							PercentageUsed *float64 `json:"percentageUsed"`
							GXU            struct {
								WindowRefreshesAt string `json:"windowRefreshesAt"`
							} `json:"gxu"`
						} `json:"pools"`
					} `json:"getUsageInfo"`
				} `json:"rpcs"`
			} `json:"viewer"`
		} `json:"data"`
	}
	// Some captures end the first chunk before subsequent deferred chunks arrive.
	text := chunks.String()
	if !strings.HasSuffix(strings.TrimSpace(text), "]") {
		text += "]"
	}
	if json.Unmarshal([]byte(text), &frames) != nil {
		return AccountUsage{}, fmt.Errorf("usage data unavailable or page format changed")
	}
	for _, f := range frames {
		v := f.Data.Viewer
		if v.Rpcs.Usage == nil {
			continue
		}
		u := AccountUsage{Status: "ok", SubscriptionTier: v.Rpcs.Usage.SubscriptionTier, Pools: []AccountUsagePool{}}
		for _, p := range v.Rpcs.Usage.Pools {
			if p.PercentageUsed == nil {
				return AccountUsage{}, fmt.Errorf("usage pool missing percentage")
			}
			pct := *p.PercentageUsed
			if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 1 {
				return AccountUsage{}, fmt.Errorf("invalid usage percentage")
			}
			ts, err := time.Parse(time.RFC3339Nano, p.GXU.WindowRefreshesAt)
			if err != nil {
				return AccountUsage{}, fmt.Errorf("invalid usage reset time")
			}
			u.Pools = append(u.Pools, AccountUsagePool{PoolType: p.PoolType, UsedPercent: pct * 100, ResetAt: ts.Unix(), ResetTime: p.GXU.WindowRefreshesAt})
		}
		if len(u.Pools) == 0 {
			if v.Status.FeatureGates.CanSeeUsageLimits == nil || *v.Status.FeatureGates.CanSeeUsageLimits {
				return AccountUsage{}, fmt.Errorf("usage pools missing")
			}
			u.Status = "unsupported"
		}
		return u, nil
	}
	return AccountUsage{}, fmt.Errorf("usage data unavailable or account not signed in")
}

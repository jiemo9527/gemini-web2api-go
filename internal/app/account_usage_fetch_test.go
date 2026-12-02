package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func usagePostRequest() *http.Request {
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Requested-With", "XMLHttpRequest")
	return r
}

func TestAccountUsageGETNeverTriggersNetwork(t *testing.T) {
	id := addTestAccount(t, "usage-get")
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	calls := 0
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		calls++
		return AccountUsage{Status: "ok"}, nil
	}
	rec := httptest.NewRecorder()
	handleAccountUsage(rec, httptest.NewRequest("GET", "/", nil), accountByID(id))
	if calls != 0 || !strings.Contains(rec.Body.String(), `"status":"not_fetched"`) {
		t.Fatalf("GET queried upstream: calls=%d body=%s", calls, rec.Body.String())
	}
}

func TestAccountUsageCacheExpiresAtWindowReset(t *testing.T) {
	id := addTestAccount(t, "usage-reset")
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	calls := 0
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		calls++
		return AccountUsage{Status: "ok", Pools: []AccountUsagePool{{PoolType: "GXU_FIVE_HOURLY", UsedPercent: 100, ResetAt: time.Now().Unix() - 1}}}, nil
	}
	for range 2 {
		handleAccountUsage(httptest.NewRecorder(), usagePostRequest(), accountByID(id))
	}
	if calls != 2 {
		t.Fatalf("reset window cached: %d", calls)
	}
}

func TestAccountUsageHandlerCachesAndSeparatesAccounts(t *testing.T) {
	id := addTestAccount(t, "usage-one")
	id2 := addTestAccount(t, "usage-two")
	_ = accountSetAuthUser(id2, 2)
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	var calls []CookieAccount
	fetchAccountUsageFn = func(ctx context.Context, a CookieAccount) (AccountUsage, error) {
		calls = append(calls, a)
		return AccountUsage{Status: "ok", Pools: []AccountUsagePool{{PoolType: "GXU_FIVE_HOURLY", UsedPercent: 25, ResetAt: 1900000000}}}, nil
	}
	for _, n := range []int64{id, id, id2} {
		rec := httptest.NewRecorder()
		handleAccountUsage(rec, usagePostRequest(), accountByID(n))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"used_percent":25`) {
			t.Fatalf("response %d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "SAPISID") {
			t.Fatal("cookie leaked")
		}
	}
	if len(calls) != 2 || calls[0].ID != id || calls[1].AuthUser != 2 {
		t.Fatalf("calls: %+v", calls)
	}
}

func TestAccountUsageFailureDoesNotChangeAccountHealth(t *testing.T) {
	id := addTestAccount(t, "usage-failure")
	before := accountByID(id)
	old := fetchAccountUsageFn
	defer func() { fetchAccountUsageFn = old }()
	fetchAccountUsageFn = func(context.Context, CookieAccount) (AccountUsage, error) {
		return AccountUsage{}, errors.New("SECRET_COOKIE http://user:password@1.2.3.4")
	}
	rec := httptest.NewRecorder()
	handleAccountUsage(rec, usagePostRequest(), before)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"error"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET_COOKIE") || strings.Contains(rec.Body.String(), "password") {
		t.Fatal("raw error leaked")
	}
	after := accountByID(id)
	if before.FailCount != after.FailCount || before.LastOkAt != after.LastOkAt || before.Status != after.Status {
		t.Fatal("usage fetch modified health")
	}
}

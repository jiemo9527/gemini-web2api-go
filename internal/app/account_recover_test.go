package app

import (
	"errors"
	"testing"
)

func withProxyPool(t *testing.T, n int) []int64 {
	t.Helper()
	proxyMu.Lock()
	old := proxyCache
	var ids []int64
	proxyCache = nil
	for i := 0; i < n; i++ {
		id := int64(99902001 + i)
		ids = append(ids, id)
		proxyCache = append(proxyCache, Proxy{ID: id, Name: "P", URL: "http://127.0.0.1:1", Enabled: true})
	}
	proxyMu.Unlock()
	t.Cleanup(func() { proxyMu.Lock(); proxyCache = old; proxyMu.Unlock() })
	return ids
}

// 线上实测：同一个出口 20 秒内连吃 3 个 403，换出口马上就好。这种不能停号。
func TestWeak403FromOneExitDoesNotDisable(t *testing.T) {
	ps := withProxyPool(t, 3)
	id := addTestAccount(t, "one-exit-403")
	for i := 0; i < maxCookieAuthFailures+2; i++ {
		markCookieByStatusVia(id, ps[0], 403, "fetch /app: HTTP 403")
	}
	if a := accountByID(id); a.Status != "enabled" {
		t.Fatalf("同一出口的 403 不应停用: %+v", a)
	}
}

// 不同出口都 403，才像是 cookie 的问题。
func TestWeak403FromTwoExitsDisables(t *testing.T) {
	ps := withProxyPool(t, 3)
	id := addTestAccount(t, "two-exit-403")
	markCookieByStatusVia(id, ps[0], 403, "fetch /app: HTTP 403")
	markCookieByStatusVia(id, ps[0], 403, "fetch /app: HTTP 403")
	markCookieByStatusVia(id, ps[1], 403, "fetch /app: HTTP 403")
	if a := accountByID(id); a.Status != "disabled" || !isAutoDisabled(id) {
		t.Fatalf("两个出口都 403 应自动停用并打标记: %+v", a)
	}
}

// 没有登录态是可靠信号，同一个出口也照样停。
func TestStrongSignalDisablesOnOneExit(t *testing.T) {
	ps := withProxyPool(t, 3)
	id := addTestAccount(t, "strong")
	for i := 0; i < maxCookieAuthFailures; i++ {
		markCookieByStatusVia(id, ps[0], 401, "no SNlM0e in page (cookie expired or not signed in)")
	}
	if a := accountByID(id); a.Status != "disabled" {
		t.Fatalf("没有登录态应停用: %+v", a)
	}
}

// 中间成功一次，出口记录也要清零，不能跨两串失败凑出「两个出口」。
func TestSuccessClearsExitHistory(t *testing.T) {
	ps := withProxyPool(t, 3)
	id := addTestAccount(t, "reset-exits")
	markCookieByStatusVia(id, ps[1], 403, "fetch /app: HTTP 403")
	markCookieByStatusVia(id, 0, 200, "")
	for i := 0; i < maxCookieAuthFailures; i++ {
		markCookieByStatusVia(id, ps[0], 403, "fetch /app: HTTP 403")
	}
	if a := accountByID(id); a.Status != "enabled" {
		t.Fatalf("成功后应重新计出口: %+v", a)
	}
}

func TestAuthFailWeak(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"bare 403":   {newAppPageStatusError(403, ""), true},
		"bare 401":   {newAppPageStatusError(401, ""), true},
		"login 302":  {newAppPageStatusError(302, "https://accounts.google.com/ServiceLogin"), false},
		"no SNlM0e":  {errors.New("no SNlM0e in page (cookie expired or not signed in)"), false},
		"wrapped":    {&exitBlockedError{Err: newAppPageStatusError(403, "")}, true},
		"plain text": {errors.New("fetch /app: HTTP 403"), false},
	}
	for name, c := range cases {
		if got := authFailWeak(c.err); got != c.want {
			t.Errorf("%s: got %v want %v", name, got, c.want)
		}
	}
	if !isExitBlocked(&exitBlockedError{Err: errors.New("x")}) || isExitBlocked(errors.New("x")) {
		t.Fatal("isExitBlocked")
	}
}

func stubRecoverProbe(t *testing.T, fn func(CookieAccount, string) error) {
	t.Helper()
	old := recoverProbe
	recoverProbe = fn
	t.Cleanup(func() { recoverProbe = old })
}

// 自动停用的号复检通过 → 重新启用；手动停用的号不碰。
func TestRecoverAutoDisabledOnly(t *testing.T) {
	withTwoProxies(t, false)
	auto := addTestAccount(t, "auto-off")
	manual := addTestAccount(t, "manual-off")
	_, _ = getDB().Exec(`UPDATE accounts SET status='disabled', fail_count=3 WHERE id=?`, auto)
	markAutoDisabled(auto)
	_ = accountSetStatus(manual, "disabled")
	probed := map[string]bool{}
	stubRecoverProbe(t, func(a CookieAccount, _ string) error {
		probed[a.Label] = true
		return nil
	})
	recoverAutoDisabledAccounts()
	if a := accountByID(auto); a.Status != "enabled" || a.FailCount != 0 || isAutoDisabled(auto) {
		t.Fatalf("自动停用的号应恢复: %+v", a)
	}
	if a := accountByID(manual); a.Status != "disabled" || probed["manual-off"] {
		t.Fatalf("手动停用的号不应被复检或启用: %+v probed=%v", a, probed)
	}
}

// 复检时第一个出口被拦就换出口；确认没登录态就不再试、保持停用。
func TestRecoverTriesAnotherExitAndStopsOnStrong(t *testing.T) {
	withTwoProxies(t, false)
	// withTwoProxies 把 A 的 inflight 占满了，这里放开，让两个出口都能用
	s := getSlot(99901001)
	s.mu.Lock()
	s.inflight = 0
	s.mu.Unlock()
	id := addTestAccount(t, "recover-retry")
	_, _ = getDB().Exec(`UPDATE accounts SET status='disabled' WHERE id=?`, id)
	markAutoDisabled(id)
	calls := 0
	stubRecoverProbe(t, func(CookieAccount, string) error {
		calls++
		if calls == 1 {
			return newAppPageStatusError(403, "")
		}
		return nil
	})
	recoverAutoDisabledAccounts()
	if calls != 2 || accountByID(id).Status != "enabled" {
		t.Fatalf("第一个出口 403 应换出口重试并恢复: calls=%d %+v", calls, accountByID(id))
	}

	dead := addTestAccount(t, "recover-dead")
	_, _ = getDB().Exec(`UPDATE accounts SET status='disabled' WHERE id=?`, dead)
	markAutoDisabled(dead)
	calls = 0
	stubRecoverProbe(t, func(CookieAccount, string) error {
		calls++
		return errors.New("no SNlM0e in page (cookie expired or not signed in)")
	})
	recoverAutoDisabledAccounts()
	if calls != 1 || accountByID(dead).Status != "disabled" || !isAutoDisabled(dead) {
		t.Fatalf("没登录态应只试一次并保持停用: calls=%d %+v", calls, accountByID(dead))
	}
}

// 复检探测期间用户手动停用：探测回来不能再把它启用。
func TestRecoverDoesNotOverrideManualDuringProbe(t *testing.T) {
	withTwoProxies(t, false)
	id := addTestAccount(t, "race-manual")
	_, _ = getDB().Exec(`UPDATE accounts SET status='disabled' WHERE id=?`, id)
	markAutoDisabled(id)
	stubRecoverProbe(t, func(CookieAccount, string) error {
		_ = accountSetStatus(id, "disabled") // 用户在探测期间手动停用
		return nil
	})
	recoverAutoDisabledAccounts()
	if a := accountByID(id); a.Status != "disabled" {
		t.Fatalf("手动停用不应被复检覆盖: %+v", a)
	}
}

// 停用判定之后、UPDATE 之前成功请求把计数清零：不应停用。
func TestDisableSkippedWhenCountReset(t *testing.T) {
	withProxyPool(t, 3)
	id := addTestAccount(t, "count-reset")
	_, _ = getDB().Exec(`UPDATE accounts SET fail_count=0 WHERE id=?`, id)
	noteAuthFailExit(id, 1, true)
	autoDisableIfDead(id)
	if a := accountByID(id); a.Status != "enabled" || isAutoDisabled(id) {
		t.Fatalf("计数已清零不应停用: %+v", a)
	}
}

// 探测的是旧 cookie，期间换了新 cookie：旧结论不能启用它。
func TestRecoverIgnoresStaleCookie(t *testing.T) {
	withTwoProxies(t, false)
	id := addTestAccount(t, "stale-cookie")
	_, _ = getDB().Exec(`UPDATE accounts SET status='disabled' WHERE id=?`, id)
	markAutoDisabled(id)
	stubRecoverProbe(t, func(CookieAccount, string) error {
		_, _ = getDB().Exec(`UPDATE accounts SET cookie='SAPISID=new; SID=n' WHERE id=?`, id)
		return nil
	})
	recoverAutoDisabledAccounts()
	if a := accountByID(id); a.Status != "disabled" || !isAutoDisabled(id) {
		t.Fatalf("旧 cookie 的复检结果不应启用新 cookie: %+v", a)
	}
}

// onlyAccount 只放行指定的号；它本身被排除时不改。
func TestOnlyAccount(t *testing.T) {
	a := addTestAccount(t, "only-a")
	b := addTestAccount(t, "only-b")
	ex := onlyAccount(a, map[int64]bool{})
	if ex[a] || !ex[b] {
		t.Fatalf("应只放行 a: %v", ex)
	}
	base := map[int64]bool{a: true}
	if got := onlyAccount(a, base); len(got) != 1 || !got[a] {
		t.Fatalf("a 已被排除时应原样返回: %v", got)
	}
}

// 用户手动启用/停用过，就不再由自动复检接管。
func TestManualStatusClearsAutoMark(t *testing.T) {
	id := addTestAccount(t, "manual-clear")
	markAutoDisabled(id)
	_ = accountSetStatus(id, "disabled")
	if isAutoDisabled(id) {
		t.Fatal("手动改状态后应清掉自动停用标记")
	}
}

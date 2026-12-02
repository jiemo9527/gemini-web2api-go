package app

import (
	"fmt"
	"strconv"
	"time"
)

// 自动停用的号定时复检：换个出口抓一次 /app，能拿到登录态就重新启用。
//
// 只管被 autoDisableIfDead 停掉的号（kv 里有标记），用户手动停用的不碰。
// 判据跟「检测」按钮一样只抓页面、不发对话，不消耗生成配额。

// autoRecoverInterval 两次复检之间的间隔。
const autoRecoverInterval = 30 * time.Minute

func autoDisabledKey(id int64) string { return "auto_disabled:" + strconv.FormatInt(id, 10) }

func markAutoDisabled(id int64) error {
	return kvSet(autoDisabledKey(id), strconv.FormatInt(time.Now().Unix(), 10))
}

func clearAutoDisabled(id int64) error {
	if kvGet(autoDisabledKey(id)) != "" {
		return kvSet(autoDisabledKey(id), "")
	}
	return nil
}

func isAutoDisabled(id int64) bool { return kvGet(autoDisabledKey(id)) != "" }

// reenableAutoDisabled 在锁内重新确认「仍是自动停用」再启用：复检探测期间用户可能
// 手动改过状态（accountSetStatus 会清掉标记），那就不能再自动启用。
//
// 还要确认 cookie 没换过：探测的是旧 cookie，期间若换了新 cookie 又被停用，旧结论不算数。
func reenableAutoDisabled(id int64, probedCookie string) bool {
	accountStatusMu.Lock()
	defer accountStatusMu.Unlock()
	if !isAutoDisabled(id) {
		return false
	}
	res, err := getDB().Exec(
		`UPDATE accounts SET status='enabled' WHERE id=? AND status='disabled' AND cookie=?`, id, probedCookie)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false
	}
	_ = clearAutoDisabled(id) // 已经启用了；清不掉只会让下轮复检多跑一次（它跳过 enabled 的号）
	return true
}

// recoverProbe 经指定出口检测一次登录态；测试里替换。
var recoverProbe = func(a CookieAccount, proxyURL string) error {
	invalidateXSRF(a.Cookie)
	_, err := getXSRF(a.Cookie, a.AuthUser, proxyURL)
	return err
}

// recoverAutoDisabledAccounts 复检所有自动停用的号，返回恢复了几个。
//
// 每个号最多试两个出口：先避开它绑的那个（停用多半就是在那个出口上攒出来的），
// 出口连不上或又被拦就换一个。拿到登录态 → 启用；明确没登录态（没有 SNlM0e /
// 跳登录页）→ cookie 真死了，保持停用，不再浪费出口；其余结论不明，下轮再试。
func recoverAutoDisabledAccounts() int {
	recovered := 0
	for _, a := range accountList() {
		if a.Status != "disabled" || !isAutoDisabled(a.ID) {
			continue
		}
		// 先避开绑定的出口（停用多半是在那里攒出来的）；池里只剩它时 acquireSlotAvoid
		// 拿不到别的，再退回让它也参与，免得单出口部署永远复检不了。
		avoid := map[int64]bool{}
		if a.ProxyID > 0 && usableProxyCount() >= 2 {
			avoid[a.ProxyID] = true
		}
		var lastErr error
		for try := 0; try < 2; try++ {
			p, ok, err := acquireSlotAvoid(0, avoid)
			if !ok {
				lastErr = err
				break
			}
			if avoid[p.ID] { // 直连 / fallback_direct 不看 avoid，会把同一个出口再给一次
				releaseSlot(p.ID)
				break
			}
			err = recoverProbe(a, p.URL)
			releaseSlot(p.ID)
			if err == nil {
				if reenableAutoDisabled(a.ID, a.Cookie) {
					markAccountResult(a.ID, true, "")
					if p.ID > 0 {
						bindAccountProxy(a.ID, p.ID)
					}
					recovered++
					logf("[cookie] 账号 #%d 复检通过（出口 %s），已自动重新启用", a.ID, proxyLabel(p))
				}
				lastErr = nil
				break
			}
			lastErr = err
			if authFailIsStrong(err.Error()) {
				break
			}
			if p.ID > 0 && (isProxyError(err) || authFailWeak(err)) {
				recordProxyResult(p.ID, false, err.Error())
			}
			avoid[p.ID] = true // 直连（ID 0）也记上，第二次不会再走同一个出口
		}
		if lastErr != nil {
			logf("[cookie] 账号 #%d 复检未通过，保持停用：%s", a.ID, explainCookieFailure(lastErr))
		}
	}
	return recovered
}

func proxyLabel(p Proxy) string {
	if p.ID == 0 {
		return "直连"
	}
	if p.Name != "" {
		return p.Name
	}
	return fmt.Sprintf("#%d", p.ID)
}

package app

// API 提取源：把「请求一个 URL、返回一批 ip:port」这类代理商接口接进代理池。
//
// 提取型代理（如 udeal）的出口寿命很短而且没法预测：同一批里有的拿到就能用、有的
// 一直不通，能用的几分钟后就回 611「白名单不存在」。所以不按「维持 N 个、到期再换」
// 管理，而是当成消耗品滚动供给：
//
//   - 滚动提取：每 fetch_interval 秒提取一批（batch_size 个，自动改写提取链接里的
//     num 参数），池子里可用的没到上限才提。各批入池时间错开，到期时间也就错开，
//     不会整池同时失效。池子快空时（可用 < 2）不等间隔，10 秒内就补。
//   - 入池验活：经新出口请求一次 gemini.google.com/app，一次不过直接丢，不重试。
//   - 两段到期：过了 soft_ttl 不再分给新请求（正在用它的请求不受影响），过了
//     hard_ttl 删除。
//   - 后台探测：每 probe_interval 秒对每个可用的自动代理发一次 CONNECT 握手
//     （不请求页面），被拒或超时就删，不用等真实请求撞上去。
//   - 请求失败：自动代理只要记一次失败（recordProxyResult）就删，请求本身换出口重试。
//   - 挑出口时优先最新提取的。
//
// 自动代理和手工代理在请求路径上用同一套限流 slot；区别只在于生命周期由提取源管理。
//
// 安全约束：只要配了启用中的提取源，就视为「配了代理池」—— 池子暂时被清空（全部到期、
// 提取 API 出错）时请求返回 proxy_unavailable，而不是悄悄退回直连暴露本机 IP。

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ProxySource struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	APIURL        string `json:"api_url"`
	Enabled       bool   `json:"enabled"`
	Scheme        string `json:"scheme"`             // 提取结果没带协议时用：http / https / socks5 / socks5h
	BatchSize     int    `json:"batch_size"`         // 每次提取几个（改写链接里的 num）
	FetchInterval int    `json:"fetch_interval_sec"` // 两次提取的间隔
	MaxPool       int    `json:"max_pool"`           // 可用自动代理到这个数就不再提
	SoftTTL       int    `json:"soft_ttl_sec"`       // 入池多久后不再分给新请求，0 = 不限
	HardTTL       int    `json:"hard_ttl_sec"`       // 入池多久后删除，0 = 不限
	ProbeInterval int    `json:"probe_interval_sec"` // 后台 CONNECT 探测间隔，0 = 不探测
	Verify        bool   `json:"verify"`             // 入池前验活
	LastFetch     int64  `json:"last_fetch"`
	LastError     string `json:"last_error"`
	FetchCount    int64  `json:"fetch_count"`
	CreatedAt     int64  `json:"created_at"`
	Active        int    `json:"active"`  // 可用（没软到期、没熔断）的自动代理数（只读）
	Retired       int    `json:"retired"` // 已软到期、等硬到期删除的（只读）
}

const (
	proxySourceTick         = 5 * time.Second
	proxySourceFetchTimeout = 20 * time.Second
	proxyVerifyTimeout      = 10 * time.Second
	proxyProbeTimeout       = 8 * time.Second
	proxyVerifyURL          = "https://gemini.google.com/app"
	proxyProbeTarget        = "gemini.google.com:443"
	proxySourceMaxPool      = 50
	// 池子快空时不等 fetch_interval，但两次提取至少隔这么久，免得提取 API 一直返回坏 IP 时被打爆
	proxySourceUrgentGap = 10 * time.Second
	// 池子空了时一轮最多调几次提取 API
	proxySourceUrgentCalls = 3
)

var (
	proxySourceMu   sync.Mutex // 串行化巡检 / 手动提取，避免并发补货补超
	proxySourceKick = make(chan struct{}, 1)
	// 提取失败的退避：源 id -> 下次允许调用 API 的时刻
	proxySourceBackoffMu sync.Mutex
	proxySourceBackoff   = map[int64]time.Time{}
	proxySourceErrStreak = map[int64]int{}
	// 调度状态（内存里，重启后从头来）
	proxySourceSchedMu   sync.Mutex
	proxySourceNextFetch = map[int64]time.Time{}
	proxySourceNextProbe = map[int64]time.Time{}
)

// schedDue 到没到 m[id] 记的时刻；到了就把下次时刻推到 now+every 并返回 true。
func schedDue(m map[int64]time.Time, id int64, now time.Time, every time.Duration) bool {
	proxySourceSchedMu.Lock()
	defer proxySourceSchedMu.Unlock()
	if now.Before(m[id]) {
		return false
	}
	m[id] = now.Add(every)
	return true
}

// ─── 存取 ─────────────────────────────────────────────────────────────────

const proxySourceCols = `id, name, api_url, enabled, scheme, batch_size, fetch_interval_sec, pool_size,
        soft_ttl_sec, ttl_sec, probe_interval_sec, verify, last_fetch, last_error, fetch_count, created_at`

func listProxySources() []ProxySource {
	rows, err := getDB().Query(`SELECT ` + proxySourceCols + ` FROM proxy_sources ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ProxySource
	for rows.Next() {
		var s ProxySource
		var enabled, verify int
		if err := rows.Scan(&s.ID, &s.Name, &s.APIURL, &enabled, &s.Scheme, &s.BatchSize, &s.FetchInterval,
			&s.MaxPool, &s.SoftTTL, &s.HardTTL, &s.ProbeInterval, &verify, &s.LastFetch, &s.LastError,
			&s.FetchCount, &s.CreatedAt); err != nil {
			continue
		}
		s.Enabled, s.Verify = enabled == 1, verify == 1
		out = append(out, s)
	}
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	proxyMu.RLock()
	for i := range out {
		for _, p := range proxyCache {
			if p.SourceID != out[i].ID {
				continue
			}
			if proxyUsable(p, now, cd) {
				out[i].Active++
			} else if p.SoftExpiresAt > 0 && now >= p.SoftExpiresAt {
				out[i].Retired++
			}
		}
	}
	proxyMu.RUnlock()
	return out
}

func proxySourceByID(id int64) *ProxySource {
	for _, s := range listProxySources() {
		if s.ID == id {
			s := s
			return &s
		}
	}
	return nil
}

// anyProxySourceEnabled 有没有启用中的提取源。acquireSlot 据此把「池子暂时空了」
// 当成「代理不可用」而不是「没配代理」。
func anyProxySourceEnabled() bool {
	var n int
	if err := getDB().QueryRow(`SELECT COUNT(*) FROM proxy_sources WHERE enabled=1`).Scan(&n); err != nil {
		// 读库失败时宁可当作配了：最坏是返回 proxy_unavailable，而不是泄露本机 IP。
		return true
	}
	return n > 0
}

func normalizeProxySource(s *ProxySource) error {
	s.Name = strings.TrimSpace(s.Name)
	s.APIURL = strings.TrimSpace(s.APIURL)
	s.Scheme = strings.ToLower(strings.TrimSpace(s.Scheme))
	if s.Name == "" {
		return errors.New("名称不能为空")
	}
	low := strings.ToLower(s.APIURL)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return errors.New("提取 API 必须以 http:// 或 https:// 开头")
	}
	if _, err := url.Parse(s.APIURL); err != nil {
		return fmt.Errorf("提取 API 不是合法 URL: %v", err)
	}
	switch s.Scheme {
	case "":
		s.Scheme = "http"
	case "http", "https", "socks5", "socks5h":
	default:
		return errors.New("协议只能是 http / https / socks5 / socks5h")
	}
	if s.BatchSize <= 0 {
		s.BatchSize = 2
	}
	if s.BatchSize > 20 {
		return errors.New("每批个数超出范围 [1, 20]")
	}
	if s.FetchInterval <= 0 {
		s.FetchInterval = 60
	}
	if s.FetchInterval < 10 || s.FetchInterval > 3600 {
		return errors.New("提取间隔超出范围 [10, 3600] 秒")
	}
	if s.MaxPool <= 0 {
		s.MaxPool = 8
	}
	if s.MaxPool > proxySourceMaxPool {
		return fmt.Errorf("池子上限最多 %d", proxySourceMaxPool)
	}
	if s.SoftTTL < 0 || s.HardTTL < 0 || s.SoftTTL > 7*86400 || s.HardTTL > 7*86400 {
		return errors.New("到期时间超出范围 [0, 604800] 秒")
	}
	if s.HardTTL > 0 && s.SoftTTL > s.HardTTL {
		return errors.New("软到期不能晚于硬到期")
	}
	if s.HardTTL > 0 && s.SoftTTL == 0 {
		s.SoftTTL = s.HardTTL
	}
	if s.ProbeInterval < 0 || (s.ProbeInterval > 0 && s.ProbeInterval < 10) || s.ProbeInterval > 3600 {
		return errors.New("探测间隔超出范围：0（不探测）或 [10, 3600] 秒")
	}
	return nil
}

func proxySourceCreate(s ProxySource) (int64, error) {
	if err := normalizeProxySource(&s); err != nil {
		return 0, err
	}
	id, err := insertID(`INSERT INTO proxy_sources(name, api_url, enabled, scheme, batch_size, fetch_interval_sec,
        pool_size, soft_ttl_sec, ttl_sec, probe_interval_sec, max_fails, verify, created_at)
        VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.Name, s.APIURL, 1, s.Scheme, s.BatchSize, s.FetchInterval, s.MaxPool, s.SoftTTL, s.HardTTL,
		s.ProbeInterval, 1, b2i(s.Verify), time.Now().Unix())
	if err != nil {
		return 0, err
	}
	kickProxySources()
	return id, nil
}

func proxySourceUpdate(id int64, s ProxySource) error {
	if err := normalizeProxySource(&s); err != nil {
		return err
	}
	_, err := getDB().Exec(`UPDATE proxy_sources SET name=?, api_url=?, scheme=?, batch_size=?, fetch_interval_sec=?,
        pool_size=?, soft_ttl_sec=?, ttl_sec=?, probe_interval_sec=?, verify=? WHERE id=?`,
		s.Name, s.APIURL, s.Scheme, s.BatchSize, s.FetchInterval, s.MaxPool, s.SoftTTL, s.HardTTL,
		s.ProbeInterval, b2i(s.Verify), id)
	if err == nil {
		clearProxySourceBackoff(id)
		resetProxySourceSchedule(id)
		kickProxySources()
	}
	return err
}

func proxySourceSetEnabled(id int64, on bool) error {
	_, err := getDB().Exec(`UPDATE proxy_sources SET enabled=? WHERE id=?`, b2i(on), id)
	if err == nil {
		clearProxySourceBackoff(id)
		resetProxySourceSchedule(id)
		kickProxySources()
	}
	return err
}

// proxySourceDelete 删提取源，连同它拉进来的自动代理。
func proxySourceDelete(id int64) error {
	if _, err := getDB().Exec(`DELETE FROM proxy_sources WHERE id=?`, id); err != nil {
		return err
	}
	clearProxySourceBackoff(id)
	resetProxySourceSchedule(id)
	for _, p := range listProxies() {
		if p.SourceID == id {
			_ = proxyDelete(p.ID)
		}
	}
	return nil
}

func resetProxySourceSchedule(id int64) {
	proxySourceSchedMu.Lock()
	defer proxySourceSchedMu.Unlock()
	delete(proxySourceNextFetch, id)
	delete(proxySourceNextProbe, id)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ─── 后台巡检 ─────────────────────────────────────────────────────────────

// kickProxySources 让巡检尽快跑一轮（非阻塞，多次调用合并成一次）。
func kickProxySources() {
	select {
	case proxySourceKick <- struct{}{}:
	default:
	}
}

func startProxySourceLoop() {
	go func() {
		maintainProxySources()
		t := time.NewTicker(proxySourceTick)
		defer t.Stop()
		for {
			select {
			case <-t.C:
			case <-proxySourceKick:
				// 失败触发的 kick 往往成串到来，稍等一下合并
				time.Sleep(time.Second)
			}
			maintainProxySources()
		}
	}()
}

// maintainProxySources 一轮巡检：清理 → 到点就探测 → 到点或快空了就提取。
func maintainProxySources() {
	proxySourceMu.Lock()
	defer proxySourceMu.Unlock()
	sources := listProxySources()
	byID := map[int64]ProxySource{}
	for _, s := range sources {
		byID[s.ID] = s
	}
	reapAutoProxies(byID)
	now := time.Now()
	for _, s := range sources {
		if !s.Enabled {
			continue
		}
		if s.ProbeInterval > 0 && schedDue(proxySourceNextProbe, s.ID, now, time.Duration(s.ProbeInterval)*time.Second) {
			probeSourceProxies(s)
		}
		if proxySourceBackoffLeft(s.ID) > 0 {
			continue
		}
		usable := countUsableAutoProxies(s.ID)
		if usable >= s.MaxPool {
			continue
		}
		urgent := usable < 2 && now.Sub(time.Unix(s.LastFetch, 0)) >= proxySourceUrgentGap
		every := time.Duration(s.FetchInterval) * time.Second
		if !schedDue(proxySourceNextFetch, s.ID, now, every) {
			if !urgent {
				continue
			}
			// 快空了：提前提取，并从现在起重新计间隔
			proxySourceSchedMu.Lock()
			proxySourceNextFetch[s.ID] = now.Add(every)
			proxySourceSchedMu.Unlock()
		}
		if _, err := fetchProxyBatch(s); err != nil {
			logf("[proxy] 提取源 #%d %s 提取失败: %v", s.ID, s.Name, err)
		}
	}
}

func countUsableAutoProxies(sourceID int64) int {
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	n := 0
	proxyMu.RLock()
	for _, p := range proxyCache {
		if p.SourceID == sourceID && proxyUsable(p, now, cd) {
			n++
		}
	}
	proxyMu.RUnlock()
	return n
}

// reapAutoProxies 删掉该删的自动代理：所属源已删除/禁用、硬到期、失败过、被手动禁用。
func reapAutoProxies(sources map[int64]ProxySource) {
	now := time.Now().Unix()
	for _, p := range listProxies() {
		if p.SourceID <= 0 {
			continue
		}
		s, ok := sources[p.SourceID]
		reason := ""
		switch {
		case !ok:
			reason = "所属提取源已删除"
		case !s.Enabled:
			reason = "所属提取源已禁用"
		case p.ExpiresAt > 0 && now >= p.ExpiresAt:
			reason = "到期"
		case p.FailCount > 0:
			reason = "失败：" + truncate(p.LastError, 100)
		case !p.Enabled:
			reason = "被手动禁用"
		}
		if reason == "" {
			continue
		}
		if err := proxyDelete(p.ID); err != nil {
			logf("[proxy] 自动代理 #%d 清理失败: %v", p.ID, err)
			continue
		}
		logf("[proxy] 自动代理 #%d %s 已移除：%s", p.ID, maskProxyURL(p.URL), reason)
	}
}

// RefillResult 一次提取的结果，手动「立即提取」时回给面板。
type RefillResult struct {
	Need     int      `json:"need"`
	Added    int      `json:"added"`
	Calls    int      `json:"calls"`
	Rejected []string `json:"rejected,omitempty"` // 验活没过 / 重复的出口及原因
}

// fetchProxyBatch 提取一批放进池子（不超过上限）。调用方持有 proxySourceMu。
// 池子空着时最多连调 proxySourceUrgentCalls 次，直到至少进来一个。
func fetchProxyBatch(s ProxySource) (RefillResult, error) {
	res := RefillResult{}
	usable := countUsableAutoProxies(s.ID)
	res.Need = s.MaxPool - usable
	if res.Need <= 0 {
		return res, nil
	}
	maxCalls := 1
	if usable == 0 {
		maxCalls = proxySourceUrgentCalls
	}
	existing := map[string]bool{}
	for _, p := range listProxies() {
		existing[p.URL] = true
	}
	apiURL := withBatchSize(s.APIURL, s.BatchSize)
	var lastErr error
	for res.Calls < maxCalls && res.Added == 0 {
		res.Calls++
		cands, err := fetchProxyList(apiURL, s.Scheme)
		_, _ = getDB().Exec(`UPDATE proxy_sources SET last_fetch=?, fetch_count=fetch_count+1, last_error=? WHERE id=?`,
			time.Now().Unix(), srcErrText(err), s.ID)
		if err != nil {
			lastErr = err
			break
		}
		var fresh []string
		for _, u := range cands {
			if existing[u] {
				res.Rejected = append(res.Rejected, maskProxyURL(u)+"：池子里已有")
				continue
			}
			existing[u] = true
			fresh = append(fresh, u)
		}
		if s.Verify && len(fresh) > 0 {
			fresh = verifyProxies(fresh, &res)
		}
		for _, u := range fresh {
			if res.Added >= res.Need {
				break
			}
			if _, err := autoProxyCreate(s, u); err != nil {
				res.Rejected = append(res.Rejected, maskProxyURL(u)+"："+err.Error())
				continue
			}
			res.Added++
		}
	}
	if lastErr != nil && res.Added == 0 {
		noteProxySourceFailure(s.ID)
		return res, lastErr
	}
	clearProxySourceBackoff(s.ID)
	if res.Added > 0 || len(res.Rejected) > 0 {
		logf("[proxy] 提取源 #%d %s 提取 %d 次：入池 %d，丢弃 %d（可用 %d/%d）", s.ID, s.Name, res.Calls,
			res.Added, len(res.Rejected), usable+res.Added, s.MaxPool)
	}
	if res.Added == 0 {
		return res, errors.New("这批提取的出口都没通过验活")
	}
	return res, nil
}

// withBatchSize 把提取链接里的 num 参数改成 n（没有就不动：有的代理商不叫 num）。
func withBatchSize(apiURL string, n int) string {
	u, err := url.Parse(apiURL)
	if err != nil || n <= 0 {
		return apiURL
	}
	q := u.Query()
	if _, ok := q["num"]; !ok {
		return apiURL
	}
	q.Set("num", strconv.Itoa(n))
	u.RawQuery = q.Encode()
	return u.String()
}

func autoProxyCreate(s ProxySource, u string) (int64, error) {
	if err := validateProxyURL(u); err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	var soft, hard int64
	if s.SoftTTL > 0 {
		soft = now + int64(s.SoftTTL)
	}
	if s.HardTTL > 0 {
		hard = now + int64(s.HardTTL)
	}
	name := s.Name + " · " + proxyHostPort(u)
	id, err := insertID(`INSERT INTO proxies(name, url, enabled, weight, created_at, source_id, expires_at, soft_expires_at)
        VALUES (?,?,?,?,?,?,?,?)`, name, u, 1, 1, now, s.ID, hard, soft)
	if err != nil {
		return 0, err
	}
	loadProxies()
	return id, nil
}

func srcErrText(err error) string {
	if err == nil {
		return ""
	}
	return truncate(err.Error(), 300)
}

// ─── 探测 ─────────────────────────────────────────────────────────────────

// probeSourceProxies 并发探测这个源还在服役的自动代理，不通的删掉。
func probeSourceProxies(s ProxySource) {
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	var list []Proxy
	for _, p := range listProxies() {
		if p.SourceID == s.ID && proxyUsable(p, now, cd) {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return
	}
	type r struct {
		p   Proxy
		err error
	}
	ch := make(chan r, len(list))
	for _, p := range list {
		go func(p Proxy) { ch <- r{p, probeProxyFn(p.URL)} }(p)
	}
	for range list {
		x := <-ch
		if x.err == nil {
			continue
		}
		if err := proxyDelete(x.p.ID); err == nil {
			logf("[proxy] 自动代理 #%d %s 探测不通，已移除：%v", x.p.ID, maskProxyURL(x.p.URL), x.err)
		}
	}
}

// probeProxyFn 测试里替换掉。
var probeProxyFn = probeProxyReal

// probeProxyReal 只做 CONNECT 握手（http 代理）或建一次隧道（其他协议），不请求页面。
func probeProxyReal(proxyURL string) error {
	pu, err := url.Parse(proxyURL)
	if err != nil {
		return err
	}
	if pu.Scheme != "http" {
		// socks / https 代理：建隧道 + TLS 握手，同样不发 HTTP 请求
		tr := &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), proxyProbeTimeout)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+strings.TrimSuffix(proxyProbeTarget, ":443")+"/", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return fmt.Errorf("探测失败: %s", shortNetErr(err))
		}
		resp.Body.Close()
		return nil
	}
	c, err := net.DialTimeout("tcp", pu.Host, proxyProbeTimeout)
	if err != nil {
		return fmt.Errorf("连不上代理: %s", shortNetErr(err))
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(proxyProbeTimeout))
	req := "CONNECT " + proxyProbeTarget + " HTTP/1.1\r\nHost: " + proxyProbeTarget + "\r\n"
	if pu.User != nil {
		pass, _ := pu.User.Password()
		req += "Proxy-Authorization: Basic " + basicAuth(pu.User.Username(), pass) + "\r\n"
	}
	req += "\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		return fmt.Errorf("探测失败: %s", shortNetErr(err))
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return fmt.Errorf("探测失败: %s", shortNetErr(err))
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("代理拒绝 CONNECT：HTTP %s %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

func basicAuth(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// ─── 退避 ─────────────────────────────────────────────────────────────────

func proxySourceBackoffLeft(id int64) time.Duration {
	proxySourceBackoffMu.Lock()
	defer proxySourceBackoffMu.Unlock()
	if t, ok := proxySourceBackoff[id]; ok {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// noteProxySourceFailure 提取 API 失败后退避：1、2、4、8 分钟……封顶 15 分钟，
// 免得接口欠费 / 白名单没加时每 30 秒打一次。
func noteProxySourceFailure(id int64) {
	proxySourceBackoffMu.Lock()
	defer proxySourceBackoffMu.Unlock()
	n := proxySourceErrStreak[id]
	proxySourceErrStreak[id] = n + 1
	d := time.Minute << n
	if d > 15*time.Minute || d <= 0 {
		d = 15 * time.Minute
	}
	proxySourceBackoff[id] = time.Now().Add(d)
}

func clearProxySourceBackoff(id int64) {
	proxySourceBackoffMu.Lock()
	defer proxySourceBackoffMu.Unlock()
	delete(proxySourceBackoff, id)
	delete(proxySourceErrStreak, id)
}

// ─── 提取 API 与解析 ──────────────────────────────────────────────────────

// fetchProxyList 调一次提取 API，返回规范化后的代理 URL 列表。
// 提取 API 本身直连：它是代理商的管理接口，很多要求白名单 IP 就是本机出口。
func fetchProxyList(apiURL, scheme string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), proxySourceFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gemini-web2api/"+Version)
	resp, err := (&http.Client{Timeout: proxySourceFetchTimeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求提取 API 失败: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("读取提取 API 响应失败: %v", err)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("提取 API 返回 HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(body)), 160))
	}
	list := parseProxyList(string(body), scheme)
	if len(list) == 0 {
		// 余额不足、白名单没加、参数错误时，代理商一般返回一段文字或 JSON 错误，
		// 原样带出来，面板上才看得出是哪种。
		return nil, fmt.Errorf("提取 API 没返回可用的 ip:port: %s", truncate(strings.TrimSpace(string(body)), 160))
	}
	return list, nil
}

var (
	reProxyHostPort = regexp.MustCompile(`^(?:\[[0-9a-fA-F:]+\]|[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?):[0-9]{1,5}$`)
	reProxySplit    = regexp.MustCompile(`[\s,;|]+`)
)

// parseProxyList 兼容常见的提取 API 返回格式：
//
//	纯文本：每行 / 逗号 / 分号分隔的 ip:port、ip:port:user:pass、user:pass@ip:port、
//	       带协议的完整 URL
//	JSON：任意嵌套里的 {"ip"/"host"/"server": …, "port": …, "user"/"username", "pass"/"password"}，
//	      或者字符串元素 "ip:port"（例如 {"data":["1.2.3.4:8080"]}）
//
// 返回去重后的代理 URL，没带协议的补上 scheme。
func parseProxyList(body, scheme string) []string {
	if scheme == "" {
		scheme = "http"
	}
	var out []string
	seen := map[string]bool{}
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	trim := strings.TrimSpace(body)
	if strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") {
		var v interface{}
		dec := json.NewDecoder(strings.NewReader(trim))
		dec.UseNumber()
		if err := dec.Decode(&v); err == nil {
			walkProxyJSON(v, scheme, add)
			return out
		}
	}
	for _, tok := range reProxySplit.Split(trim, -1) {
		add(normalizeProxyToken(tok, scheme))
	}
	return out
}

func walkProxyJSON(v interface{}, scheme string, add func(string)) {
	switch x := v.(type) {
	case []interface{}:
		for _, e := range x {
			walkProxyJSON(e, scheme, add)
		}
	case map[string]interface{}:
		host := firstString(x, "ip", "host", "server", "proxy_ip", "addr", "address")
		port := firstString(x, "port", "proxy_port")
		if host != "" && port != "" {
			user := firstString(x, "user", "username", "account")
			pass := firstString(x, "pass", "password", "pwd")
			sch := strings.ToLower(firstString(x, "protocol", "scheme", "type"))
			switch sch {
			case "http", "https", "socks5", "socks5h":
			default:
				sch = scheme
			}
			add(buildProxyURL(sch, host, port, user, pass))
			return
		}
		// 形如 {"proxy":"1.2.3.4:8080"} 或者 {"data": [...]}
		for _, e := range x {
			walkProxyJSON(e, scheme, add)
		}
	case string:
		add(normalizeProxyToken(x, scheme))
	}
}

func firstString(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		for mk, v := range m {
			if !strings.EqualFold(mk, k) {
				continue
			}
			switch t := v.(type) {
			case string:
				if s := strings.TrimSpace(t); s != "" {
					return s
				}
			case json.Number:
				return t.String()
			case float64:
				return strconv.FormatInt(int64(t), 10)
			}
		}
	}
	return ""
}

// normalizeProxyToken 把一段文本规范成代理 URL，认不出来返回 ""。
func normalizeProxyToken(tok, scheme string) string {
	tok = strings.Trim(strings.TrimSpace(tok), `"'`)
	if tok == "" {
		return ""
	}
	if i := strings.Index(tok, "://"); i > 0 {
		u, err := url.Parse(tok)
		if err != nil || u.Host == "" || validateProxyURL(tok) != nil || !reProxyHostPort.MatchString(u.Host) {
			return ""
		}
		user, pass := "", ""
		if u.User != nil {
			user = u.User.Username()
			pass, _ = u.User.Password()
		}
		return buildProxyURL(strings.ToLower(u.Scheme), u.Hostname(), u.Port(), user, pass)
	}
	// user:pass@host:port
	if at := strings.LastIndex(tok, "@"); at > 0 {
		hp := tok[at+1:]
		cred := tok[:at]
		if !reProxyHostPort.MatchString(hp) {
			return ""
		}
		user, pass, _ := strings.Cut(cred, ":")
		h, p, _ := net.SplitHostPort(hp)
		return buildProxyURL(scheme, h, p, user, pass)
	}
	if reProxyHostPort.MatchString(tok) {
		h, p, err := net.SplitHostPort(tok)
		if err != nil {
			return ""
		}
		return buildProxyURL(scheme, h, p, "", "")
	}
	// host:port:user:pass
	parts := strings.Split(tok, ":")
	if len(parts) == 4 && reProxyHostPort.MatchString(parts[0]+":"+parts[1]) {
		return buildProxyURL(scheme, parts[0], parts[1], parts[2], parts[3])
	}
	return ""
}

func buildProxyURL(scheme, host, port, user, pass string) string {
	pn, err := strconv.Atoi(port)
	if err != nil || pn <= 0 || pn > 65535 || host == "" {
		return ""
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(pn))}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	return u.String()
}

func proxyHostPort(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// maskProxyURL 日志里不打印代理密码。
func maskProxyURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.UserPassword(u.User.Username(), "***")
	return u.String()
}

// ─── 验活 ─────────────────────────────────────────────────────────────────

// verifyProxies 并发经每个出口请求一次 gemini.google.com/app，只留下 200 的。
// 一次不过直接丢，不重试：提取不按个数收费，宁可多提几个也不等一个慢热的出口。
func verifyProxies(list []string, res *RefillResult) []string {
	type r struct {
		u   string
		err error
	}
	ch := make(chan r, len(list))
	for _, u := range list {
		go func(u string) { ch <- r{u, verifyProxy(u)} }(u)
	}
	ok := map[string]bool{}
	for range list {
		x := <-ch
		if x.err != nil {
			res.Rejected = append(res.Rejected, maskProxyURL(x.u)+"："+x.err.Error())
			continue
		}
		ok[x.u] = true
	}
	var out []string
	for _, u := range list { // 保持提取 API 给的顺序
		if ok[u] {
			out = append(out, u)
		}
	}
	return out
}

// verifyProxyFn 测试里替换掉，避免真的出网。
var verifyProxyFn = verifyProxyReal

func verifyProxy(u string) error { return verifyProxyFn(u) }

func verifyProxyReal(proxyURL string) error {
	pu, err := url.Parse(proxyURL)
	if err != nil {
		return err
	}
	tr := &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true, ForceAttemptHTTP2: false,
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
			if res.StatusCode != 200 {
				b, _ := io.ReadAll(io.LimitReader(res.Body, 200))
				return fmt.Errorf("代理拒绝 CONNECT：HTTP %s %s", res.Status, strings.TrimSpace(string(b)))
			}
			return nil
		}}
	defer tr.CloseIdleConnections()
	c := &http.Client{
		Timeout:   proxyVerifyTimeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequest(http.MethodGet, proxyVerifyURL, nil)
	req.Header.Set("User-Agent", currentBrowserUA())
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("验活失败: %v", shortNetErr(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == 200 {
		return nil
	}
	if loc := resp.Header.Get("Location"); strings.Contains(loc, "/sorry/") {
		return errors.New("验活失败: 出口已被 Google 拦截（302 → sorry）")
	}
	return fmt.Errorf("验活失败: HTTP %d", resp.StatusCode)
}

func shortNetErr(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "超时"
	}
	return truncate(err.Error(), 120)
}

// ─── 池子与运行时状态的联动 ───────────────────────────────────────────────

// dropProxyRuntime 代理被删后清掉它的限流 slot 和连接池，免得已删除的出口
// 在面板用量里留尸、连接池里留着空闲连接。
func dropProxyRuntime(id int64, proxyURL string) {
	if id > 0 {
		slotsMu.Lock()
		if s, ok := slots[id]; ok {
			s.mu.Lock()
			busy := s.inflight > 0
			s.mu.Unlock()
			if !busy {
				delete(slots, id)
			}
		}
		slotsMu.Unlock()
	}
	if proxyURL == "" {
		return
	}
	prefix := proxyURL + "|"
	stdlibClientCache.Range(func(k, v interface{}) bool {
		if ks, ok := k.(string); ok && strings.HasPrefix(ks, prefix) {
			stdlibClientCache.Delete(k)
			if c, ok := v.(*http.Client); ok {
				c.CloseIdleConnections()
			}
		}
		return true
	})
}

// keepaliveProxyURL 给没有可用绑定出口的账号挑一个保活出口。
// 没配代理池（也没有提取源）时走直连；配了但一个都用不上时，除非开了
// fallback_direct，否则报错跳过本轮，不让保活请求从本机 IP 出去。
func keepaliveProxyURL() (string, error) {
	proxyMu.RLock()
	n := len(proxyCache)
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	for _, p := range proxyCache {
		if proxyUsable(p, now, cd) {
			proxyMu.RUnlock()
			return p.URL, nil
		}
	}
	proxyMu.RUnlock()
	if n == 0 && !anyProxySourceEnabled() {
		return "", nil
	}
	if rtCfg().FallbackDirect {
		return "", nil
	}
	kickProxySources()
	return "", errors.New("proxy_unavailable: 代理池没有可用出口，跳过本轮保活（不走直连）")
}

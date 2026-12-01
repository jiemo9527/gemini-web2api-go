package app

// API 提取源：把「请求一个 URL、返回一批 ip:port」这类代理商接口接进代理池。
//
// 工作方式：
//   - 每个提取源维护 pool_size 条自动代理（proxies.source_id = 源 id）。
//   - 后台每 30 秒巡检一次：到期（expires_at）、连续失败 >= max_fails、或被手动禁用
//     的自动代理直接删掉，然后不够数就调提取 API 补齐。
//   - 自动代理失败时 recordProxyResult 会 kick 一下巡检，不等下一轮。
//   - 新拿到的出口可选先验活（经它请求一次 gemini.google.com/app），不通的直接丢弃，
//     不让坏出口进池子吃掉真实请求的重试预算。
//
// 自动代理和手工代理在请求路径上完全一样（同一套限流 slot、熔断、账号粘性），
// 区别只在于生命周期由提取源管理。
//
// 安全约束：只要配了启用中的提取源，就视为「配了代理池」—— 池子暂时被清空（全部到期、
// 提取 API 出错）时请求返回 proxy_unavailable，而不是悄悄退回直连暴露本机 IP。

import (
	"context"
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
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	APIURL     string `json:"api_url"`
	Enabled    bool   `json:"enabled"`
	Scheme     string `json:"scheme"`    // 提取结果没带协议时用：http / https / socks5 / socks5h
	PoolSize   int    `json:"pool_size"` // 维持多少条自动代理
	TTLSec     int    `json:"ttl_sec"`   // 每条自动代理的有效期，0 = 不过期
	MaxFails   int    `json:"max_fails"` // 连续失败几次就换掉
	Verify     bool   `json:"verify"`    // 入池前先验活
	LastFetch  int64  `json:"last_fetch"`
	LastError  string `json:"last_error"`
	FetchCount int64  `json:"fetch_count"`
	CreatedAt  int64  `json:"created_at"`
	Active     int    `json:"active"` // 当前池子里属于它的、可用的自动代理数（只读）
}

const (
	proxySourceTick         = 30 * time.Second
	proxySourceFetchTimeout = 20 * time.Second
	proxyVerifyTimeout      = 15 * time.Second
	proxyVerifyURL          = "https://gemini.google.com/app"
	// 一轮补货最多调几次提取 API，防止接口一直返回重复 / 坏出口时无限循环扣量。
	proxySourceMaxCallsPerRound = 6
	proxySourceMaxPool          = 50
)

var (
	proxySourceMu   sync.Mutex // 串行化巡检 / 手动提取，避免并发补货补超
	proxySourceKick = make(chan struct{}, 1)
	// 提取失败的退避：源 id -> 下次允许调用 API 的时刻
	proxySourceBackoffMu sync.Mutex
	proxySourceBackoff   = map[int64]time.Time{}
	proxySourceErrStreak = map[int64]int{}
)

// ─── 存取 ─────────────────────────────────────────────────────────────────

func listProxySources() []ProxySource {
	rows, err := getDB().Query(`SELECT id, name, api_url, enabled, scheme, pool_size, ttl_sec,
        max_fails, verify, last_fetch, last_error, fetch_count, created_at FROM proxy_sources ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ProxySource
	for rows.Next() {
		var s ProxySource
		var enabled, verify int
		if err := rows.Scan(&s.ID, &s.Name, &s.APIURL, &enabled, &s.Scheme, &s.PoolSize, &s.TTLSec,
			&s.MaxFails, &verify, &s.LastFetch, &s.LastError, &s.FetchCount, &s.CreatedAt); err != nil {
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
			if p.SourceID == out[i].ID && proxyUsable(p, now, cd) {
				out[i].Active++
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
	if s.PoolSize <= 0 {
		s.PoolSize = 3
	}
	if s.PoolSize > proxySourceMaxPool {
		return fmt.Errorf("维持数量最多 %d", proxySourceMaxPool)
	}
	if s.TTLSec < 0 || s.TTLSec > 7*86400 {
		return errors.New("有效期超出范围 [0, 604800] 秒")
	}
	if s.MaxFails <= 0 {
		s.MaxFails = 2
	}
	if s.MaxFails > 20 {
		return errors.New("失败替换阈值超出范围 [1, 20]")
	}
	return nil
}

func proxySourceCreate(s ProxySource) (int64, error) {
	if err := normalizeProxySource(&s); err != nil {
		return 0, err
	}
	id, err := insertID(`INSERT INTO proxy_sources(name, api_url, enabled, scheme, pool_size, ttl_sec,
        max_fails, verify, created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		s.Name, s.APIURL, 1, s.Scheme, s.PoolSize, s.TTLSec, s.MaxFails, b2i(s.Verify), time.Now().Unix())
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
	_, err := getDB().Exec(`UPDATE proxy_sources SET name=?, api_url=?, scheme=?, pool_size=?, ttl_sec=?,
        max_fails=?, verify=? WHERE id=?`,
		s.Name, s.APIURL, s.Scheme, s.PoolSize, s.TTLSec, s.MaxFails, b2i(s.Verify), id)
	if err == nil {
		clearProxySourceBackoff(id)
		kickProxySources()
	}
	return err
}

func proxySourceSetEnabled(id int64, on bool) error {
	_, err := getDB().Exec(`UPDATE proxy_sources SET enabled=? WHERE id=?`, b2i(on), id)
	if err == nil {
		clearProxySourceBackoff(id)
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
	for _, p := range listProxies() {
		if p.SourceID == id {
			_ = proxyDelete(p.ID)
		}
	}
	return nil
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
		// 启动先跑一轮：重启期间可能已经到期了一批
		maintainProxySources()
		t := time.NewTicker(proxySourceTick)
		defer t.Stop()
		for {
			select {
			case <-t.C:
			case <-proxySourceKick:
				// 失败触发的 kick 往往成串到来，稍等一下合并
				time.Sleep(2 * time.Second)
			}
			maintainProxySources()
		}
	}()
}

// maintainProxySources 一轮巡检：先清理，再补货。
func maintainProxySources() {
	proxySourceMu.Lock()
	defer proxySourceMu.Unlock()
	sources := listProxySources()
	byID := map[int64]ProxySource{}
	for _, s := range sources {
		byID[s.ID] = s
	}
	reapAutoProxies(byID)
	for _, s := range sources {
		if !s.Enabled {
			continue
		}
		if wait := proxySourceBackoffLeft(s.ID); wait > 0 {
			continue
		}
		if _, err := refillProxySource(s); err != nil {
			logf("[proxy] 提取源 #%d %s 补货失败: %v", s.ID, s.Name, err)
		}
	}
}

// reapAutoProxies 删掉该换的自动代理：所属源已删除/禁用、到期、连续失败够数、被手动禁用。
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
		case p.FailCount >= s.MaxFails:
			reason = fmt.Sprintf("连续失败 %d 次（%s）", p.FailCount, truncate(p.LastError, 80))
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

// RefillResult 一次补货的结果，手动「立即提取」时回给面板。
type RefillResult struct {
	Need     int      `json:"need"`
	Added    int      `json:"added"`
	Calls    int      `json:"calls"`
	Rejected []string `json:"rejected,omitempty"` // 验活没过 / 重复的出口及原因
}

// refillProxySource 把这个源的自动代理补到 pool_size。调用方持有 proxySourceMu。
func refillProxySource(s ProxySource) (RefillResult, error) {
	res := RefillResult{}
	now := time.Now().Unix()
	cd := rtCfg().ProxyCooldownMin
	have := 0
	existing := map[string]bool{}
	for _, p := range listProxies() {
		existing[p.URL] = true
		if p.SourceID == s.ID && proxyUsable(p, now, cd) {
			have++
		}
	}
	res.Need = s.PoolSize - have
	if res.Need <= 0 {
		return res, nil
	}
	var lastErr error
	for res.Calls < proxySourceMaxCallsPerRound && res.Added < res.Need {
		res.Calls++
		cands, err := fetchProxyList(s.APIURL, s.Scheme)
		_, _ = getDB().Exec(`UPDATE proxy_sources SET last_fetch=?, fetch_count=fetch_count+1, last_error=? WHERE id=?`,
			time.Now().Unix(), srcErrText(err), s.ID)
		if err != nil {
			lastErr = err
			break
		}
		fresh := cands[:0]
		for _, u := range cands {
			if existing[u] {
				res.Rejected = append(res.Rejected, maskProxyURL(u)+"：池子里已有")
				continue
			}
			existing[u] = true
			fresh = append(fresh, u)
		}
		if len(fresh) == 0 {
			continue
		}
		if s.Verify {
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
	if lastErr != nil {
		noteProxySourceFailure(s.ID)
		return res, lastErr
	}
	clearProxySourceBackoff(s.ID)
	if res.Added > 0 {
		logf("[proxy] 提取源 #%d %s 补入 %d 个出口（缺 %d，调用 API %d 次）", s.ID, s.Name, res.Added, res.Need, res.Calls)
	}
	if res.Added < res.Need {
		return res, fmt.Errorf("只补到 %d/%d 个可用出口", res.Added, res.Need)
	}
	return res, nil
}

func autoProxyCreate(s ProxySource, u string) (int64, error) {
	if err := validateProxyURL(u); err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	exp := int64(0)
	if s.TTLSec > 0 {
		exp = now + int64(s.TTLSec)
	}
	name := s.Name + " · " + proxyHostPort(u)
	id, err := insertID(`INSERT INTO proxies(name, url, enabled, weight, created_at, source_id, expires_at)
        VALUES (?,?,?,?,?,?,?)`, name, u, 1, 1, now, s.ID, exp)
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
// 被 Google 拦的出口（302 → /sorry/）、连不上的、超时的都在这一步丢掉。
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
	tr := &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true, ForceAttemptHTTP2: false}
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

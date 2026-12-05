package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const proxyImportMaxLines = 200
const proxyImportMaxBytes = 1 << 20

// Serialize imports so two simultaneous append operations cannot insert the same URL.
var proxyImportMu sync.Mutex

type proxyImportItem struct {
	Line   int    `json:"line"`
	Status string `json:"status"`
	ID     int64  `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Error  string `json:"error,omitempty"`
}

type proxyImportResult struct {
	Added   int               `json:"added"`
	Skipped int               `json:"skipped"`
	Failed  int               `json:"failed"`
	Items   []proxyImportItem `json:"items"`
}

// proxyImportKey drops display-only fragments but preserves all routing parameters.
func proxyImportKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i]
	}
	if isXrayProxy(raw) {
		// The compiled outbound excludes vmess ps and URI fragments; routing/security parameters remain.
		if b, err := xrayOutboundJSON(raw); err == nil {
			return "xray:" + string(b)
		}
	}
	if u, err := url.Parse(raw); err == nil {
		u.Fragment = ""
		u.Host = strings.ToLower(u.Host)
		return u.String()
	}
	return raw
}

var proxyImportSecretName = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://.*|(?:custom|password|passwd|token|secret|key)\s*[=:].*|\S+@\S+`)

func safeProxyImportName(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
	s = proxyImportSecretName.ReplaceAllString(s, "***")
	s = strings.TrimSpace(s)
	for len(s) > 120 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

func proxyImportName(raw string, line int) string {
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		if v, err := url.PathUnescape(raw[i+1:]); err == nil && strings.TrimSpace(v) != "" {
			return safeProxyImportName(v)
		}
	}
	if proxyScheme(raw) == "vmess" {
		body := raw[strings.Index(raw, "://")+3:]
		if i := strings.IndexByte(body, '#'); i >= 0 {
			body = body[:i]
		}
		// decodeB64 also accepts URL-safe and unpadded v2rayN exports.
		if b, err := decodeB64(body); err == nil {
			var v struct {
				PS string `json:"ps"`
			}
			if json.Unmarshal(b, &v) == nil && strings.TrimSpace(v.PS) != "" {
				return safeProxyImportName(v.PS)
			}
		}
	}
	return "导入代理 #" + strconv.Itoa(line)
}

// Only full proxy/share links are accepted. No subscription fetching or implicit direct fallback.
func validProxyImportURL(raw string) error {
	if strings.IndexFunc(raw, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return errors.New("代理地址无效")
	}
	if len(raw) > 16384 {
		return errors.New("代理链接过长")
	}
	if err := validateProxyURL(raw); err != nil {
		return errors.New("代理链接无效，请检查协议、端口及分享参数")
	}
	if isXrayProxy(raw) {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Opaque != "" || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("代理地址无效")
	}
	if _, _, err := splitHostPort(u); err != nil {
		return errors.New("代理地址需要有效的 host:port")
	}
	return nil
}

func handleAdminProxyImport(w http.ResponseWriter, r *http.Request) {
	if !proxyToolPost(w, r) {
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, proxyImportMaxBytes))
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "输入无效或超过 1 MiB"})
		return
	}
	if dec.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "只接受一个 JSON 对象"})
		return
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(body.Text, "\ufeff"), "\r\n", "\n"), "\r", "\n"), "\n")
	count := 0
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	if count == 0 || count > proxyImportMaxLines {
		writeJSON(w, 400, map[string]string{"error": "每批需要 1–200 条非空链接"})
		return
	}
	res, err := appendProxyImport(lines)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "导入失败，数据库写入未提交"})
		return
	}
	writeJSON(w, 200, res)
}

func appendProxyImport(lines []string) (proxyImportResult, error) {
	proxyImportMu.Lock()
	defer proxyImportMu.Unlock()
	out := proxyImportResult{Items: []proxyImportItem{}}
	tx, err := getDB().Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	// Take a database write lock before the snapshot, including across processes sharing PG/MySQL.
	// The dedicated kv row is held until commit; SQLite serializes the write transaction as well.
	if _, err = tx.Exec(upsert("kv", []string{"k", "v"}, []string{"k"}), "proxy_import_lock", "1"); err != nil {
		return out, err
	}
	rows, err := tx.Query("SELECT id, url FROM proxies ORDER BY id")
	if err != nil {
		return out, err
	}
	seen := map[string]int64{}
	for rows.Next() {
		var id int64
		var raw string
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return out, err
		}
		seen[proxyImportKey(raw)] = id
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	for i, line := range lines {
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		item := proxyImportItem{Line: i + 1}
		key := proxyImportKey(raw)
		if id, ok := seen[key]; ok {
			item.Status = "skipped"
			item.ID = id
			out.Skipped++
			out.Items = append(out.Items, item)
			continue
		}
		if err := validProxyImportURL(raw); err != nil {
			item.Status = "failed"
			item.Error = err.Error()
			out.Failed++
			out.Items = append(out.Items, item)
			continue
		}
		item.Name = proxyImportName(raw, i+1)
		q := `INSERT INTO proxies(name,url,enabled,weight,created_at) VALUES (?,?,?,?,?)`
		args := []any{item.Name, raw, 1, 1, time.Now().Unix()}
		if curDialect == dialectPostgres {
			err = tx.QueryRow(q+" RETURNING id", args...).Scan(&item.ID)
		} else {
			r, e := tx.Exec(q, args...)
			err = e
			if err == nil {
				item.ID, err = r.LastInsertId()
			}
		}
		if err != nil {
			return out, err
		}
		item.Status = "added"
		seen[key] = item.ID
		out.Added++
		out.Items = append(out.Items, item)
	}
	if err = tx.Commit(); err != nil {
		return out, err
	}
	loadProxies()
	return out, nil
}

var proxyHealthCheckFn = func(ctx context.Context, link string) error {
	if isXrayProxy(link) {
		return verifyXrayProcess(ctx, link)
	}
	return verifyProxyContext(ctx, link)
}
var proxyHealthSlots = make(chan struct{}, 4)

// Manual checks never write pool health, account state or demand timestamps.
func handleAdminProxyCheck(w http.ResponseWriter, r *http.Request, id int64) {
	if !proxyToolPost(w, r) {
		return
	}
	var chosen *Proxy
	for _, p := range listProxies() {
		if p.ID == id {
			c := p
			chosen = &c
			break
		}
	}
	if chosen == nil {
		writeJSON(w, 404, map[string]string{"error": "代理不存在"})
		return
	}
	select {
	case proxyHealthSlots <- struct{}{}:
		defer func() { <-proxyHealthSlots }()
	default:
		writeJSON(w, 429, map[string]string{"error": "测活繁忙，请稍后再试"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), proxyVerifyTimeout)
	defer cancel()
	start := time.Now()
	err := proxyHealthCheckFn(ctx, chosen.URL)
	result := map[string]any{"id": id, "ok": err == nil, "latency_ms": time.Since(start).Milliseconds()}
	if err != nil {
		// Do not echo raw errors: proxy replies and malformed share-link parsers can carry credentials.
		msg := "隧道连接或 TLS 握手失败（不是 Cookie 错误）"
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			msg = "测活超时"
		} else if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			msg = "测活已取消"
		}
		result["error"] = msg
	}
	// Keep Gemini reachability distinct from the optional echo service. The same
	// semaphore bounds both operations, and neither writes runtime/account health.
	if err == nil {
		ipCtx, ipCancel := context.WithTimeout(r.Context(), 4*time.Second)
		ip, ipErr := proxyExitIPFn(ipCtx, chosen.URL)
		ipCancel()
		if ipErr == nil && validExitIP(ip) != "" {
			result["exit_ip"] = validExitIP(ip)
		} else {
			result["exit_ip_error"] = "出口 IP 获取失败"
		}
	}
	writeJSON(w, 200, result)
}

func proxyToolPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return false
	}
	if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
		writeJSON(w, 403, map[string]string{"error": "X-Requested-With required"})
		return false
	}
	return true
}

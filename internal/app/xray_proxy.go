package app

// xray 内核出口：代理池里的 vmess:// / vless:// / trojan:// / ss:// / hysteria2:// 分享链接。
//
// 做法：每条链接在进程内起一个只有一个 outbound、没有 inbound 的 xray 实例（不监听任何端口），
// 用 core.Dial 直接拿到一条到目标的 net.Conn，交给 http.Transport.DialContext。
// 目标地址按域名交给远端解析（跟 socks5h 一样），本机不做 DNS。
//
// 跟 http/socks 出口的差别要清楚：
//   - core.Dial 是异步的，拨号本身几乎不会失败；出口不通要到后面的 TLS 握手才暴露。
//     proxyRoundTripper 按 GotConn 判 ProxyError，握手前的失败照样归 proxy_failed，换出口重试。
//   - xray 返回的连接不支持 deadline（SetDeadline 是空实现），这里用定时器到点关连接来模拟，
//     dialProxyConn 那套「建连上限」才对它有效。
//   - 提取源仍只收 http/https/socks5：短效提取型出口不会给分享链接，而且每条链接要起一个实例。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	xlog "github.com/xtls/xray-core/common/log"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"

	// conf.Build 固定会带上的 app
	_ "github.com/xtls/xray-core/app/dispatcher"
	_ "github.com/xtls/xray-core/app/log"
	_ "github.com/xtls/xray-core/app/policy"
	_ "github.com/xtls/xray-core/app/proxyman/inbound"
	_ "github.com/xtls/xray-core/app/proxyman/outbound"

	// 出站协议
	_ "github.com/xtls/xray-core/proxy/hysteria"
	_ "github.com/xtls/xray-core/proxy/shadowsocks"
	_ "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	_ "github.com/xtls/xray-core/proxy/trojan"
	_ "github.com/xtls/xray-core/proxy/vless/outbound"
	_ "github.com/xtls/xray-core/proxy/vmess/outbound"

	// 传输层
	_ "github.com/xtls/xray-core/transport/internet/grpc"
	_ "github.com/xtls/xray-core/transport/internet/headers/http"
	_ "github.com/xtls/xray-core/transport/internet/headers/noop"
	_ "github.com/xtls/xray-core/transport/internet/httpupgrade"
	_ "github.com/xtls/xray-core/transport/internet/hysteria"
	_ "github.com/xtls/xray-core/transport/internet/reality"
	_ "github.com/xtls/xray-core/transport/internet/splithttp"
	_ "github.com/xtls/xray-core/transport/internet/tcp"
	_ "github.com/xtls/xray-core/transport/internet/tls"
	_ "github.com/xtls/xray-core/transport/internet/udp"
	_ "github.com/xtls/xray-core/transport/internet/websocket"
)

// xray 的默认日志处理器直接写 stdout，每次编译 vmess/trojan/ss/ws 配置都会刷一条弃用警告。
// 实例自己的 log 配置是 none，这里把编译阶段（实例还没起来时）的输出也丢掉；出错信息走返回值。
type xrayDiscardLog struct{}

func (xrayDiscardLog) Handle(xlog.Message) {}

func init() { xlog.RegisterHandler(xrayDiscardLog{}) }

// xraySchemes 走 xray 内核的分享链接前缀（小写，不含 ://）。
var xraySchemes = []string{"vmess", "vless", "trojan", "ss", "hysteria2", "hy2"}

// proxyScheme 取 URL 的协议名（小写）；没有 :// 返回 ""。
func proxyScheme(s string) string {
	i := strings.Index(s, "://")
	if i <= 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(s[:i]))
}

func isXrayProxy(s string) bool {
	sch := proxyScheme(s)
	for _, x := range xraySchemes {
		if sch == x {
			return true
		}
	}
	return false
}

// ─── 分享链接 → xray JSON 配置 ─────────────────────────────────────────────

// xrayOutboundJSON 把分享链接翻成只有一个 outbound 的 xray JSON 配置。
func xrayOutboundJSON(link string) ([]byte, error) {
	link = strings.TrimSpace(link)
	var ob map[string]any
	var err error
	switch proxyScheme(link) {
	case "vmess":
		ob, err = parseVmessLink(link)
	case "vless":
		ob, err = parseVlessLink(link)
	case "trojan":
		ob, err = parseTrojanLink(link)
	case "ss":
		ob, err = parseSSLink(link)
	case "hysteria2", "hy2":
		ob, err = parseHy2Link(link)
	default:
		return nil, fmt.Errorf("不是 xray 分享链接")
	}
	if err != nil {
		return nil, err
	}
	ob["tag"] = "out"
	return json.Marshal(map[string]any{
		"log":       map[string]any{"loglevel": "none", "access": "none"},
		"outbounds": []any{ob},
	})
}

// buildXrayConfig 解析并编译配置，不出网。入池校验和起实例共用。
func buildXrayConfig(link string) (*core.Config, error) {
	raw, err := xrayOutboundJSON(link)
	if err != nil {
		return nil, err
	}
	jc, err := serial.DecodeJSONConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("xray 配置解析失败: %v", err)
	}
	cfg, err := jc.Build()
	if err != nil {
		return nil, fmt.Errorf("xray 配置无效: %v", err)
	}
	return cfg, nil
}

func validateXrayLink(link string) error {
	_, err := buildXrayConfig(link)
	return err
}

func splitHostPort(u *url.URL) (string, int, error) {
	host := u.Hostname()
	if host == "" {
		return "", 0, errors.New("缺少服务器地址")
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p <= 0 || p > 65535 {
		return "", 0, errors.New("端口无效（不支持端口跳跃写法）")
	}
	return host, p, nil
}

func isTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// streamParams 是各协议分享链接里共用的传输层参数（键名按 v2rayN / Xray 分享链接标准）。
type streamParams struct {
	network, security            string
	sni, fp, alpn, pcs           string
	insecure                     bool
	host, path, headerType       string
	serviceName, mode, authority string
	pbk, sid, spx, pqv           string
	defaultSNI                   string
}

func streamParamsFromQuery(q url.Values, defaultSNI string) streamParams {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v
			}
		}
		return ""
	}
	return streamParams{
		network:     strings.ToLower(get("type", "network")),
		security:    strings.ToLower(get("security")),
		sni:         get("sni", "peer", "serverName"),
		fp:          get("fp", "fingerprint"),
		alpn:        get("alpn"),
		pcs:         get("pcs", "pinSHA256", "pinnedPeerCertSha256"),
		insecure:    isTrue(get("allowInsecure", "insecure", "allow_insecure")),
		host:        get("host"),
		path:        get("path"),
		headerType:  strings.ToLower(get("headerType")),
		serviceName: get("serviceName"),
		mode:        get("mode"),
		authority:   get("authority"),
		pbk:         get("pbk", "publicKey"),
		sid:         get("sid", "shortId"),
		spx:         get("spx", "spiderX"),
		pqv:         get("pqv"),
		defaultSNI:  defaultSNI,
	}
}

// buildStream 生成 streamSettings。
func buildStream(p streamParams) (map[string]any, error) {
	ss := map[string]any{}
	switch p.network {
	case "", "tcp", "raw":
		ss["network"] = "raw"
		if p.headerType == "http" {
			req := map[string]any{"path": []string{orDefault(p.path, "/")}}
			if p.host != "" {
				req["headers"] = map[string]any{"Host": splitList(p.host)}
			}
			ss["rawSettings"] = map[string]any{"header": map[string]any{"type": "http", "request": req}}
		}
	case "ws", "websocket":
		ss["network"] = "ws"
		ss["wsSettings"] = map[string]any{"path": orDefault(p.path, "/"), "host": p.host}
	case "httpupgrade":
		ss["network"] = "httpupgrade"
		ss["httpupgradeSettings"] = map[string]any{"path": orDefault(p.path, "/"), "host": p.host}
	case "grpc", "gun":
		ss["network"] = "grpc"
		g := map[string]any{"serviceName": p.serviceName, "multiMode": strings.EqualFold(p.mode, "multi")}
		if p.authority != "" {
			g["authority"] = p.authority
		}
		ss["grpcSettings"] = g
	case "xhttp", "splithttp":
		ss["network"] = "xhttp"
		x := map[string]any{"path": orDefault(p.path, "/"), "host": p.host}
		if p.mode != "" {
			x["mode"] = p.mode
		}
		ss["xhttpSettings"] = x
	default:
		return nil, fmt.Errorf("不支持的传输方式 %q（支持 tcp/raw、ws、httpupgrade、grpc、xhttp）", p.network)
	}

	switch p.security {
	case "", "none":
		ss["security"] = "none"
	case "tls", "xtls":
		t, err := buildTLS(p)
		if err != nil {
			return nil, err
		}
		ss["security"] = "tls"
		ss["tlsSettings"] = t
	case "reality":
		if p.pbk == "" {
			return nil, errors.New("reality 缺少 pbk（公钥）")
		}
		r := map[string]any{
			"serverName":  orDefault(p.sni, p.defaultSNI),
			"fingerprint": orDefault(p.fp, "chrome"),
			"password":    p.pbk,
			"shortId":     p.sid,
		}
		if p.spx != "" {
			r["spiderX"] = p.spx
		}
		if p.pqv != "" {
			r["mldsa65Verify"] = p.pqv
		}
		ss["security"] = "reality"
		ss["realitySettings"] = r
	default:
		return nil, fmt.Errorf("不支持的 security %q", p.security)
	}
	return ss, nil
}

// buildTLS：xray 已在 2026-06-01 移除 allowInsecure，跳过证书校验要改用 pcs（证书 SHA256 指纹）。
func buildTLS(p streamParams) (map[string]any, error) {
	t := map[string]any{"serverName": orDefault(p.sni, p.defaultSNI)}
	if p.fp != "" {
		t["fingerprint"] = p.fp
	}
	if a := splitList(p.alpn); len(a) > 0 {
		t["alpn"] = a
	}
	if p.pcs != "" {
		t["pinnedPeerCertSha256"] = p.pcs
	} else if p.insecure {
		return nil, errors.New("链接要求跳过证书校验（allowInsecure/insecure=1），xray 已不支持；请在链接里加 pcs=<服务器证书 SHA256>")
	}
	return t, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// sniDefault：地址是域名时默认 SNI 用它，是 IP 时留空。
func sniDefault(host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	return host
}

func parseVlessLink(link string) (map[string]any, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("vless 链接格式错误: %v", err)
	}
	host, port, err := splitHostPort(u)
	if err != nil {
		return nil, err
	}
	if u.User == nil || u.User.Username() == "" {
		return nil, errors.New("vless 链接缺少 UUID")
	}
	q := u.Query()
	st, err := buildStream(streamParamsFromQuery(q, sniDefault(host)))
	if err != nil {
		return nil, err
	}
	s := map[string]any{
		"address":    host,
		"port":       port,
		"id":         u.User.Username(),
		"encryption": orDefault(q.Get("encryption"), "none"),
	}
	if f := q.Get("flow"); f != "" {
		s["flow"] = f
	}
	return map[string]any{"protocol": "vless", "settings": s, "streamSettings": st}, nil
}

func parseTrojanLink(link string) (map[string]any, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("trojan 链接格式错误: %v", err)
	}
	host, port, err := splitHostPort(u)
	if err != nil {
		return nil, err
	}
	if u.User == nil || u.User.Username() == "" {
		return nil, errors.New("trojan 链接缺少密码")
	}
	q := u.Query()
	sp := streamParamsFromQuery(q, sniDefault(host))
	if sp.security == "" {
		sp.security = "tls" // trojan 链接不写 security 时默认就是 TLS
	}
	st, err := buildStream(sp)
	if err != nil {
		return nil, err
	}
	s := map[string]any{"address": host, "port": port, "password": u.User.Username()}
	if f := q.Get("flow"); f != "" {
		s["flow"] = f
	}
	return map[string]any{"protocol": "trojan", "settings": s, "streamSettings": st}, nil
}

// parseVmessLink 处理 v2rayN 格式：vmess://base64(JSON)。
func parseVmessLink(link string) (map[string]any, error) {
	body := strings.TrimSpace(link[len("vmess://"):])
	if i := strings.IndexByte(body, '#'); i >= 0 {
		body = body[:i]
	}
	raw, err := decodeB64(body)
	if err != nil {
		return nil, errors.New("vmess 链接不是 v2rayN 格式（base64 JSON）")
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("vmess 链接里的 JSON 无法解析")
	}
	str := func(k string) string {
		switch v := m[k].(type) {
		case string:
			return strings.TrimSpace(v)
		case float64:
			return strconv.FormatInt(int64(v), 10)
		}
		return ""
	}
	host := str("add")
	port, perr := strconv.Atoi(str("port"))
	if host == "" || perr != nil || port <= 0 || port > 65535 {
		return nil, errors.New("vmess 链接缺少有效的 add / port")
	}
	if str("id") == "" {
		return nil, errors.New("vmess 链接缺少 id")
	}
	sp := streamParams{
		network:    strings.ToLower(str("net")),
		security:   strings.ToLower(str("tls")),
		sni:        str("sni"),
		fp:         str("fp"),
		alpn:       str("alpn"),
		pcs:        str("pcs"),
		insecure:   isTrue(str("allowInsecure")) || isTrue(str("insecure")),
		host:       str("host"),
		path:       str("path"),
		headerType: strings.ToLower(str("type")),
		pbk:        str("pbk"),
		sid:        str("sid"),
		spx:        str("spx"),
		defaultSNI: orDefault(str("host"), sniDefault(host)),
	}
	if sp.network == "grpc" {
		sp.serviceName = sp.path
		sp.mode = sp.headerType // v2rayN 把 gun/multi 放在 type 里
		sp.headerType = ""
	}
	if sp.network == "xhttp" || sp.network == "splithttp" {
		sp.mode = sp.headerType
		sp.headerType = ""
	}
	st, err := buildStream(sp)
	if err != nil {
		return nil, err
	}
	s := map[string]any{
		"address":  host,
		"port":     port,
		"id":       str("id"),
		"security": orDefault(str("scy"), "auto"),
	}
	return map[string]any{"protocol": "vmess", "settings": s, "streamSettings": st}, nil
}

// parseSSLink 兼容 SIP002（ss://base64(method:pass)@host:port 或百分号编码的 method:pass）
// 和旧格式 ss://base64(method:pass@host:port)。带 plugin 的不支持。
func parseSSLink(link string) (map[string]any, error) {
	body := link[len("ss://"):]
	if i := strings.IndexByte(body, '#'); i >= 0 {
		body = body[:i]
	}
	if !strings.Contains(body, "@") {
		q := ""
		if i := strings.IndexAny(body, "/?"); i >= 0 {
			body, q = body[:i], body[i:]
		}
		dec, err := decodeB64(body)
		if err != nil {
			return nil, errors.New("ss 链接格式错误")
		}
		body = string(dec) + q
	}
	u, err := url.Parse("ss://" + body)
	if err != nil {
		return nil, fmt.Errorf("ss 链接格式错误: %v", err)
	}
	if u.Query().Get("plugin") != "" {
		return nil, errors.New("不支持带 plugin 的 ss 链接")
	}
	host, port, err := splitHostPort(u)
	if err != nil {
		return nil, err
	}
	if u.User == nil {
		return nil, errors.New("ss 链接缺少加密方式和密码")
	}
	method, pass := "", ""
	if p, ok := u.User.Password(); ok {
		method, pass = u.User.Username(), p
	} else if dec, err := decodeB64(u.User.Username()); err == nil && strings.Contains(string(dec), ":") {
		method, pass, _ = strings.Cut(string(dec), ":")
	} else {
		method, pass, _ = strings.Cut(u.User.Username(), ":")
	}
	if method == "" || pass == "" {
		return nil, errors.New("ss 链接缺少加密方式或密码")
	}
	s := map[string]any{"address": host, "port": port, "method": strings.ToLower(method), "password": pass}
	return map[string]any{"protocol": "shadowsocks", "settings": s}, nil
}

// parseHy2Link：hysteria2://auth@host:port/?sni=&obfs=salamander&obfs-password=&pinSHA256=
func parseHy2Link(link string) (map[string]any, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("hysteria2 链接格式错误（不支持端口跳跃）: %v", err)
	}
	host, port, err := splitHostPort(u)
	if err != nil {
		return nil, err
	}
	auth := ""
	if u.User != nil {
		auth = u.User.Username()
		if p, ok := u.User.Password(); ok {
			auth += ":" + p
		}
	}
	q := u.Query()
	sp := streamParamsFromQuery(q, sniDefault(host))
	if sp.alpn == "" {
		sp.alpn = "h3"
	}
	t, err := buildTLS(sp)
	if err != nil {
		return nil, err
	}
	st := map[string]any{
		"network":          "hysteria",
		"security":         "tls",
		"tlsSettings":      t,
		"hysteriaSettings": map[string]any{"version": 2, "auth": auth},
	}
	switch strings.ToLower(q.Get("obfs")) {
	case "":
	case "salamander":
		st["finalmask"] = map[string]any{"udp": []any{map[string]any{
			"type": "salamander", "settings": map[string]any{"password": q.Get("obfs-password")},
		}}}
	default:
		return nil, fmt.Errorf("不支持的 hysteria2 obfs %q", q.Get("obfs"))
	}
	s := map[string]any{"version": 2, "address": host, "port": port}
	return map[string]any{"protocol": "hysteria", "settings": s, "streamSettings": st}, nil
}

func decodeB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if us, err := url.PathUnescape(s); err == nil {
		s = us
	}
	s = strings.TrimRight(s, "=")
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(s)
}

// maskXrayLink 日志/面板里只显示协议和服务器地址，UUID、密码、公钥、obfs 密码都不出现。
func maskXrayLink(link string) string {
	sch := proxyScheme(link)
	if raw, err := xrayOutboundJSON(link); err == nil {
		var c struct {
			Outbounds []struct {
				Settings struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
				} `json:"settings"`
			} `json:"outbounds"`
		}
		if json.Unmarshal(raw, &c) == nil && len(c.Outbounds) == 1 && c.Outbounds[0].Settings.Address != "" {
			s := c.Outbounds[0].Settings
			return sch + "://***@" + net.JoinHostPort(s.Address, strconv.Itoa(s.Port))
		}
	}
	return sch + "://***"
}

// ─── 实例与拨号 ─────────────────────────────────────────────────────────────

var (
	xrayMu        sync.Mutex
	xrayInstances = map[string]*core.Instance{}
)

func xrayInstanceFor(link string) (*core.Instance, error) {
	xrayMu.Lock()
	defer xrayMu.Unlock()
	if inst, ok := xrayInstances[link]; ok {
		return inst, nil
	}
	cfg, err := buildXrayConfig(link)
	if err != nil {
		return nil, err
	}
	inst, err := core.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("xray 实例创建失败: %v", err)
	}
	if err := inst.Start(); err != nil {
		_ = inst.Close()
		return nil, fmt.Errorf("xray 实例启动失败: %v", err)
	}
	xrayInstances[link] = inst
	return inst, nil
}

// dropXrayInstance 代理被删除或改了链接后关掉对应实例。
func dropXrayInstance(link string) {
	xrayMu.Lock()
	inst, ok := xrayInstances[link]
	delete(xrayInstances, link)
	xrayMu.Unlock()
	if ok {
		_ = inst.Close()
	}
}

// dialXray 经 xray 出口连 target（host:port，域名交给远端解析）。
func dialXray(ctx context.Context, link, target string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inst, err := xrayInstanceFor(link)
	if err != nil {
		return nil, err
	}
	dest, err := xnet.ParseDestination("tcp:" + target)
	if err != nil {
		return nil, fmt.Errorf("目标地址无效 %s: %v", target, err)
	}
	// core.Dial 不阻塞；连接寿命由调用方 Close 决定，不能挂在拨号 ctx 上（它可能在请求结束时取消）。
	c, err := core.Dial(context.Background(), inst, dest)
	if err != nil {
		return nil, fmt.Errorf("xray 出口拨号失败: %v", err)
	}
	return newDeadlineConn(c), nil
}

// dialXrayCheck owns an isolated instance: cancellation stops actual outbound dialing,
// and Close tears it down. It must never populate the generation instance cache.
func dialXrayCheck(ctx context.Context, link, target string) (net.Conn, error) {
	cfg, err := buildXrayConfig(link)
	if err != nil {
		return nil, err
	}
	inst, err := core.NewWithContext(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err = inst.Start(); err != nil {
		_ = inst.Close()
		return nil, err
	}
	dest, err := xnet.ParseDestination("tcp:" + target)
	if err != nil {
		_ = inst.Close()
		return nil, err
	}
	c, err := core.Dial(ctx, inst, dest)
	if err != nil {
		_ = inst.Close()
		return nil, err
	}
	wrapped := &xrayCheckConn{Conn: newDeadlineConn(c), instance: inst}
	context.AfterFunc(ctx, func() { _ = wrapped.Close() })
	return wrapped, nil
}

type xrayCheckConn struct {
	net.Conn
	instance *core.Instance
	once     sync.Once
}

func (c *xrayCheckConn) Close() error {
	c.once.Do(func() { _ = c.Conn.Close(); _ = c.instance.Close() })
	return nil
}

// deadlineConn 给不支持 deadline 的连接补上 deadline：到点直接关连接，阻塞的读写随之返回。
// 只够用在「建连阶段设上限、交付后撤掉」这种用法上，到期后连接不可再用。
type deadlineConn struct {
	net.Conn
	mu    sync.Mutex
	timer *time.Timer
}

func newDeadlineConn(c net.Conn) *deadlineConn { return &deadlineConn{Conn: c} }

func (c *deadlineConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if t.IsZero() {
		return nil
	}
	d := time.Until(t)
	if d <= 0 {
		go c.Conn.Close()
		return nil
	}
	c.timer = time.AfterFunc(d, func() { _ = c.Conn.Close() })
	return nil
}

func (c *deadlineConn) SetReadDeadline(t time.Time) error  { return c.SetDeadline(t) }
func (c *deadlineConn) SetWriteDeadline(t time.Time) error { return c.SetDeadline(t) }

func (c *deadlineConn) Close() error {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

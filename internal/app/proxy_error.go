package app

// 代理层错误的识别。
//
// 走代理的请求失败有两类，处理方式完全不同：
//
//  1. 连接都没建起来：连不上代理、代理拒绝 CONNECT（提取代理过期后回 611
//     「白名单不存在」、407 要认证）、CONNECT 阶段被断开（unexpected EOF）、
//     经代理的 TLS 握手失败。请求根本没到 Google，跟 cookie 无关 —— 该换出口。
//  2. 连接建起来之后的失败：Google 回 401/302/429、空响应、读 body 中途断开。
//
// 以前两类混在一起：第 1 类在取 XSRF 时出现，就被当成「cookie 不可用」去换号、
// 去轮转 cookie，面板上一片「cookie 池里 N 个账号都不可用」，而真正坏掉的出口
// 失败计数为 0，一直留在池子里接流量。
//
// 判据用 httptrace 的 GotConn：它在「拨号 + CONNECT + TLS」全部完成、连接交给
// 请求时才触发。RoundTrip 报错而 GotConn 没触发，就是第 1 类。

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

// proxyErrPrefix 进错误文本，recordProxyResult 这类只拿到字符串的地方靠它识别。
const proxyErrPrefix = "proxy_failed: "

// proxySetupTimeout 拨号 / CONNECT / TLS 握手各自的上限。
const proxySetupTimeout = 15 * time.Second

// ProxyError 是出口代理本身的失败（连接没建起来）。
type ProxyError struct {
	Proxy string
	Err   error
}

func (e *ProxyError) Error() string {
	return proxyErrPrefix + maskProxyURL(e.Proxy) + ": " + e.Err.Error()
}

func (e *ProxyError) Unwrap() error { return e.Err }

// isProxyError 这个错误是不是出口代理的锅。
func isProxyError(err error) bool {
	if err == nil {
		return false
	}
	var pe *ProxyError
	return errors.As(err, &pe) || strings.Contains(err.Error(), proxyErrPrefix)
}

// exitBlockedError 经代理抓 /app 拿到 401/403，但页面没跳登录、也不是「没登录态」：
// 多半是这个出口 IP 被 Google 拦了。跟 ProxyError 一样换出口重试，但它不是代理连不上，
// 文本保留原始的 "fetch /app: HTTP 403"。
type exitBlockedError struct {
	ProxyID int64
	Err     error
}

func (e *exitBlockedError) Error() string { return e.Err.Error() }
func (e *exitBlockedError) Unwrap() error { return e.Err }

func isExitBlocked(err error) bool {
	var eb *exitBlockedError
	return errors.As(err, &eb)
}

// proxyRoundTripper 包一层 Transport，把「连接没建起来」的错误标成 *ProxyError。
type proxyRoundTripper struct {
	t     *http.Transport
	proxy string
}

func (p *proxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var got atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		got.Store(true)
		// 拨号时设的建连截止时间到这里撤掉，后面的流式读写不受它限制。
		if info.Conn != nil {
			_ = info.Conn.SetDeadline(time.Time{})
		}
	}}
	resp, err := p.t.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	// 调用方自己取消 / 整体超时不算代理的锅
	if err != nil && !got.Load() && req.Context().Err() == nil {
		var pe *ProxyError
		if !errors.As(err, &pe) {
			err = &ProxyError{Proxy: p.proxy, Err: err}
		}
	}
	return resp, err
}

func (p *proxyRoundTripper) CloseIdleConnections() { p.t.CloseIdleConnections() }

// dialProxyConn 连代理，并给「连代理 + CONNECT + TLS」整段设一个截止时间，
// 连接交给请求时（GotConn）撤掉。Transport 自带的 CONNECT 等待是写死的 1 分钟，
// 黑洞出口要挂那么久才失败。
func dialProxyConn(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: proxySetupTimeout, KeepAlive: 30 * time.Second}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(2 * proxySetupTimeout))
	return c, nil
}

// markProxyBrokenByURL 按 URL 找到池子里那条记一次代理层失败（保活这类只拿得到 URL 的地方用）。
func markProxyBrokenByURL(proxyURL string, err error) {
	if proxyURL == "" || err == nil {
		return
	}
	proxyMu.RLock()
	var id int64
	for _, p := range proxyCache {
		if p.URL == proxyURL {
			id = p.ID
			break
		}
	}
	proxyMu.RUnlock()
	if id > 0 {
		recordProxyResult(id, false, err.Error())
	}
}

// autoProxyIdleTimeout 经自动代理的请求在没配 stream_idle_timeout_sec 时用的空闲超时。
const autoProxyIdleTimeout = 45 * time.Second

// autoProxyHeaderTimeout 经自动代理发出请求后等响应头的上限。StreamGenerate 先回头再流式
// 吐内容，慢模型挂起也是拿到头之后卡在 body，所以这个上限只拦「出口把请求吞了、永远不回」。
const autoProxyHeaderTimeout = 60 * time.Second

// proxyIsAuto 这个 URL 是不是提取源拉来的自动代理。
func proxyIsAuto(proxyURL string) bool {
	if proxyURL == "" {
		return false
	}
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.URL == proxyURL {
			return p.SourceID > 0
		}
	}
	return false
}

func headerTimeoutFor(proxyURL string) time.Duration {
	if proxyIsAuto(proxyURL) {
		return autoProxyHeaderTimeout
	}
	return 0
}

// isMidStreamTransportErr 连接建好之后的传输层错误：中途断开、TLS 记录损坏、读超时、
// 空闲看门狗掐断。不包括上游的业务错误（出错话术、降级、HTTP 状态码）和调用方取消。
func isMidStreamTransportErr(err error) bool {
	if err == nil || errors.Is(err, errUpstreamFailureReply) || errors.Is(err, context.Canceled) {
		return false
	}
	var mde *ModelDowngradedError
	if errors.As(err, &mde) {
		return false
	}
	if errors.Is(err, errIdleTimeout) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"bad record MAC", "connection reset", "broken pipe", "unexpected EOF",
		"use of closed network connection", "tls:", "http2:", "Client.Timeout"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

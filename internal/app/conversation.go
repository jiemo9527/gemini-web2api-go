package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

// convState 是一路 Gemini 原生会话的状态。整条会话绑定同一个 cookie / 出口，中途不换
// —— 换了 Gemini 就当成另一个会话，续接的 cid 失效。
type convState struct {
	cid, rid, rcid, tok26 string
	turn                  int    // 会话内轮次索引，填 inner[17]，逐轮 +1
	cookie                string // 会话绑定 cookie：登录号的 cookie，或匿名 /app 拿的 session
	sapisid               string // 登录态算 SAPISIDHASH 用；匿名为空
	isLogin               bool
	accountID             int64
	avoidProxies          map[int64]bool // 本次调用里被拦过的出口，换出口重试时避开
	authuser              int            // 登录号的账号序号（/u/N）；整条会话不变，匿名为 0
	proxyID               int64
	proxyURL              string
	updated               time.Time
}

const (
	// convTTL 跟导出 cookie ~2 小时寿命对齐，过期的会话状态没有复用价值。
	convTTL = 90 * time.Minute
	convMax = 4000
)

var (
	convMu    sync.Mutex
	convStore = map[string]*convState{}
)

// convTake atomically consumes the longest matching proper prefix. A state is
// never left under an old fingerprint after Google advances it: concurrent
// duplicates and forks start fresh instead of mutating the same upstream turn.
func convTake(keys []string) (*convState, int) {
	convMu.Lock()
	defer convMu.Unlock()
	for i := len(keys) - 2; i >= 0; i-- {
		st, ok := convStore[keys[i]]
		if !ok {
			continue
		}
		delete(convStore, keys[i])
		if time.Since(st.updated) > convTTL {
			continue
		}
		copy := *st
		return &copy, i + 1
	}
	return nil, 0
}

// convPut 存一路会话，超量就按最旧的淘汰一批。
func convPut(key string, st *convState) {
	if key == "" {
		return
	}
	convMu.Lock()
	defer convMu.Unlock()
	snapshot := *st
	snapshot.updated = time.Now()
	convStore[key] = &snapshot
	if len(convStore) > convMax {
		// 简单淘汰：删掉过期的；还超就删最旧的一小批。
		var oldestK string
		var oldestT time.Time
		first := true
		for k, v := range convStore {
			if time.Since(v.updated) > convTTL {
				delete(convStore, k)
				continue
			}
			if first || v.updated.Before(oldestT) {
				oldestK, oldestT, first = k, v.updated, false
			}
		}
		if len(convStore) > convMax && oldestK != "" {
			delete(convStore, oldestK)
		}
	}
}

// canonicalMessages retains the semantic message structure, including tools.
// JSON escaping makes embedded control characters unambiguous.
func canonicalMessages(messages []map[string]interface{}) string {
	b, _ := json.Marshal(normalizeConversationMessages(messages))
	return string(b)
}

func hashStr(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

var rcidRe = regexp.MustCompile(`"(rc_[A-Za-z0-9_-]{6,})"`)

// candidateID 取帧里的回复候选 id：inner[4][0][0]（rc_xxx）。
func candidateID(f []interface{}) string {
	if len(f) <= 4 {
		return ""
	}
	cands, ok := f[4].([]interface{})
	if !ok || len(cands) == 0 {
		return ""
	}
	first, ok := cands[0].([]interface{})
	if !ok || len(first) == 0 {
		return ""
	}
	if s, ok := first[0].(string); ok && strings.HasPrefix(s, "rc_") {
		return s
	}
	return ""
}

// parseConvIDs 从 StreamGenerate 响应里取续接要用的四样：cid=[1][0]、rid=[1][1]、
// tok26=帧[26]、rcid=帧[4][0][0] 的 rc_xxx（登录态续接第 3 位要用它，匿名为空）。
// rcid 要从解开的内层 JSON 里取：外层原始串里引号是转义的（\"rc_xxx\"），
// 正则 "(rc_…)" 匹配不上，正则只留作兜底。
func parseConvIDs(raw string) (cid, rid, rcid, tok26 string) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 || row[0] != "wrb.fr" {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var f []interface{}
			if json.Unmarshal([]byte(payload), &f) != nil {
				continue
			}
			if len(f) > 1 {
				if meta, ok := f[1].([]interface{}); ok && len(meta) >= 2 {
					if s, ok := meta[0].(string); ok && s != "" {
						cid = s
					}
					if s, ok := meta[1].(string); ok && s != "" {
						rid = s
					}
				}
			}
			if len(f) > 26 {
				if s, ok := f[26].(string); ok && s != "" {
					tok26 = s
				}
			}
			if s := candidateID(f); s != "" {
				rcid = s
			}
		}
	}
	if rcid == "" {
		if m := rcidRe.FindStringSubmatch(raw); m != nil {
			rcid = m[1]
		}
	}
	return
}

// getAnonSession 匿名 GET /app 拿一份 session cookie（NID/COMPASS 等），给匿名多轮当会话
// 载体。续接请求必须每轮带上它，否则被服务端当新会话（实测不带 0/4 通、带 4/4 通）。
// 必须走跟正式请求同一出口。
func getAnonSession(proxyURL string) (string, error) {
	req := func() (*http.Response, io.ReadCloser, []string, error) {
		if proxyURL != "" {
			r, err := http.NewRequest("GET", "https://gemini.google.com/app", nil)
			if err != nil {
				return nil, nil, nil, err
			}
			applyChromeHeaders(r)
			for k, v := range appPageHeaders() {
				r.Header.Set(k, v)
			}
			resp, err := getStdlibClient(proxyURL).Do(r)
			if err != nil {
				return nil, nil, nil, err
			}
			return resp, resp.Body, resp.Header.Values("Set-Cookie"), nil
		}
		r, err := fhttp.NewRequest("GET", "https://gemini.google.com/app", nil)
		if err != nil {
			return nil, nil, nil, err
		}
		applyBrowserFHeaders(r)
		for k, v := range appPageHeaders() {
			r.Header.Set(k, v)
		}
		resp, err := getTLSClient().Do(r)
		if err != nil {
			return nil, nil, nil, err
		}
		return nil, resp.Body, resp.Header.Values("Set-Cookie"), nil
	}
	_, body, setCookies, err := req()
	if err != nil {
		return "", err
	}
	if body != nil {
		io.Copy(io.Discard, body)
		body.Close()
	}
	var pairs []string
	seen := map[string]bool{}
	for _, sc := range setCookies {
		nv := strings.SplitN(sc, ";", 2)[0]
		name := strings.TrimSpace(strings.SplitN(nv, "=", 2)[0])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		pairs = append(pairs, strings.TrimSpace(nv))
	}
	if len(pairs) == 0 {
		return "", fmt.Errorf("匿名 /app 没返回 Set-Cookie")
	}
	return strings.Join(pairs, "; "), nil
}

// convAccountUnusableError 是会话绑定的登录号取不到 XSRF：cookie 失效或被拦。
// 新会话据此换下一个号；续接的会话绑死在这个号上，只能报错。
type convAccountUnusableError struct {
	AccountID int64
	Err       error
}

func (e *convAccountUnusableError) Error() string { return "取 XSRF 失败: " + e.Err.Error() }
func (e *convAccountUnusableError) Unwrap() error { return e.Err }

// convXSRF 给登录态会话取 XSRF，失败时的处理跟单轮路径（gemini.go 挑号那段）一致：
// 先强制轮转一次再重取，救回来就把新 cookie 换进会话；救不回来且是 cookie 的错
// （xsrfErrBlamesCookie）就记一次失败。之前这里失败直接返回，不计数也不换号，
// 开着 multi_turn 时死号的 fail_count 永远是 0、一直显示健康，新会话每次轮到它都失败。
func convXSRF(conv *convState, proxyURL string, proxyID int64) (string, error) {
	tok, err := getXSRF(conv.cookie, conv.authuser, proxyURL)
	if err == nil {
		return tok, nil
	}
	// 出口代理连不上：不是号的问题，不轮转、不记 cookie 失败、不换号；
	// 熔断出口后原样报错，客户端重试时会挑到别的出口。
	if isProxyError(err) {
		markProxyBrokenByURL(proxyURL, err)
		logf("[conv] 账号 #%d 的出口连不上：%v", conv.accountID, err)
		return "", err
	}
	// 出口被拦的 403：记失败（带出口），熔断出口，不轮转。客户端重试会换出口。
	if proxyID > 0 && authFailWeak(err) {
		markCookieByStatusVia(conv.accountID, proxyID, 403, err.Error())
		recordProxyResult(proxyID, false, err.Error())
		logf("[conv] 账号 #%d 经出口取页面被拒：%v", conv.accountID, err)
		return "", &exitBlockedError{ProxyID: proxyID, Err: err}
	}
	if acct := accountByID(conv.accountID); acct != nil {
		if _, _, rerr := rotateAccount(*acct); rerr == nil {
			if fresh := accountByID(conv.accountID); fresh != nil {
				if tok2, err2 := getXSRF(fresh.Cookie, fresh.AuthUser, proxyURL); err2 == nil {
					logf("[cookie] 账号 #%d 轮转后恢复可用", fresh.ID)
					conv.cookie = fresh.Cookie
					conv.sapisid = extractSAPISID(fresh.Cookie)
					return tok2, nil
				}
			}
		}
	}
	if xsrfErrBlamesCookie(err) {
		markCookieByStatusVia(conv.accountID, proxyID, 401, err.Error())
	}
	logf("[conv] 账号 #%d 不可用：%v", conv.accountID, err)
	return "", &convAccountUnusableError{AccountID: conv.accountID, Err: err}
}

// streamGenerateConv 发一路会话的一轮。turn==0 是首轮（建会话），>0 是续接（只发新消息）。
// 整条会话绑定 conv.cookie / conv.proxyID，中途不换号不换出口。成功后回填 conv 的
// cid/rid/rcid/tok26 和 turn+1，供下一轮续接。
func streamGenerateConv(prompt string, mc ModelConfig, conv *convState,
	onDelta, onReasoning func(string)) (*StreamResult, error) {
	markProxyDemand()
	p, slotOK, slotErr := acquireSlotAvoid(conv.proxyID, conv.avoidProxies)
	if !slotOK {
		return &StreamResult{}, slotErr
	}
	defer releaseSlot(p.ID)
	proxyURL := p.URL
	pickedOK := p.ID > 0

	// 首轮定出口；续接沿用会话原出口（acquireSlot 已优先，但拿不到原出口时只能换，
	// 换了续接大概率失败，靠调用方回退到全量重发兜底）。
	if conv.turn == 0 {
		conv.proxyID = p.ID
		conv.proxyURL = proxyURL
		// 匿名首轮：没有登录 cookie，就地拿一份 session cookie 当会话载体。
		if conv.cookie == "" && !conv.isLogin {
			c, err := getAnonSession(proxyURL)
			if err != nil {
				return &StreamResult{ProxyID: p.ID, ProxyName: p.Name}, fmt.Errorf("建匿名会话失败: %w", err)
			}
			conv.cookie = c
		}
	}

	// 登录态每轮要带 at（XSRF）；匿名不要。
	xsrf := ""
	if conv.isLogin && conv.cookie != "" {
		tok, err := convXSRF(conv, proxyURL, p.ID)
		if err != nil {
			return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID}, err
		}
		xsrf = tok
	}

	inner := make([]interface{}, innerSlots)
	inner[0] = []interface{}{prompt, 0, nil, nil, nil, nil, 0}
	inner[1] = []interface{}{"en"}
	if conv.turn == 0 {
		inner[2] = []interface{}{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	} else {
		// 续接：[cid, rid, rcid(登录)/""(匿名), null×6, tok26]
		inner[2] = []interface{}{conv.cid, conv.rid, conv.rcid,
			nil, nil, nil, nil, nil, nil, conv.tok26}
	}
	inner[6] = []interface{}{0}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	inner[17] = []interface{}{[]interface{}{conv.turn}}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []interface{}{4}
	inner[41] = []interface{}{1}
	inner[53] = 0
	reqUUID := uuid.NewString()
	inner[59] = reqUUID
	inner[61] = []interface{}{}
	inner[68] = 1
	mode := mc.wireMode(conv.isLogin) // 匿名续接也带 /app 拿的 session cookie，不能拿 cookie 非空判登录
	inner[79] = mode
	tw := mc.thinkWire()
	inner[80] = tw
	inner[91] = 0
	inner[96] = 0
	if tw != thinkingNormal {
		inner[96] = 1
	}
	applyNoHangSlots(inner, mc.Mode, conv.isLogin,
		conv.isLogin && paidAccount(conv.cookie, conv.sapisid, xsrf, proxyURL, conv.authuser), tw)

	buildBody := func() (string, error) {
		packet, err := marshalGenerationPacket(inner)
		if err != nil {
			return "", err
		}
		form := url.Values{"f.req": {packet}}
		if xsrf != "" {
			form.Set("at", xsrf)
		}
		return form.Encode(), nil
	}
	body, err := buildBody()
	if err != nil {
		return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID}, err
	}

	geminiHeaders := buildGeminiHeaders(conv.cookie, conv.sapisid, mc.HexID)
	setAuthUserHeaders(geminiHeaders, conv.authuser)
	geminiHeaders["x-goog-ext-525001261-jspb"] = buildModelHeader(mc.HexID, mode, mc.thinkWire(), uuid.NewString())
	geminiHeaders["x-goog-ext-525005358-jspb"] = fmt.Sprintf(`["%s",1]`, reqUUID)

	reqid := time.Now().UnixNano() % 1000000
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate?bl=%s&hl=en&_reqid=%d&rt=c",
		geminiBase(conv.authuser), currentBL(proxyURL), reqid)

	tracker := &deltaTracker{}
	rtracker := &deltaTracker{}
	strictCheck := strictLineCheck(mc, func() int64 { return conv.accountID })
	var lineCB func(string) error
	if onDelta != nil || onReasoning != nil || strictCheck != nil {
		lineCB = func(line string) error {
			if strictCheck != nil {
				if err := strictCheck(line); err != nil {
					return err
				}
			}
			// 出错话术在吐给客户端之前拦下，中断读取走重试（见 gemini.go 同一处）。
			if failureReplyInLine(line) {
				return errUpstreamFailureReply
			}
			if onReasoning != nil {
				if r := reasoningInLine(line); r != "" {
					if d := rtracker.Push(r); d != "" {
						onReasoning(d)
					}
				}
			}
			if onDelta == nil {
				return nil
			}
			for _, t := range renderedTextsInLine(line, false) {
				if d := tracker.Push(t); d != "" {
					onDelta(d)
				}
			}
			return nil
		}
	}

	t0 := time.Now()
	var lastErr error
	for attempt := 0; attempt < rtCfg().RetryAttempts; attempt++ {
		statusCode, raw, ttfb, setCookie, err := doGeminiRequest(endpoint, body, geminiHeaders, proxyURL, lineCB)
		if len(setCookie) > 0 && conv.cookie != "" {
			if merged := mergeSetCookie(conv.cookie, setCookie); merged != conv.cookie {
				conv.cookie = merged
			}
		}
		if statusCode == http.StatusOK && err == nil && tracker.emitted == "" && rtracker.emitted == "" && generationProfileDenied(string(raw)) {
			// 1061：这个号用不了这个模型。新会话由上层换号，续接会话作废。
			lastErr = &GenerationDeniedError{Requested: mc.Upstream, AccountID: conv.accountID}
			break
		}
		// 降级：同一个号重试还是降级，直接交给上层（见 gemini.go 同一处）。
		var mde *ModelDowngradedError
		if errors.As(err, &mde) {
			return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID,
				UpstreamModel: mde.Reported, TotalMs: time.Since(t0).Milliseconds(),
				Emitted: tracker.emitted, EmittedReasoning: rtracker.emitted}, err
		}
		// 自动代理（提取型短效 IP）请求中途断开：当出口失败，交给上层换出口（同 gemini.go）。
		if err != nil && pickedOK && p.SourceID > 0 && isMidStreamTransportErr(err) && !isProxyError(err) {
			err = &ProxyError{Proxy: proxyURL, Err: err}
		}
		if err != nil || statusCode != 200 || !hasContentFrame(string(raw)) {
			if err == nil && statusCode == 200 {
				lastErr = fmt.Errorf("续接无内容帧（会话可能已失效，raw %d 字节）", len(raw))
			} else if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("upstream HTTP %d: %s", statusCode, truncate(string(raw), 160))
			}
			// 出错话术跟出口无关，不记进代理健康度
			if pickedOK && !errors.Is(err, errUpstreamFailureReply) {
				recordProxyResult(p.ID, false, lastErr.Error())
			}
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			// 出口连不上：同一个出口上重试没用，交给 callGeminiConv 换出口。
			if pickedOK && isProxyError(err) {
				break
			}
			if !retryAfterTimeout(err) {
				logf("上游超时，retry_on_timeout 关着，不再重试: %v", err)
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				if errors.Is(err, errUpstreamFailureReply) {
					logf("retry %d/%d: %v", attempt+1, rtCfg().RetryAttempts, err)
				}
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// 非流式没有 lineCB，在这里补判出错话术。续接状态还没回填，重发仍接在上一轮后面。
		if hasFailureReply(string(raw)) {
			lastErr = errUpstreamFailureReply
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				logf("retry %d/%d: %v", attempt+1, rtCfg().RetryAttempts, lastErr)
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// 成功：回填续接状态。
		cid, rid, rcid, tok26 := parseConvIDs(string(raw))
		if cid != "" {
			conv.cid = cid
		}
		if rid != "" {
			conv.rid = rid
		}
		if conv.isLogin && rcid != "" {
			conv.rcid = rcid
		}
		conv.tok26 = tok26 // 每轮更新（可能为空）
		conv.turn++
		if pickedOK {
			recordProxyResult(p.ID, true, "")
		}
		if conv.isLogin {
			markCookieByStatus(conv.accountID, 200, "") // 跟单轮一样，成功清掉这个号的连续失败
		}
		result := &StreamResult{
			Emitted:          tracker.emitted,
			EmittedReasoning: rtracker.emitted,
			Raw:              string(raw),
			Reasoning:        extractReasoning(string(raw)),
			UpstreamModel:    extractUpstreamModel(string(raw)),
			ProxyID:          p.ID,
			ProxyName:        p.Name,
			AccountID:        conv.accountID,
			TTFBMs:           ttfb,
			TotalMs:          time.Since(t0).Milliseconds(),
		}
		fetchUnrequestedMedia(mc, result, conv.cookie, conv.sapisid, xsrf, proxyURL, conv.authuser)
		return result, nil
	}
	return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID}, lastErr
}

// callGeminiConv 是多轮开启时的入口：按历史前缀识别续接。
//   - 命中已知历史前缀 → 发全部新增消息（user 或 tool 结果），历史留服务端。
//   - 没命中 → 新建会话，首轮发全量拼接的历史（含 tools 指令，把当前上下文交给服务端）。
//
// 支持 tools（续接里也解析 ```tool_call``` 围栏）；图片走原单轮路径（callGemini）。
func callGeminiConv(messages []map[string]interface{}, mc ModelConfig,
	tools []map[string]interface{}, toolChoice interface{},
	onDelta, onReasoning func(string), options ...conversationOptions) (string, []ToolCall, *StreamResult, error) {
	messages = normalizeConversationMessages(messages)
	var opt conversationOptions
	if len(options) > 0 {
		opt = options[0]
	}
	scope := convScopeKey(mc, tools, toolChoice, opt.requestScope)
	conv, prefixLen := convTake(convPrefixKeys(messages, scope, opt.normalizeToolIDs))
	fresh := conv == nil

	var prompt string
	if fresh {
		// 首轮带上 tools 指令：模型要靠它知道怎么吐 tool_call 围栏，续接轮不再重发
		//（指令已在服务端首轮历史里）。
		prompt, _ = messagesToPrompt(messages, tools, toolChoice)
		logf("[conv] 新会话，首轮发 %d 字节（tools=%d）", len(prompt), len(tools))
		// 首轮是全量内联，没有转附件这条路：超过单请求上限就会被上游从尾部截掉，
		// 本地先拒。新会话还没占用任何会话状态，直接返回即可。
		if budget := rtCfg().MaxPromptBytes; budget > 0 && len(prompt) > budget {
			return "", nil, &StreamResult{}, &PromptTooLongError{Bytes: len(prompt), Budget: budget, HasCookie: true}
		}
	} else {
		prompt = buildPrompt(messages[prefixLen:], nil, nil)
		logf("[conv] 续接命中 turn=%d，只发 %d 字节（新增 %d 条消息，历史留服务端）", conv.turn, len(prompt), len(messages)-prefixLen)
		// 续接增量同样不能超过单请求上限。本地拒绝时上游还没动，把刚取走的会话放回原键，
		// 客户端压缩后重试仍能续接；放回的是原历史前缀，不会接到别的分支上。
		if budget := rtCfg().MaxPromptBytes; budget > 0 && len(prompt) > budget {
			if keys := convPrefixKeys(messages, scope, opt.normalizeToolIDs); prefixLen > 0 && prefixLen <= len(keys) {
				convPut(keys[prefixLen-1], conv)
			}
			return "", nil, &StreamResult{}, &PromptTooLongError{Bytes: len(prompt), Budget: budget, HasCookie: true}
		}
	}

	// strict_model 换号只对新会话做：续接的会话绑死在原来的号上，降级了只记冷却、
	// 报错作废这路会话，客户端重试时当新会话全量重发，自然挑到别的号。
	exclude := map[int64]bool{}
	var res *StreamResult
	var err error
	avoid := map[int64]bool{} // 出口被拦（/app 403）时换出口重试，不换号
	exitRetries := 0
	var retryAcct *CookieAccount
	for try := 0; try < maxCookieTries; try++ {
		if fresh {
			conv = &convState{avoidProxies: avoid}
			// 有 cookie 池就用登录号（能力更全），否则匿名（首轮就地拿 session cookie）。
			// #20 匿名优先：模型不需要登录态时不占号（多轮已被 gate 限成无图无工具，附件
			// 恒无，所以第二个参数传 false）。必须在调用前短路：挑号会更新
			// last_used_at，调了不用等于白占一轮。
			if retryAcct != nil {
				a := retryAcct
				retryAcct = nil
				conv.cookie, conv.sapisid, conv.isLogin = a.Cookie, extractSAPISID(a.Cookie), true
				conv.accountID, conv.authuser, conv.proxyID = a.ID, a.AuthUser, a.ProxyID
			} else if !anonFirstEligible(mc, false) {
				a, _, perr := pickAccountForModel(mc, exclude)
				if perr != nil {
					// 换号时已经没号可挑：上一个号是取不到 XSRF，就报它，别说成降级
					var unusable *convAccountUnusableError
					if try > 0 && errors.As(err, &unusable) {
						break
					}
					// 剩下的全是用不了这个模型的号：上一个号也是 1061 就报池子整体用不了。
					var deniedAll *GenerationDeniedError
					if errors.As(perr, &deniedAll) {
						var lastDenied *GenerationDeniedError
						if try > 0 && !errors.As(err, &lastDenied) && err != nil {
							break
						}
						return "", nil, &StreamResult{}, perr
					}
					var last *ModelDowngradedError
					if try > 0 && errors.As(err, &last) {
						// 换号时已经没号可挑：报上一个号真实的降级，补上解冻时间
						last.RetryAfter = perr.(*ModelDowngradedError).RetryAfter
						break
					}
					return "", nil, &StreamResult{}, perr
				}
				if a != nil {
					conv.cookie = a.Cookie
					conv.sapisid = extractSAPISID(a.Cookie)
					conv.isLogin = true
					conv.accountID = a.ID
					conv.authuser = a.AuthUser
					conv.proxyID = a.ProxyID
				}
			}
		}
		res, err = runConversationTurn(prompt, mc, conv, onDelta, onReasoning)
		// 出口连不上（代理断开 / CONNECT 失败 / 提取代理中途死掉）或出口被拦：熔断那个出口，
		// 同一个号换个出口再来，不占换号次数。已经往客户端吐过内容就不能重来。
		// 以前只处理「被拦」，代理断开直接变成客户端看到的 502。
		if (isProxyError(err) || isExitBlocked(err) || (!fresh && isMidStreamTransportErr(err))) &&
			exitRetries < maxProxyRetries && convNothingEmitted(res) {
			exitRetries++
			badProxy := conv.proxyID
			var blocked *exitBlockedError
			if errors.As(err, &blocked) && blocked.ProxyID > 0 {
				badProxy = blocked.ProxyID
			} else if res != nil && res.ProxyID > 0 {
				badProxy = res.ProxyID
			}
			if badProxy > 0 {
				avoid[badProxy] = true
			}
			if fresh {
				if a := accountByID(conv.accountID); conv.isLogin && a != nil && a.Status == "enabled" {
					retryAcct = a // 换出口不换号
				}
			} else {
				// 续接轮的出口坏了：续接状态绑在原出口上、上游是否已推进也说不准，
				// 改成新会话全量重发（同一个号、换出口）。
				logf("[conv] 续接轮出口失败，改为新会话全量重发：%v", err)
				fresh = true
				prompt, _ = messagesToPrompt(messages, tools, toolChoice)
				if budget := rtCfg().MaxPromptBytes; budget > 0 && len(prompt) > budget {
					return "", nil, res, err
				}
				if a := accountByID(conv.accountID); conv.isLogin && a != nil && a.Status == "enabled" {
					retryAcct = a
				}
			}
			logf("[proxy] 多轮出口失败，换一个出口重试（%d/%d）：%v", exitRetries, maxProxyRetries, err)
			try--
			continue
		}
		// 新会话的号取不到 XSRF（convXSRF 里已记过失败）：排除它，换下一个号。
		var unusable *convAccountUnusableError
		if fresh && errors.As(err, &unusable) && unusable.AccountID > 0 {
			exclude[unusable.AccountID] = true
			continue
		}
		if fresh && retryDeniedOnAnotherAccount(res, err, mc, exclude) {
			continue
		}
		if !fresh {
			// 续接会话绑死在原号上：1061 只记冷却，客户端重试时当新会话挑别的号。
			var gde *GenerationDeniedError
			if errors.As(err, &gde) && gde.AccountID > 0 {
				markGenerationDenied(gde.AccountID, mc)
			}
		}
		if !retryOnAnotherAccount(res, err, mc, exclude) || !fresh {
			break
		}
	}
	if err != nil {
		// The old head was consumed before generation; an ambiguous failure must
		// not restore it because the upstream may already have advanced.
		return "", nil, res, err
	}
	text := extractResponseText(res.Raw)
	var toolCalls []ToolCall
	var dropped string
	if len(tools) > 0 {
		text, toolCalls, dropped = parseToolCallsDiag(text)
	}
	// 文本模型被上游切去生图 / 音乐（#105）：产物附在正文后面，续接历史也按这份正文记。
	if len(res.Artifacts) > 0 {
		text = appendArtifactMarkdown(text, res.Artifacts)
	}
	if text == "" && len(toolCalls) == 0 && dropped != "" {
		return "", nil, res, fmt.Errorf("upstream reply had only an unparseable tool_call block (%s; raw %d bytes)", dropped, len(res.Raw))
	}
	if text == "" && len(toolCalls) == 0 {
		return "", nil, res, fmt.Errorf("upstream returned no content frame (raw %d bytes)", len(res.Raw))
	}
	// Save the exact logical assistant turn, including tool calls. Only the new
	// head is published; tool-only replies must remain distinguishable.
	keys := convPrefixKeys(conversationMessagesWithReply(messages, text, toolCalls), scope, opt.normalizeToolIDs)
	if len(keys) > 0 {
		convPut(keys[len(keys)-1], conv)
	}
	return text, toolCalls, res, nil
}

// convNothingEmitted：这一轮还没往客户端吐过任何内容（正文和思考链都算），可以安全重来。
func convNothingEmitted(res *StreamResult) bool {
	return res == nil || (res.Emitted == "" && res.EmittedReasoning == "")
}

// runConversationTurn is the upstream seam used by continuation regression tests.
var runConversationTurn = streamGenerateConv

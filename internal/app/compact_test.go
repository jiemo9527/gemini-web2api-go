package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func withCompactConfig(t *testing.T, base, model, fallback string) {
	t.Helper()
	old := cfg
	cfg.CompressBaseURL, cfg.CompressAPIKey, cfg.CompressModel, cfg.CompressFallbackModels = base, "k", model, fallback
	t.Cleanup(func() { cfg = old })
	compactMu.Lock()
	compactCache = map[string]compactEntry{}
	compactMu.Unlock()
}

func stubSummarize(t *testing.T, f func(prev, transcript string, s compactSettings) (string, error)) {
	t.Helper()
	old := summarizeFn
	summarizeFn = func(prev, transcript string, _ int, s compactSettings) (string, error) { return f(prev, transcript, s) }
	t.Cleanup(func() { summarizeFn = old })
}

func bigHistory(turns, size int) []map[string]interface{} {
	msgs := []map[string]interface{}{{"role": "system", "content": "SYSTEM-PROMPT-KEEP"}}
	for i := 0; i < turns; i++ {
		msgs = append(msgs,
			map[string]interface{}{"role": "user", "content": strings.Repeat("旧历史内容。", size/18) + " Q" + itoa(i)},
			map[string]interface{}{"role": "assistant", "content": strings.Repeat("回答。", size/9)})
	}
	return append(msgs, map[string]interface{}{"role": "user", "content": "LATEST-QUESTION"})
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestCompactUnderLimitUntouched(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "m", "")
	stubSummarize(t, func(_, _ string, _ compactSettings) (string, error) { t.Fatal("不该调压缩模型"); return "", nil })
	msgs := bigHistory(2, 1000)
	out := compactMessagesIfNeeded(msgs, nil, nil, false, 0)
	if len(out) != len(msgs) {
		t.Fatalf("没超上限不该动")
	}
}

func TestCompactDisabledWithoutConfig(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "", "", "")
	msgs := bigHistory(40, 2000)
	out := compactMessagesIfNeeded(msgs, nil, nil, false, 0)
	if len(out) != len(msgs) {
		t.Fatalf("没配压缩模型时应原样返回（保持旧行为：之后报 400）")
	}
}

func TestCompactSummarizesOldKeepsSystemAndLatest(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "m", "")
	var calls int32
	stubSummarize(t, func(prev, transcript string, _ compactSettings) (string, error) {
		atomic.AddInt32(&calls, 1)
		if strings.Contains(transcript, "LATEST-QUESTION") || strings.Contains(transcript, "SYSTEM-PROMPT-KEEP") {
			t.Errorf("系统提示和最新提问不该进摘要")
		}
		return "SUMMARY-OK", nil
	})
	msgs := bigHistory(40, 2000)
	tools := conversationTestTools()
	out := compactMessagesIfNeeded(msgs, tools, nil, false, 0)
	prompt := buildPrompt(out, tools, nil)
	if len(prompt) > 20000 {
		t.Fatalf("压缩后仍超上限：%d", len(prompt))
	}
	for _, want := range []string{"SYSTEM-PROMPT-KEEP", "SUMMARY-OK", "LATEST-QUESTION", "read_file", compactSummaryMarker} {
		if !strings.Contains(prompt, want) {
			t.Errorf("压缩后的 prompt 缺 %q", want)
		}
	}
	if calls != 1 {
		t.Fatalf("应调 1 次压缩模型，实际 %d", calls)
	}
	// 下一轮：同一历史 + 新一问一答，摘要应复用，不再调模型，前缀不变（多轮续接能命中）。
	next := append(append([]map[string]interface{}{}, msgs...),
		map[string]interface{}{"role": "assistant", "content": "ok"},
		map[string]interface{}{"role": "user", "content": "NEXT-QUESTION"})
	out2 := compactMessagesIfNeeded(next, tools, nil, false, 0)
	if calls != 1 {
		t.Fatalf("下一轮应复用摘要，实际又调了模型（%d 次）", calls)
	}
	k1 := convPrefixKeys(out, "s")
	k2 := convPrefixKeys(out2, "s")
	if k1[len(k1)-1] != k2[len(k1)-1] {
		t.Fatalf("复用摘要后历史前缀应保持稳定")
	}
}

func TestCompactToolResultNotSplitFromCall(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "m", "")
	stubSummarize(t, func(_, _ string, _ compactSettings) (string, error) { return "S", nil })
	msgs := []map[string]interface{}{{"role": "system", "content": "sys"}}
	for i := 0; i < 30; i++ {
		msgs = append(msgs,
			map[string]interface{}{"role": "user", "content": strings.Repeat("u", 500)},
			map[string]interface{}{"role": "assistant", "content": "", "tool_calls": []interface{}{conversationTestCall("c"+itoa(i), "read_file", `{}`)}},
			map[string]interface{}{"role": "tool", "tool_call_id": "c" + itoa(i), "content": strings.Repeat("r", 1500)})
	}
	msgs = append(msgs, map[string]interface{}{"role": "user", "content": "LATEST"})
	out := compactMessagesIfNeeded(msgs, nil, nil, false, 0)
	for i, m := range out {
		if getStr(m, "role") == "tool" && (i == 0 || out[i-1]["tool_calls"] == nil) && getStr(out[i-1], "role") != "tool" {
			t.Fatalf("第 %d 条 tool 结果和它的调用被拆开了", i)
		}
	}
}

func TestCompactFallbackModelUsed(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "gpt-6.1-terra", "gpt-6-luna")
	var used []string
	stubSummarize(t, func(_, _ string, s compactSettings) (string, error) {
		used = append(used, s.Models[0])
		if s.Models[0] == "gpt-6.1-terra" {
			return "", errors.New("HTTP 503")
		}
		return "FROM-LUNA", nil
	})
	out := compactMessagesIfNeeded(bigHistory(40, 2000), nil, nil, false, 0)
	if !strings.Contains(buildPrompt(out, nil, nil), "FROM-LUNA") {
		t.Fatalf("主模型失败应用备选，用了 %v", used)
	}
	if strings.Join(used, ",") != "gpt-6.1-terra,gpt-6-luna" {
		t.Fatalf("应先主后备，实际 %v", used)
	}
}

func TestCompactAllModelsFailTrimsLocally(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "a", "b")
	stubSummarize(t, func(_, _ string, _ compactSettings) (string, error) { return "", errors.New("down") })
	out := compactMessagesIfNeeded(bigHistory(40, 2000), nil, nil, false, 0)
	p := buildPrompt(out, nil, nil)
	if len(p) > 20000 || !strings.Contains(p, "LATEST-QUESTION") || !strings.Contains(p, "SYSTEM-PROMPT-KEEP") {
		t.Fatalf("压缩模型全挂时应本地裁剪到上限内并保留系统提示和最新提问（%d 字节）", len(p))
	}
}

func TestCompactHugeLatestMessageTrimmed(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "a", "")
	stubSummarize(t, func(_, _ string, _ compactSettings) (string, error) { return "S", nil })
	msgs := []map[string]interface{}{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "hello"},
		{"role": "user", "content": "HEAD-" + strings.Repeat("x", 60000) + "-TAIL"},
	}
	out := compactMessagesIfNeeded(msgs, nil, nil, false, 0)
	p := buildPrompt(out, nil, nil)
	if len(p) > 20000 || !strings.Contains(p, "HEAD-") || !strings.Contains(p, "-TAIL") {
		t.Fatalf("单条超大消息应掐中间保头尾并放进上限（%d 字节）", len(p))
	}
}

func TestCompactLimitAboveBudgetForLoggedInSingleTurn(t *testing.T) {
	withBudget(t, 20000)
	withCompactConfig(t, "http://x/v1", "a", "")
	stubSummarize(t, func(_, _ string, _ compactSettings) (string, error) {
		t.Fatal("在附件可读范围内不该压缩")
		return "", nil
	})
	msgs := bigHistory(10, 2000) // > 20000 但 < limit
	out := compactMessagesIfNeeded(msgs, nil, nil, false, 150000)
	if len(out) != len(msgs) {
		t.Fatal("单轮登录态 prompt 在附件可读上限内，应交给附件路径而不是压缩")
	}
}

func TestCallSummarizerHTTP(t *testing.T) {
	var gotModel, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":" summary text "}}]}`))
	}))
	defer srv.Close()
	out, err := callSummarizer("", "conversation", 1000, compactSettings{BaseURL: srv.URL, APIKey: "sk", Models: []string{"gpt-6.1-terra"}, Timeout: 5e9})
	if err != nil || out != "summary text" || gotModel != "gpt-6.1-terra" || gotAuth != "Bearer sk" {
		t.Fatalf("out=%q err=%v model=%q auth=%q", out, err, gotModel, gotAuth)
	}
}

func TestMiddleTrimValidUTF8(t *testing.T) {
	s := strings.Repeat("中文字符", 1000)
	out := middleTrim(s, 500)
	if len(out) > 500+80 || !strings.HasPrefix(out, "中") || !strings.Contains(out, "omitted") {
		t.Fatalf("middleTrim 结果异常（%d 字节）", len(out))
	}
	if !strings.HasSuffix(out, "符") {
		t.Fatalf("尾部应保留")
	}
}

// 多轮：新会话取 XSRF 时代理断开，应换出口重试成功，不把 502 抛给客户端。
func TestCallGeminiConvRetriesOnProxyError(t *testing.T) {
	resetConversationTestState(t)
	var proxies []int64
	stubConversationTestTurn(t, func(_ string, _ ModelConfig, st *convState) (*StreamResult, error) {
		n := int64(len(proxies) + 1)
		proxies = append(proxies, n)
		if len(proxies) == 1 {
			return &StreamResult{ProxyID: 7}, &ProxyError{Proxy: "http://1.2.3.4:5", Err: errors.New("unexpected EOF")}
		}
		if !st.avoidProxies[7] {
			t.Errorf("重试时应避开坏出口 7")
		}
		st.turn++
		return &StreamResult{Raw: conversationTestRaw(t, "ok")}, nil
	})
	text, _, _, err := callGeminiConv([]map[string]interface{}{{"role": "user", "content": "hi"}}, Models["gemini-3.5-flash-lite"], nil, nil, nil, nil)
	if err != nil || text != "ok" || len(proxies) != 2 {
		t.Fatalf("应换出口重试成功：text=%q err=%v 次数=%d", text, err, len(proxies))
	}
}

// 多轮：出口一直坏，最多换 maxProxyRetries 次，最后报真实的代理错误。
func TestCallGeminiConvProxyRetriesBounded(t *testing.T) {
	resetConversationTestState(t)
	calls := 0
	stubConversationTestTurn(t, func(_ string, _ ModelConfig, _ *convState) (*StreamResult, error) {
		calls++
		return &StreamResult{ProxyID: int64(calls)}, &ProxyError{Proxy: "http://1.2.3.4:5", Err: errors.New("unexpected EOF")}
	})
	_, _, _, err := callGeminiConv([]map[string]interface{}{{"role": "user", "content": "hi"}}, Models["gemini-3.5-flash-lite"], nil, nil, nil, nil)
	if !isProxyError(err) || calls != maxProxyRetries+1 {
		t.Fatalf("应重试 %d 次后报代理错误：calls=%d err=%v", maxProxyRetries, calls, err)
	}
}

// 已经往客户端吐过内容时不能重来。
func TestCallGeminiConvNoRetryAfterEmit(t *testing.T) {
	resetConversationTestState(t)
	calls := 0
	stubConversationTestTurn(t, func(_ string, _ ModelConfig, _ *convState) (*StreamResult, error) {
		calls++
		return &StreamResult{ProxyID: 1, Emitted: "partial"}, &ProxyError{Proxy: "http://1.2.3.4:5", Err: errors.New("unexpected EOF")}
	})
	_, _, _, err := callGeminiConv([]map[string]interface{}{{"role": "user", "content": "hi"}}, Models["gemini-3.5-flash-lite"], nil, nil, nil, nil)
	if err == nil || calls != 1 {
		t.Fatalf("吐过内容后不该重试：calls=%d", calls)
	}
}

// 续接轮出口断开：改成新会话全量重发。
func TestCallGeminiConvContinuationProxyErrorRestartsFresh(t *testing.T) {
	resetConversationTestState(t)
	var prompts []string
	var turns []int
	stubConversationTestTurn(t, func(p string, _ ModelConfig, st *convState) (*StreamResult, error) {
		prompts = append(prompts, p)
		turns = append(turns, st.turn)
		if len(prompts) == 2 {
			return &StreamResult{ProxyID: 3}, &ProxyError{Proxy: "http://1.2.3.4:5", Err: errors.New("EOF")}
		}
		st.turn++
		return &StreamResult{Raw: conversationTestRaw(t, "ok")}, nil
	})
	mc := Models["gemini-3.5-flash-lite"]
	first := []map[string]interface{}{{"role": "user", "content": "FIRST"}}
	if _, _, _, err := callGeminiConv(first, mc, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	second := append(append([]map[string]interface{}{}, first...),
		map[string]interface{}{"role": "assistant", "content": "ok"},
		map[string]interface{}{"role": "user", "content": "SECOND"})
	text, _, _, err := callGeminiConv(second, mc, nil, nil, nil, nil)
	if err != nil || text != "ok" || len(prompts) != 3 {
		t.Fatalf("续接失败后应全量重发成功：err=%v prompts=%d", err, len(prompts))
	}
	if turns[1] == 0 || turns[2] != 0 || !strings.Contains(prompts[2], "FIRST") || !strings.Contains(prompts[2], "SECOND") {
		t.Fatalf("第三次应是新会话全量：turns=%v last=%q", turns, prompts[2])
	}
}

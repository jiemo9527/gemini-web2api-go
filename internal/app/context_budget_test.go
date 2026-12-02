package app

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// 附件实测能读到的总量约 16 万字节（见 context_file.go），超过这个量的 prompt
// 转成附件后模型只看得到前半截——最新那问在末尾，等于没发。应当在上传前就
// 报 context_length_exceeded，让客户端压缩后重试，而不是上传一个读不全的文件。
func TestContextFileRejectsBeyondReadableLimit(t *testing.T) {
	withBudget(t, 128000)
	prompt := strings.Repeat("x", contextFileReadableBytes+1)
	_, _, used, err := prepareContextFile(prompt, "latest", 128000, "SAPISID=dummy", 0, "")
	if used {
		t.Fatal("超过附件可读上限仍然转成了附件")
	}
	ptl, ok := err.(*PromptTooLongError)
	if !ok {
		t.Fatalf("应返回 PromptTooLongError，实际 %T %v", err, err)
	}
	if ptl.Budget != contextFileReadableBytes || !ptl.HasCookie {
		t.Fatalf("错误应报告附件可读上限: %+v", ptl)
	}
}

func TestContextFileReadableLimitIsBelowMeasuredWall(t *testing.T) {
	// 实测 157,833 字节处 3/3 读得到、163,371 处 0/3：上限必须落在已证实可读的范围内。
	if contextFileReadableBytes <= 128000 || contextFileReadableBytes > 157833 {
		t.Fatalf("附件可读上限 %d 不在 (128000, 157833] 内", contextFileReadableBytes)
	}
}

// 工具定义用紧凑 JSON：agentic 客户端几十个工具，缩进能多出 20% 体积，
// 而模型读紧凑 JSON 没有区别。
func TestToolDefinitionsAreCompact(t *testing.T) {
	tools := []map[string]interface{}{{"type": "function", "function": map[string]interface{}{
		"name": "read_file", "description": "Read a file",
		"parameters": map[string]interface{}{"type": "object",
			"properties": map[string]interface{}{"path": map[string]interface{}{"type": "string"}}}}}}
	p := buildPrompt([]map[string]interface{}{{"role": "user", "content": "hi"}}, tools, nil)
	if !strings.Contains(p, `[{"name":"read_file","description":"Read a file","parameters":{"properties":{"path":{"type":"string"}},"type":"object"}}]`) {
		t.Fatalf("工具定义不是紧凑 JSON:\n%s", p)
	}
}

// 超过附件可读上限时在挑号、占出口之前就拒绝：不更新任何账号的 last_used，也不占用出口槽位。
func TestOverReadableLimitRejectedBeforeAccountSelection(t *testing.T) {
	withBudget(t, 128000)
	id := addTestAccount(t, "readable-limit")
	before := accountByID(id)
	prompt := strings.Repeat("y", contextFileReadableBytes+1)
	res, err := streamGenerateWithFiles(prompt, "latest", Models["gemini-3.6-flash"], nil, nil, nil)
	var ptl *PromptTooLongError
	if !errors.As(err, &ptl) {
		t.Fatalf("应返回 PromptTooLongError，实际 %T %v", err, err)
	}
	if res == nil || res.AccountID != 0 || res.ProxyID != 0 {
		t.Fatalf("超长拒绝不应归属到账号或出口: %+v", res)
	}
	after := accountByID(id)
	if after.LastUsedAt != before.LastUsedAt || after.FailCount != before.FailCount {
		t.Fatalf("超长拒绝动了账号状态: before=%+v after=%+v", before, after)
	}
	if errorStatus(err) != 400 {
		t.Fatalf("请求记录应记 400，实际 %d", errorStatus(err))
	}
}

// max_prompt_bytes=0 表示用户关掉了长度检查，可读上限也不该再拦。
func TestReadableLimitHonorsDisabledBudget(t *testing.T) {
	withBudget(t, 0)
	if promptOverReadableLimit(strings.Repeat("z", contextFileReadableBytes+1)) != nil {
		t.Fatal("max_prompt_bytes=0 时不应拦截")
	}
}

// 确定走匿名时没有附件路，超过 max_prompt_bytes 就在占出口前拒绝。
func TestAnonOverBudgetRejectedBeforeProxy(t *testing.T) {
	withBudget(t, 2000)
	rtMu.Lock()
	old := rtVal.AnonFirst
	rtVal.AnonFirst = true
	rtMu.Unlock()
	t.Cleanup(func() { rtMu.Lock(); rtVal.AnonFirst = old; rtMu.Unlock() })
	mc := Models["gemini-3.5-flash-lite"]
	if !anonFirstEligible(mc, false) {
		t.Skip("该模型需要登录态，不适用")
	}
	before := slotSnapshot(0)
	res, err := streamGenerateWithFiles(strings.Repeat("a", 3000), "latest", mc, nil, nil, nil)
	var ptl *PromptTooLongError
	if !errors.As(err, &ptl) || ptl.HasCookie {
		t.Fatalf("匿名超长应返回无 cookie 的 PromptTooLongError，实际 %T %v", err, err)
	}
	if res.ProxyID != 0 || slotSnapshot(0) != before {
		t.Fatal("匿名超长拒绝不应占用出口")
	}
}

// 多轮没有附件路，错误提示不能让用户去导 cookie。
func TestConversationOversizedHintIsShorten(t *testing.T) {
	resetConversationTestState(t)
	withBudget(t, 2000)
	msgs := []map[string]interface{}{{"role": "user", "content": strings.Repeat("长", 1000)}}
	_, _, _, err := callGeminiConv(msgs, Models["gemini-3.5-flash-lite"], nil, nil, nil, nil)
	if err == nil || strings.Contains(err.Error(), "Cookie pool") || !strings.Contains(err.Error(), "Shorten") {
		t.Fatalf("多轮超长提示应为压缩内容: %v", err)
	}
}

func TestErrorStatus(t *testing.T) {
	if got := classifyError((&PromptTooLongError{Bytes: 2, Budget: 1, HasCookie: true}).Error()); got != "bad_request" {
		t.Errorf("超长请求在面板里应归为 bad_request，实际 %q", got)
	}
	cases := map[int]error{
		400: &PromptTooLongError{Bytes: 2, Budget: 1},
		429: &ModelDowngradedError{},
		502: errors.New("upstream"),
	}
	for want, err := range cases {
		if got := errorStatus(err); got != want {
			t.Errorf("%T: got %d want %d", err, got, want)
		}
	}
}

// 多轮首轮全量内联，超过单请求上限必须本地拒绝，不能交给上游截断。
func TestConversationFreshTurnRejectsOversizedPrompt(t *testing.T) {
	resetConversationTestState(t)
	withBudget(t, 2000)
	stubConversationTestTurn(t, func(string, ModelConfig, *convState) (*StreamResult, error) {
		t.Fatal("超长首轮不应发到上游")
		return nil, nil
	})
	msgs := []map[string]interface{}{{"role": "user", "content": strings.Repeat("长", 1000)}}
	_, _, _, err := callGeminiConv(msgs, Models["gemini-3.5-flash-lite"], nil, nil, nil, nil)
	var ptl *PromptTooLongError
	if !errors.As(err, &ptl) {
		t.Fatalf("应返回 PromptTooLongError，实际 %T %v", err, err)
	}
}

// 续接增量超限：本地拒绝，并把会话放回原键，压缩后的重试仍能续接。
func TestConversationContinuationOversizedKeepsState(t *testing.T) {
	resetConversationTestState(t)
	withBudget(t, 2000)
	mc := Models["gemini-3.5-flash-lite"]
	first := []map[string]interface{}{{"role": "user", "content": "q1"}}
	calls := 0
	stubConversationTestTurn(t, func(_ string, _ ModelConfig, st *convState) (*StreamResult, error) {
		calls++
		st.cid = "kept"
		st.turn++
		return &StreamResult{Raw: conversationTestRaw(t, "a1")}, nil
	})
	if _, _, _, err := callGeminiConv(first, mc, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	history := append(append([]map[string]interface{}{}, first...), map[string]interface{}{"role": "assistant", "content": "a1"})
	big := append(append([]map[string]interface{}{}, history...), map[string]interface{}{"role": "user", "content": strings.Repeat("长", 1000)})
	_, _, _, err := callGeminiConv(big, mc, nil, nil, nil, nil)
	var ptl *PromptTooLongError
	if !errors.As(err, &ptl) || calls != 1 {
		t.Fatalf("超长续接应本地拒绝: err=%v calls=%d", err, calls)
	}
	small := append(append([]map[string]interface{}{}, history...), map[string]interface{}{"role": "user", "content": "q2"})
	var gotTurn int
	stubConversationTestTurn(t, func(_ string, _ ModelConfig, st *convState) (*StreamResult, error) {
		gotTurn = st.turn
		st.turn++
		return &StreamResult{Raw: conversationTestRaw(t, "a2")}, nil
	})
	if _, _, _, err := callGeminiConv(small, mc, nil, nil, nil, nil); err != nil || gotTurn != 1 {
		t.Fatalf("压缩后应续接原会话（turn=1），实际 turn=%d err=%v", gotTurn, err)
	}
}

// /v1/models 报告上下文长度，OpenAI 兼容客户端据此提前压缩，
// 而不是一路把几十万字节的历史发过来。
func TestModelsReportContextLength(t *testing.T) {
	w := httptest.NewRecorder()
	handleModels(w, httptest.NewRequest("GET", "/v1/models", nil))
	var out struct {
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Data) == 0 {
		t.Fatalf("models: %v %s", err, w.Body)
	}
	for _, m := range out.Data {
		if m["context_length"] != float64(modelContextTokens) {
			t.Fatalf("%v 未报告 context_length=%d: %v", m["id"], modelContextTokens, m)
		}
	}
}

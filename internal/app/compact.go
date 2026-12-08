package app

// 超长对话的网关侧压缩。
//
// 网页端单请求约 13 万 UTF-8 字节封顶（max_prompt_bytes），以前超了只能回 400
// context_length_exceeded，让客户端自己压缩。可很多客户端压缩不及时（阈值按 token
// 估、压缩模型也走这条线路时同样被 400），结果就是一串 400。
//
// 这里在拼 prompt 之前先看总字节：超了就把较早的历史交给一个外部 OpenAI 兼容模型
// （如 CPA 的 gpt-6-luna，上下文远大于网页端）总结成一段摘要，保留系统提示、工具定义
// 和最近的若干轮原文，再交给原来的流程。
//
// 摘要按「历史前缀」缓存：客户端下一轮照常发全量历史时，只要「系统提示 + 摘要 + 摘要
// 之后的原文」还放得下就直接复用同一份摘要，不再调压缩模型；这样压缩后的历史前缀稳定，
// multi_turn 续接也能命中。放不下了才把旧摘要和新增的那段再总结一次（滚动摘要）。
//
// 没配压缩模型时行为不变（超了照旧 400 / 转附件）。压缩模型调用失败时退回到本地
// 裁剪：丢最早的历史、留一句说明，日志里会记一笔——这是有损的，但比整轮报错强。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// compactTargetRatio：压缩后的 prompt 目标是上限的 60%，给后面几轮留增长空间，
	// 摘要能多复用几轮。
	compactTargetRatio = 0.6
	// compactChunkBytes：一次交给压缩模型的原文上限，再大就分段滚动总结。
	compactChunkBytes = 300000
	// compactCacheTTL / compactCacheMax：摘要缓存。
	compactCacheTTL = 3 * time.Hour
	compactCacheMax = 500
	// compactSummaryMarker 是摘要消息的开头，用来识别和展示。
	compactSummaryMarker = "[Summary of earlier conversation — compressed by the gateway because the full history exceeded the Gemini web request limit]"
)

type compactSettings struct {
	BaseURL, APIKey string
	// Models 按顺序尝试：第一个是主压缩模型，后面是备选（主模型报错/超时才用）。
	Models  []string
	Timeout time.Duration
}

// compactConfig 取压缩模型配置：config.json 的 compress_* 优先，其次环境变量
// COMPRESS_BASE_URL / COMPRESS_API_KEY / COMPRESS_MODEL / COMPRESS_FALLBACK_MODELS。
// compress_model 是主模型，compress_fallback_models 是逗号分隔的备选。
// base_url 和至少一个模型都有才启用。
func compactConfig() (compactSettings, bool) {
	pick := func(v, env string) string {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(os.Getenv(env))
	}
	s := compactSettings{
		BaseURL: strings.TrimRight(pick(cfg.CompressBaseURL, "COMPRESS_BASE_URL"), "/"),
		APIKey:  pick(cfg.CompressAPIKey, "COMPRESS_API_KEY"),
		Timeout: 180 * time.Second,
	}
	seen := map[string]bool{}
	for _, m := range append([]string{pick(cfg.CompressModel, "COMPRESS_MODEL")},
		strings.Split(pick(cfg.CompressFallbackModels, "COMPRESS_FALLBACK_MODELS"), ",")...) {
		if m = strings.TrimSpace(m); m != "" && !seen[m] {
			seen[m] = true
			s.Models = append(s.Models, m)
		}
	}
	if cfg.CompressTimeoutSec > 0 {
		s.Timeout = time.Duration(cfg.CompressTimeoutSec) * time.Second
	}
	return s, s.BaseURL != "" && len(s.Models) > 0
}

// summarizeFn 是调压缩模型的接缝，测试里替换。参数里带的是单个模型。
var summarizeFn = callSummarizer

// summarizeWithFallback 按 s.Models 顺序试，第一个成功的为准。
func summarizeWithFallback(prev, transcript string, maxBytes int, s compactSettings) (string, error) {
	var errs []string
	for i, m := range s.Models {
		one := s
		one.Models = []string{m}
		out, err := summarizeFn(prev, transcript, maxBytes, one)
		if err == nil {
			if i > 0 {
				logf("[compact] 主压缩模型失败，备选 %s 成功", m)
			}
			return out, nil
		}
		logf("[compact] 压缩模型 %s 失败：%v", m, err)
		errs = append(errs, m+": "+err.Error())
	}
	return "", errors.New(strings.Join(errs, "; "))
}

type compactEntry struct {
	summary string
	updated time.Time
}

var (
	compactMu    sync.Mutex
	compactCache = map[string]compactEntry{}
	// compactLocks：同一段历史并发进来时只总结一次。
	compactLocks sync.Map
)

// compactMessagesIfNeeded 在拼出的 prompt 超过 limit 字节时压缩历史，压到
// max_prompt_bytes 以内。limit 由调用方定：单轮登录态有附件兜底，取附件可读上限；
// 多轮首轮和匿名没有附件，取 max_prompt_bytes。没超、没开限制、带图片/文件、没配
// 压缩模型或者压不下去时原样返回。
func compactMessagesIfNeeded(messages []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}, hasImages bool, limit int) []map[string]interface{} {
	budget := rtCfg().MaxPromptBytes
	if budget <= 0 || hasImages || len(messages) == 0 {
		return messages
	}
	if limit <= 0 || limit < budget {
		limit = budget
	}
	full := buildPrompt(messages, tools, toolChoice)
	if len(full) <= limit {
		return messages
	}
	settings, enabled := compactConfig()
	if !enabled {
		return messages
	}
	target := int(float64(budget) * compactTargetRatio)
	out, note, err := compactMessages(messages, tools, toolChoice, budget, target, settings)
	if err != nil {
		logf("[compact] prompt %d 字节超过 %d，压缩失败，按原样继续：%v", len(full), budget, err)
		return messages
	}
	after := buildPrompt(out, tools, toolChoice)
	logf("[compact] prompt %d → %d 字节（上限 %d）：%s", len(full), len(after), budget, note)
	return out
}

// compactMessages 是压缩主流程。
//
// 拆成三段：开头的 system/developer 消息原样保留（head），中间要总结的历史（middle），
// 末尾原样保留的最近几轮（tail）。切点只落在 user 或 assistant 消息之前，保证
// assistant 的 tool_calls 和它后面的 tool 结果不被拆开。
func compactMessages(messages []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}, budget, target int, settings compactSettings) ([]map[string]interface{}, string, error) {
	msgs := normalizeConversationMessages(messages)
	headN := 0
	for headN < len(msgs) {
		role := getStr(msgs[headN], "role")
		if role != "system" && role != "developer" {
			break
		}
		headN++
	}
	head := msgs[:headN]
	body := msgs[headN:]
	if len(body) < 2 {
		return trimOversized(msgs, tools, toolChoice, budget, target), "历史太短无法总结，裁剪了超大消息", nil
	}
	scope := compactScope(head, tools)
	keys := convPrefixKeys(body, scope)

	sizeWith := func(summary string, cut int) int {
		return len(buildPrompt(assembleCompacted(head, summary, body[cut:]), tools, toolChoice))
	}

	// 1. 能复用的缓存摘要：覆盖 body[:k]，且「摘要 + body[k:]」放得下上限。
	if k, summary := compactLookup(keys); k > 0 && sizeWith(summary, k) <= budget {
		return assembleCompacted(head, summary, body[k:]), fmt.Sprintf("复用摘要（覆盖前 %d 条）", k), nil
	}

	// 同一段历史只让一个请求去总结，其余等它的结果。
	lockKey := scope
	if len(keys) > 0 {
		lockKey = keys[0]
	}
	lk, _ := compactLocks.LoadOrStore(lockKey, &sync.Mutex{})
	mu := lk.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if k, summary := compactLookup(keys); k > 0 && sizeWith(summary, k) <= budget {
		return assembleCompacted(head, summary, body[k:]), fmt.Sprintf("复用摘要（覆盖前 %d 条）", k), nil
	}

	// 2. 选切点：从后往前找，让保留的原文 + 预留的摘要位不超过 target。
	summaryReserve := target / 5
	cut := chooseCut(head, body, tools, toolChoice, target-summaryReserve)
	if cut <= 0 {
		// 最近一轮本身就太大：至少总结到最后一条 user 之前；还不够就裁剪超大消息。
		cut = lastCutBefore(body, len(body))
	}
	if cut <= 0 {
		return trimOversized(msgs, tools, toolChoice, budget, target), "最近一轮本身超长，裁剪了超大消息", nil
	}

	// 3. 滚动总结：已有覆盖 body[:k] 的旧摘要就只总结 body[k:cut]。
	prevK, prevSummary := compactLookup(keys[:cut])
	toSummarize := body[prevK:cut]
	summary, err := rollingSummarize(prevSummary, toSummarize, summaryReserve, settings)
	if err != nil {
		trimmed := trimOldest(head, body, tools, toolChoice, budget, target)
		return trimmed, "压缩模型失败，退回本地裁剪（丢弃了最早的历史）: " + err.Error(), nil
	}
	compactStore(keys[cut-1], summary)
	out := assembleCompacted(head, summary, body[cut:])
	if len(buildPrompt(out, tools, toolChoice)) > budget {
		out = trimOversized(out, tools, toolChoice, budget, target)
	}
	return out, fmt.Sprintf("总结了 %d 条历史（摘要 %d 字节），保留最近 %d 条原文", cut, len(summary), len(body)-cut), nil
}

// assembleCompacted 拼出压缩后的消息：head + 摘要（一条 user 消息）+ 保留的原文。
func assembleCompacted(head []map[string]interface{}, summary string, tail []map[string]interface{}) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(head)+len(tail)+1)
	out = append(out, head...)
	if summary != "" {
		out = append(out, map[string]interface{}{"role": "user", "content": compactSummaryMarker + "\n" + summary})
	}
	return append(out, tail...)
}

// isCutPoint：切在 i 之前是否合法——i 处必须是 user 或 assistant，不能把 tool 结果和
// 它的调用拆开。
func isCutPoint(body []map[string]interface{}, i int) bool {
	if i <= 0 || i >= len(body) {
		return false
	}
	role := getStr(body[i], "role")
	return role == "user" || role == "assistant"
}

// chooseCut 返回最小的切点 i，使 head + 预留摘要 + body[i:] 不超过 limit；优先切在
// user 消息之前。找不到返回 0。
func chooseCut(head, body []map[string]interface{}, tools []map[string]interface{}, toolChoice interface{}, limit int) int {
	best := 0
	for i := len(body) - 1; i >= 1; i-- {
		if !isCutPoint(body, i) {
			continue
		}
		if len(buildPrompt(assembleCompacted(head, "", body[i:]), tools, toolChoice)) > limit {
			break
		}
		best = i
	}
	if best == 0 {
		return 0
	}
	// 往后挪到最近的 user 边界（如果有的话），让保留的原文从一个完整的用户回合开始。
	for i := best; i < len(body); i++ {
		if getStr(body[i], "role") == "user" {
			return i
		}
	}
	return best
}

// lastCutBefore 返回 end 之前最后一个合法切点，优先 user。
func lastCutBefore(body []map[string]interface{}, end int) int {
	for i := end - 1; i >= 1; i-- {
		if getStr(body[i], "role") == "user" {
			return i
		}
	}
	for i := end - 1; i >= 1; i-- {
		if isCutPoint(body, i) {
			return i
		}
	}
	return 0
}

// rollingSummarize 把 prev 摘要和 msgs 总结成新摘要；原文太长时分段滚动。
func rollingSummarize(prev string, msgs []map[string]interface{}, maxBytes int, s compactSettings) (string, error) {
	summary := prev
	var chunk []map[string]interface{}
	size := 0
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		text := buildPrompt(chunk, nil, nil)
		if len(text) > compactChunkBytes {
			text = middleTrim(text, compactChunkBytes)
		}
		next, err := summarizeWithFallback(summary, text, maxBytes, s)
		if err != nil {
			return err
		}
		summary = next
		chunk, size = nil, 0
		return nil
	}
	for _, m := range msgs {
		n := len(contentToString(m["content"])) + 64
		if size > 0 && size+n > compactChunkBytes {
			if err := flush(); err != nil {
				return "", err
			}
		}
		chunk = append(chunk, m)
		size += n
	}
	if err := flush(); err != nil {
		return "", err
	}
	if strings.TrimSpace(summary) == "" {
		return "", errors.New("压缩模型返回了空摘要")
	}
	if len(summary) > maxBytes*2 {
		summary = middleTrim(summary, maxBytes*2)
	}
	return summary, nil
}

const compactInstruction = `You compress the earlier part of a conversation between a user and an AI agent so the agent can continue the work without the original messages.

Write a faithful, dense summary in the same language the conversation mainly uses. Preserve:
- the user's goals, explicit requirements, preferences and corrections;
- decisions made and their reasons;
- concrete facts needed later: file paths, commands, function/variable names, URLs, versions, IDs, numbers, error messages, configuration values;
- what has been done (including tool calls and their key results) and what is still pending or in progress;
- open questions and anything the agent promised to do.
Do not invent anything. Omit chit-chat and redundant tool output. Do not address the user; output only the summary.`

// callSummarizer 调 OpenAI 兼容的 /chat/completions 做总结。直连，不走代理池
// （压缩模型一般在内网，比如 CPA）。
func callSummarizer(prev, transcript string, maxBytes int, s compactSettings) (string, error) {
	var user strings.Builder
	if prev != "" {
		user.WriteString("Existing summary of even earlier conversation (merge it into your output):\n<summary>\n")
		user.WriteString(prev)
		user.WriteString("\n</summary>\n\n")
	}
	user.WriteString("Conversation to summarize:\n<conversation>\n")
	user.WriteString(transcript)
	user.WriteString("\n</conversation>\n\n")
	fmt.Fprintf(&user, "Write the merged summary now, at most about %d characters.", maxBytes/2)

	reqBody, _ := json.Marshal(map[string]interface{}{
		"model": s.Models[0],
		"messages": []map[string]string{
			{"role": "system", "content": compactInstruction},
			{"role": "user", "content": user.String()},
		},
		"stream": false,
	})
	req, err := http.NewRequest("POST", s.BaseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	client := &http.Client{Timeout: s.Timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("调用压缩模型失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("压缩模型 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("压缩模型响应解析失败: %w", err)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("压缩模型返回了空内容")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// trimOldest 是压缩模型不可用时的兜底：从最早的历史开始丢，直到放进 target。
func trimOldest(head, body []map[string]interface{}, tools []map[string]interface{}, toolChoice interface{}, budget, target int) []map[string]interface{} {
	cut := chooseCut(head, body, tools, toolChoice, target)
	if cut <= 0 {
		cut = lastCutBefore(body, len(body))
	}
	if cut <= 0 {
		return trimOversized(append(append([]map[string]interface{}{}, head...), body...), tools, toolChoice, budget, target)
	}
	note := fmt.Sprintf("%s\n(The summarizer was unavailable: %d earlier messages were dropped by the gateway. Ask the user if you need details from them.)",
		compactSummaryMarker, cut)
	out := append(append([]map[string]interface{}{}, head...), map[string]interface{}{"role": "user", "content": note})
	out = append(out, body[cut:]...)
	if len(buildPrompt(out, tools, toolChoice)) > budget {
		out = trimOversized(out, tools, toolChoice, budget, target)
	}
	return out
}

// trimOversized 最后一道兜底：逐个截短最大的非 system 消息（保留头尾），直到放进上限。
// 最后一条消息（最新提问）最后才动。
func trimOversized(msgs []map[string]interface{}, tools []map[string]interface{}, toolChoice interface{}, budget, target int) []map[string]interface{} {
	out := make([]map[string]interface{}, len(msgs))
	for i, m := range msgs {
		c := map[string]interface{}{}
		for k, v := range m {
			c[k] = v
		}
		c["content"] = contentToString(m["content"])
		out[i] = c
	}
	for round := 0; round < 64; round++ {
		total := len(buildPrompt(out, tools, toolChoice))
		if total <= budget {
			return out
		}
		over := total - target
		idx, size := -1, 0
		for i, m := range out {
			role := getStr(m, "role")
			if role == "system" || role == "developer" {
				continue
			}
			n := len(getStr(m, "content"))
			if i == len(out)-1 {
				n /= 4 // 最新那条尽量不动
			}
			if n > size {
				idx, size = i, n
			}
		}
		if idx < 0 || size < 2048 {
			return out
		}
		content := getStr(out[idx], "content")
		keep := len(content) - over - 256
		if keep < len(content)/4 {
			keep = len(content) / 4
		}
		if keep < 1024 {
			keep = 1024
		}
		out[idx]["content"] = middleTrim(content, keep)
	}
	return out
}

// middleTrim 保留头尾、砍掉中间，结果不超过 n 字节且是合法 UTF-8。
func middleTrim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	marker := fmt.Sprintf("\n[... %d bytes omitted by the gateway ...]\n", len(s)-n)
	keep := n - len(marker)
	if keep < 64 {
		keep = 64
	}
	headN := keep / 3
	tailN := keep - headN
	h := s[:headN]
	for !utf8.ValidString(h) && len(h) > 0 {
		h = h[:len(h)-1]
	}
	t := s[len(s)-tailN:]
	for !utf8.ValidString(t) && len(t) > 0 {
		t = t[1:]
	}
	return h + marker + t
}

func compactScope(head []map[string]interface{}, tools []map[string]interface{}) string {
	h := sha256.New()
	h.Write([]byte("compact\n"))
	b, _ := json.Marshal(head)
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// compactLookup 找覆盖最长前缀的缓存摘要，返回覆盖的消息数和摘要。
func compactLookup(keys []string) (int, string) {
	compactMu.Lock()
	defer compactMu.Unlock()
	for i := len(keys) - 1; i >= 0; i-- {
		if e, ok := compactCache[keys[i]]; ok && time.Since(e.updated) <= compactCacheTTL {
			e.updated = time.Now()
			compactCache[keys[i]] = e
			return i + 1, e.summary
		}
	}
	return 0, ""
}

func compactStore(key, summary string) {
	compactMu.Lock()
	defer compactMu.Unlock()
	if len(compactCache) >= compactCacheMax {
		var oldestK string
		var oldest time.Time
		for k, e := range compactCache {
			if oldestK == "" || e.updated.Before(oldest) {
				oldestK, oldest = k, e.updated
			}
		}
		delete(compactCache, oldestK)
	}
	compactCache[key] = compactEntry{summary: summary, updated: time.Now()}
}

// compactLimitFor 是单轮路径（callGemini）触发压缩的字节数：登录态在 max_prompt_bytes
// 到附件可读上限之间会转附件、无损，所以只有超过附件可读上限才压；匿名没有附件，
// 超过 max_prompt_bytes 就压。
func compactLimitFor(mc ModelConfig, hasImages bool) int {
	budget := rtCfg().MaxPromptBytes
	if budget <= 0 {
		return 0
	}
	if hasCookie() && !anonFirstEligible(mc, hasImages) && contextFileReadableBytes > budget {
		return contextFileReadableBytes
	}
	return budget
}

// compactForRequest 是三个入口（chat / responses / gemini 原生）共用的压缩判断。
// 多轮路径首轮没有附件兜底，按 max_prompt_bytes 判；单轮路径按 compactLimitFor 判。
func compactForRequest(messages []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}, mc ModelConfig, hasImages bool) []map[string]interface{} {
	limit := compactLimitFor(mc, hasImages)
	if rtCfg().MultiTurn && !hasImages && mc.Tool == 0 {
		limit = rtCfg().MaxPromptBytes
	}
	if mc.Tool != 0 {
		return messages // 生图/生视频等媒体工具不动历史
	}
	return compactMessagesIfNeeded(messages, tools, toolChoice, hasImages, limit)
}

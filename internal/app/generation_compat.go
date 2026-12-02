package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const paidModelCompatibilityTool = 40

// GenerationDeniedError：上游对这个号回 BardErrorInfo 1061「Gemini isn't available for
// your account」，且一个内容帧都没有。实测（2026-12-02）只有 Workspace（Dasher）号在
// 4 Neon / 4 Carbon（Argon）上会这样：网关为了绕开 botguard 必须带 inner[49]=40，个人
// 付费号接受，Workspace 号整单拒绝；改回 49=0 又会被 botguard 换成拒答话术，所以没有
// 同号的补救办法。它是「这个号用不了这个模型」，不是 cookie 失效、出口故障或额度降级：
// 不记账号失败、不熔断出口，按（账号, 模型）冷却后换号。
type GenerationDeniedError struct {
	Requested string // ModelConfig.Upstream
	AccountID int64
	// RetryAfter：整池都在冷却时最早那个号解冻还要多久，0 = 不知道。
	RetryAfter time.Duration
	// Exhausted：换号时已经没有别的号可挑（不是某个号这次被拒）。
	Exhausted bool
}

func (e *GenerationDeniedError) Error() string {
	if e.Exhausted {
		return fmt.Sprintf("no cookie account can use %s: Google answers \"Gemini isn't available for your account\" (1061) "+
			"for the remaining accounts (Workspace accounts cannot use this model through the web API); "+
			"add a personal paid account or use gemini-4-hydrogen", e.Requested)
	}
	return fmt.Sprintf("account #%d cannot use %s: Google answered \"Gemini isn't available for your account\" (1061); "+
		"Workspace accounts cannot use this model through the web API", e.AccountID, e.Requested)
}

// Unwrap 让 errors.Is(err, errGenerationProfileDenied) 和既有分类继续成立。
func (e *GenerationDeniedError) Unwrap() error { return errGenerationProfileDenied }

var errGenerationProfileDenied = errors.New("upstream rejected the generation profile for this account (1061)")

// 1061 冷却比 strict_model 的额度冷却长得多：账号类型不会自己变。只放内存，
// 重启后每个号最多再被拒一次就重新记上。
const generationDeniedCooldown = 6 * time.Hour

var (
	deniedMu    sync.Mutex
	deniedUntil = map[downgradeKey]time.Time{}
)

// deniedKey 按上游真正的选择开关（mode）记：gemini-4-neon / -thinking / gemini-3.1-pro
// 都是 mode 3，gemini-4-carbon / -argon / -argon-thinking* 都是 mode 8。被拒一次，
// 同一 mode 的别名一起跳过，不用每个名字各撞一次 1061。
func deniedKey(accountID int64, mc ModelConfig) downgradeKey {
	return downgradeKey{accountID, fmt.Sprintf("mode:%d", mc.Mode)}
}

func markGenerationDenied(accountID int64, mc ModelConfig) {
	if accountID == 0 {
		return
	}
	deniedMu.Lock()
	deniedUntil[deniedKey(accountID, mc)] = time.Now().Add(generationDeniedCooldown)
	deniedMu.Unlock()
}

// deniedAccounts 返回已知用不了 mc 的号，以及最早那个解冻还要多久。顺手清掉过期项。
func deniedAccounts(mc ModelConfig) (map[int64]bool, time.Duration) {
	out := map[int64]bool{}
	var soonest time.Duration
	now := time.Now()
	want := deniedKey(0, mc).model
	deniedMu.Lock()
	defer deniedMu.Unlock()
	for k, until := range deniedUntil {
		left := until.Sub(now)
		if left <= 0 {
			delete(deniedUntil, k)
			continue
		}
		if k.model != want {
			continue
		}
		out[k.accountID] = true
		if soonest == 0 || left < soonest {
			soonest = left
		}
	}
	return out, soonest
}

// retryDeniedOnAnotherAccount：1061 时把号记冷却、排除，没吐过内容就换号重来。
func retryDeniedOnAnotherAccount(res *StreamResult, err error, mc ModelConfig, exclude map[int64]bool) bool {
	var gde *GenerationDeniedError
	if !errors.As(err, &gde) || gde.AccountID == 0 {
		return false
	}
	markGenerationDenied(gde.AccountID, mc)
	exclude[gde.AccountID] = true
	logf("[model] 账号 #%d 用不了 %s（上游 1061，Workspace 号不支持），%s 内不再给它派这个模型",
		gde.AccountID, mc.Upstream, generationDeniedCooldown)
	return res == nil || (res.Emitted == "" && res.EmittedReasoning == "")
}

func marshalGenerationPacket(inner []any) (string, error) {
	body, err := json.Marshal(inner)
	if err != nil {
		return "", err
	}
	packet, err := json.Marshal([]any{nil, string(body)})
	return string(packet), err
}

// An empty typed 1061 reply means this account cannot use the requested model.
// Ordinary footers (including 1096) and responses that already contain
// generated text are not treated as a denial.
func generationProfileDenied(raw string) bool {
	const bardError = "type.googleapis.com/assistant.boq.bard.application.BardErrorInfo"
	if !strings.Contains(raw, bardError) || hasContentFrame(raw) {
		return false
	}
	for line := range strings.SplitSeq(raw, "\n") {
		if !strings.Contains(line, bardError) {
			continue
		}
		var frames [][]json.RawMessage
		if json.Unmarshal([]byte(line), &frames) != nil {
			continue
		}
		for _, frame := range frames {
			if len(frame) <= 5 || string(frame[0]) != `"wrb.fr"` || string(frame[2]) != "null" {
				continue
			}
			var status []json.RawMessage
			if json.Unmarshal(frame[5], &status) != nil || len(status) < 3 || string(status[0]) != "7" {
				continue
			}
			var details [][]json.RawMessage
			if json.Unmarshal(status[2], &details) != nil {
				continue
			}
			for _, detail := range details {
				if len(detail) < 2 || string(detail[0]) != `"`+bardError+`"` {
					continue
				}
				var args []json.RawMessage
				if json.Unmarshal(detail[1], &args) == nil && len(args) > 0 && string(args[0]) == "1061" {
					return true
				}
			}
		}
	}
	return false
}

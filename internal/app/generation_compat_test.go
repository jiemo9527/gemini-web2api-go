package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const generationDenied1061 = `[["wrb.fr",null,null,null,null,[7,null,[["type.googleapis.com/assistant.boq.bard.application.BardErrorInfo",[1061,null,"Gemini isn't available for your account. (1061)"]]]]]]` + "\n"

func resetGenerationDenied(t *testing.T) {
	t.Helper()
	reset := func() { deniedMu.Lock(); deniedUntil = map[downgradeKey]time.Time{}; deniedMu.Unlock() }
	reset()
	t.Cleanup(reset)
}

func TestGenerationProfileDenialRequiresNoContent(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"exact error", generationDenied1061, true},
		{"ordinary footer", rejectedRaw, false},
		{"lookalike code", strings.ReplaceAll(generationDenied1061, "1061", "10610"), false},
		{"after an answer", okRaw + generationDenied1061, false},
		{"untyped", strings.ReplaceAll(generationDenied1061, "BardErrorInfo", "OtherError"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := generationProfileDenied(tc.body); got != tc.want {
				t.Fatalf("denial = %v, want %v", got, tc.want)
			}
		})
	}
}

// 1061 名单不看 strict_model：已知用不了的号一律不派；只剩它们时报 1061 而不是额度降级。
func TestPickAccountSkipsGenerationDenied(t *testing.T) {
	setStrictModel(t, false)
	resetGenerationDenied(t)
	ws := addTestAccount(t, "workspace")
	personal := addTestAccount(t, "personal")
	neon, hydrogen := Models["gemini-4-neon"], Models["gemini-4-hydrogen"]

	markGenerationDenied(ws, neon)
	for i := 0; i < 4; i++ {
		a, _, err := pickAccountForModel(neon, nil)
		if err != nil || a == nil || a.ID != personal {
			t.Fatalf("workspace is denied on Neon; want personal, got %v %v", a, err)
		}
	}
	if _, skip, _ := pickAccountForModel(hydrogen, nil); skip[ws] {
		t.Fatal("1061 is per model: workspace must stay available for Hydrogen")
	}
	// 同一 mode 的别名一起跳过（3.1-pro / neon-thinking 都是 mode 3）。
	for _, alias := range []string{"gemini-4-neon-thinking", "gemini-3.1-pro"} {
		if _, skip, _ := pickAccountForModel(Models[alias], nil); !skip[ws] {
			t.Fatalf("%s shares Neon's mode and must skip the denied account", alias)
		}
	}
	if _, skip, _ := pickAccountForModel(Models["gemini-4-carbon"], nil); skip[ws] {
		t.Fatal("Carbon is a different mode; Neon's denial must not hide it")
	}
	_, _, err := pickAccountForModel(neon, map[int64]bool{personal: true})
	var gde *GenerationDeniedError
	if !errors.As(err, &gde) || !gde.Exhausted || gde.RetryAfter < 5*time.Hour {
		t.Fatalf("only denied accounts left: want exhausted 1061 with retry-after, got %v", err)
	}
	if errorStatus(err) != 400 || classifyError(err.Error()) != "model_not_available" {
		t.Fatalf("status=%d kind=%s", errorStatus(err), classifyError(err.Error()))
	}
}

// fakeGenerate 装一个假上游：/app 给 XSRF，StreamGenerate 按 cookie 决定回 1061 还是正常 Neon。
func fakeGenerate(t *testing.T, deny func(cookie string) bool, calls *[]string) {
	t.Helper()
	key := fmt.Sprintf("http://127.0.0.1:1|%d", rtCfg().RequestTimeout)
	old, had := stdlibClientCache.Load(key)
	t.Cleanup(func() {
		if had {
			stdlibClientCache.Store(key, old)
		} else {
			stdlibClientCache.Delete(key)
		}
	})
	stdlibClientCache.Store(key, &http.Client{Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		raw := `<script>WIZ_global_data={"SNlM0e":"test-xsrf-token"}</script>`
		if strings.HasSuffix(r.URL.Path, "/StreamGenerate") {
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			var outer []json.RawMessage
			var data string
			var inner []any
			if json.Unmarshal([]byte(r.Form.Get("f.req")), &outer) != nil || len(outer) < 2 ||
				json.Unmarshal(outer[1], &data) != nil || json.Unmarshal([]byte(data), &inner) != nil {
				return nil, fmt.Errorf("invalid test request")
			}
			who := "personal"
			raw = strings.ReplaceAll(okRaw, "3.6 Flash", "4 Neon")
			if deny(r.Header.Get("Cookie")) {
				who, raw = "workspace", generationDenied1061
			}
			*calls = append(*calls, fmt.Sprintf("%s:%v", who, inner[49]))
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw))}, nil
	})})
}

// 端到端（假上游）：Workspace 号回 1061 → 不重发同号、不记 cookie/出口失败、换个人号出结果；
// 第二次请求直接跳过 Workspace 号。单轮和新会话两条路都要成立。
func TestGenerationDeniedSwitchesAccount(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%v", multi), func(t *testing.T) {
			resetGenerationDenied(t)
			_, proxy := withTwoProxies(t, true)
			ws := addTestAccount(t, "wsacct")
			personal := addTestAccount(t, "personalacct")
			bindAccountProxy(ws, proxy)
			bindAccountProxy(personal, proxy)
			rtMu.Lock()
			rtVal.RetryAttempts = 2
			rtMu.Unlock()
			var calls []string
			fakeGenerate(t, func(c string) bool { return strings.Contains(c, "SAPISID=wsacct") }, &calls)
			mc := Models["gemini-4-neon"]
			call := func(q string) (string, *StreamResult, error) {
				var frames []string
				onDelta := func(s string) { frames = append(frames, s) }
				if multi {
					msgs := []map[string]interface{}{{"role": "user", "content": q}}
					text, _, res, err := callGeminiConv(msgs, mc, nil, nil, onDelta, nil)
					return text, res, err
				}
				res, err := streamGenerate(q, q, mc, onDelta, nil)
				return strings.Join(frames, ""), res, err
			}

			// 让 Workspace 号先被挑到：个人号刚用过。
			touchAccountForTest(personal)
			text, res, err := call("first")
			if err != nil || res.AccountID != personal || text != "banana" {
				t.Fatalf("want personal answer after 1061, got text=%q res=%+v err=%v", text, res, err)
			}
			if got := strings.Join(calls, ","); got != "workspace:40,personal:40" {
				t.Fatalf("calls = %s; 1061 must switch accounts once, without a same-account replay", got)
			}
			if a := accountByID(ws); a == nil || a.FailCount != 0 || a.Status != "enabled" {
				t.Fatalf("1061 blamed the cookie: %+v", a)
			}
			if p := proxyByIDForTest(proxy); p.FailCount != 0 || p.LastError != "" {
				t.Fatalf("1061 blamed the proxy: fail=%d err=%q", p.FailCount, p.LastError)
			}

			calls = nil
			touchAccountForTest(personal)
			if _, res, err = call("second"); err != nil || res.AccountID != personal || strings.Join(calls, ",") != "personal:40" {
				t.Fatalf("second request must skip the denied account: calls=%v res=%+v err=%v", calls, res, err)
			}
			if _, skip, _ := pickAccountForModel(Models["gemini-4-hydrogen"], nil); skip[ws] {
				t.Fatal("workspace must stay available for Hydrogen")
			}
		})
	}
}

// 池里只有 Workspace 号：一次上游调用后报明确的 1061（400），不是 502 也不是额度降级。
func TestGenerationDeniedOnlyWorkspaceInPool(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%v", multi), func(t *testing.T) {
			resetGenerationDenied(t)
			_, proxy := withTwoProxies(t, true)
			ws := addTestAccount(t, "onlyws")
			bindAccountProxy(ws, proxy)
			rtMu.Lock()
			rtVal.RetryAttempts = 2
			rtMu.Unlock()
			var calls []string
			fakeGenerate(t, func(string) bool { return true }, &calls)
			mc := Models["gemini-4-neon"]
			var err error
			if multi {
				_, _, _, err = callGeminiConv([]map[string]interface{}{{"role": "user", "content": "x"}}, mc, nil, nil, func(string) {}, nil)
			} else {
				_, err = streamGenerate("x", "x", mc, func(string) {}, nil)
			}
			var gde *GenerationDeniedError
			if !errors.As(err, &gde) || !gde.Exhausted || len(calls) != 1 || errorStatus(err) != 400 {
				t.Fatalf("want one upstream call then exhausted 1061 (400), got calls=%v err=%v", calls, err)
			}
		})
	}
}

func touchAccountForTest(id int64) {
	_, _ = getDB().Exec(`UPDATE accounts SET last_used_at=? WHERE id=?`, time.Now().Unix()+3600, id)
}

func proxyByIDForTest(id int64) Proxy {
	for _, p := range listProxies() {
		if p.ID == id {
			return p
		}
	}
	return Proxy{}
}

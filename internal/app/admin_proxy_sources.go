package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// /admin/api/proxy-sources — GET 列表 / POST 新建
func handleAdminProxySources(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items := listProxySources()
		if items == nil {
			items = []ProxySource{}
		}
		writeJSON(w, 200, map[string]interface{}{"items": items})
	case http.MethodPost:
		s, ok := readProxySourceBody(w, r)
		if !ok {
			return
		}
		id, err := proxySourceCreate(s)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"id": id})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// /admin/api/proxy-sources/{id}[/{action}]
//
//	PATCH            改配置
//	DELETE           删除（连同它的自动代理）
//	POST toggle      启用/禁用
//	POST refresh     立即提取一批（同步返回结果）
//	POST rotate      清空它的自动代理并重新提取（手动「换一批 IP」）
//	POST test        只调一次提取 API 并解析，不入池（检查格式/余额/白名单）
func handleAdminProxySourceItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/proxy-sources/")
	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, 400, map[string]string{"error": "bad id"})
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}
	src := proxySourceByID(id)
	if src == nil {
		writeJSON(w, 404, map[string]string{"error": "提取源不存在"})
		return
	}

	switch r.Method {
	case http.MethodDelete:
		proxySourceMu.Lock()
		err := proxySourceDelete(id)
		proxySourceMu.Unlock()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case http.MethodPatch:
		s, ok := readProxySourceBody(w, r)
		if !ok {
			return
		}
		if err := proxySourceUpdate(id, s); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case http.MethodPost:
		switch action {
		case "toggle":
			on := !src.Enabled
			if err := proxySourceSetEnabled(id, on); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]bool{"enabled": on})
		case "refresh", "rotate":
			if !src.Enabled {
				writeJSON(w, 400, map[string]string{"error": "提取源已禁用"})
				return
			}
			proxySourceMu.Lock()
			removed := 0
			if action == "rotate" {
				for _, p := range listProxies() {
					if p.SourceID == id && proxyDelete(p.ID) == nil {
						removed++
					}
				}
				logf("[proxy] 提取源 #%d %s 手动换一批：移除 %d 个出口", id, src.Name, removed)
			}
			clearProxySourceBackoff(id)
			res, err := fetchProxyBatch(*src, src.MaxPool)
			proxySourceMu.Unlock()
			out := map[string]interface{}{"result": res, "removed": removed}
			if err != nil {
				out["error"] = err.Error()
			}
			writeJSON(w, 200, out)
		case "test":
			list, err := fetchProxyList(withBatchSize(src.APIURL, src.BatchSize), src.Scheme)
			if err != nil {
				writeJSON(w, 200, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			masked := make([]string, 0, len(list))
			for _, u := range list {
				masked = append(masked, maskProxyURL(u))
			}
			writeJSON(w, 200, map[string]interface{}{"ok": true, "proxies": masked})
		default:
			writeJSON(w, 400, map[string]string{"error": "unknown action"})
		}
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func readProxySourceBody(w http.ResponseWriter, r *http.Request) (ProxySource, bool) {
	var body struct {
		Name          string `json:"name"`
		APIURL        string `json:"api_url"`
		Scheme        string `json:"scheme"`
		BatchSize     int    `json:"batch_size"`
		FetchInterval int    `json:"fetch_interval_sec"`
		MaxPool       int    `json:"max_pool"`
		SoftTTL       *int   `json:"soft_ttl_sec"`
		HardTTL       *int   `json:"hard_ttl_sec"`
		ProbeInterval *int   `json:"probe_interval_sec"`
		IdlePool      *int   `json:"idle_pool"`
		IdleAfter     *int   `json:"idle_after_sec"`
		Verify        *bool  `json:"verify"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return ProxySource{}, false
	}
	s := ProxySource{
		Name: body.Name, APIURL: body.APIURL, Scheme: body.Scheme,
		BatchSize: body.BatchSize, FetchInterval: body.FetchInterval, MaxPool: body.MaxPool,
		SoftTTL: 240, HardTTL: 360, ProbeInterval: 30, IdlePool: 2, IdleAfter: 600, Verify: true,
	}
	if body.IdlePool != nil {
		s.IdlePool = *body.IdlePool
	}
	if body.IdleAfter != nil {
		s.IdleAfter = *body.IdleAfter
	}
	if body.SoftTTL != nil {
		s.SoftTTL = *body.SoftTTL
	}
	if body.HardTTL != nil {
		s.HardTTL = *body.HardTTL
	}
	if body.ProbeInterval != nil {
		s.ProbeInterval = *body.ProbeInterval
	}
	if body.Verify != nil {
		s.Verify = *body.Verify
	}
	return s, true
}

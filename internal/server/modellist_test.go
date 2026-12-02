package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 隐藏的模型：下游获取模型列表时不列（Gemini、Anthropic 格式都按规则过滤，完整模型名和 * 通配都行，不分大小写），
// 按名字查单个模型、调用照样能用；规则里有空格时 400；设置重启后从库加载；管理端拿到不受规则影响的对外模型。
func TestHiddenModels(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	geminiNames := func(srv *httptest.Server) []string {
		t.Helper()
		var list struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/v1beta/models", auth, ""), &list)
		var out []string
		for _, m := range list.Models {
			out = append(out, strings.TrimPrefix(m.Name, "models/"))
		}
		return out
	}
	has := func(names []string, id string) bool {
		for _, n := range names {
			if n == id {
				return true
			}
		}
		return false
	}
	if got := geminiNames(srv); !has(got, "gemini-3-pro") || !has(got, "gemini-3-flash-high") {
		t.Fatalf("默认应列出全部对外模型：%v", got)
	}

	put := func(hidden string) *http.Response {
		raw, _ := json.Marshal(modelListView{Hidden: hidden})
		return doReq(t, srv, http.MethodPut, "/api/admin/settings/model-list", nil, string(raw))
	}
	if resp := put("# 不列 Pro\nGemini-3-Pro\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存规则：%d %s", resp.StatusCode, readBody(resp))
	}
	if got := geminiNames(srv); has(got, "gemini-3-pro") || !has(got, "gemini-3-flash-high") {
		t.Fatalf("完整模型名（不分大小写）只隐藏这一个：%v", got)
	}
	anthropicAuth := map[string]string{"x-api-key": auth["x-goog-api-key"], "anthropic-version": "2023-06-01"}
	anthropicList := readBody(doReq(t, srv, http.MethodGet, "/v1/models", anthropicAuth, ""))
	if strings.Contains(anthropicList, `"gemini-3-pro"`) || !strings.Contains(anthropicList, "gemini-3-flash-high") {
		t.Fatalf("Anthropic 格式的列表也应按规则过滤：%s", anthropicList)
	}
	if resp := doReq(t, srv, http.MethodGet, "/v1beta/models/gemini-3-pro", auth, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型按名字查应照样返回，实际 %d", resp.StatusCode)
	}
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	if resp := doReq(t, srv, http.MethodPost, "/v1beta/models/gemini-3-pro:generateContent", auth, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型应照样能调用，实际 %d %s", resp.StatusCode, readBody(resp))
	}

	if resp := put("gemini-*"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存通配规则：%d", resp.StatusCode)
	}
	if got := geminiNames(srv); len(got) != 0 {
		t.Fatalf("gemini-* 应隐藏全部：%v", got)
	}
	var view struct {
		Settings modelListView     `json:"settings"`
		Models   []publicModelView `json:"models"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/model-list", nil, ""), &view)
	if view.Settings.Hidden != "gemini-*" || len(view.Models) != 2 {
		t.Fatalf("管理端应拿到规则和不受规则影响的对外模型：%+v", view)
	}
	if resp := put("claude opus"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("规则里有空格应返回 400，实际 %d", resp.StatusCode)
	}

	// 新服务（相当于重启）从库加载规则。
	other, err := NewService(context.Background(), svc.cfg, st, svc.enc)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	if !other.hidden.hides("gemini-3-flash-high") || other.hidden.hides("claude-opus-5-5") {
		t.Fatal("重启后应从库加载隐藏规则")
	}
}

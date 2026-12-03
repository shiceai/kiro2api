package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 隐藏的模型：下游获取模型列表时不列（完整模型名和 * 通配都行，不分大小写），按名字查单个模型、调用照样能用；
// 规则里有空格时 400；设置重启后从库加载；管理端拿到不受规则影响的对外模型。
func TestHiddenModels(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	names := func() []string {
		t.Helper()
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/v1/models", auth, ""), &list)
		var out []string
		for _, m := range list.Data {
			out = append(out, m.ID)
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
	if got := names(); !has(got, "claude-opus-5-5") || !has(got, "claude-haiku-4-5") {
		t.Fatalf("默认应列出全部模型（Claude 用官方写法）：%v", got)
	}

	put := func(hidden string) *http.Response {
		raw, _ := json.Marshal(modelListView{Hidden: hidden})
		return doReq(t, srv, http.MethodPut, "/api/admin/settings/model-list", nil, string(raw))
	}
	if resp := put("# 不列 Opus\nClaude-Opus-5.5\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存规则：%d %s", resp.StatusCode, readBody(resp))
	}
	if got := names(); has(got, "claude-opus-5-5") || !has(got, "claude-haiku-4-5") {
		t.Fatalf("完整模型名（Kiro 的写法、不分大小写）只隐藏这一个：%v", got)
	}
	if resp := put("claude-haiku-4-5"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存规则：%d", resp.StatusCode)
	}
	if got := names(); has(got, "claude-haiku-4-5") || !has(got, "claude-opus-5-5") {
		t.Fatalf("官方写法的规则也能隐藏：%v", got)
	}
	if resp := doReq(t, srv, http.MethodGet, "/v1/models/claude-haiku-4-5", auth, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型按名字查应照样返回，实际 %d", resp.StatusCode)
	}
	body := strings.Replace(messagesBody("hi"), "claude-sonnet-4.5", "claude-haiku-4-5", 1)
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型应照样能调用，实际 %d %s", resp.StatusCode, readBody(resp))
	}

	if resp := put("claude-*"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存通配规则：%d", resp.StatusCode)
	}
	if got := names(); len(got) != 0 {
		t.Fatalf("claude-* 应隐藏全部：%v", got)
	}
	var view struct {
		Settings modelListView     `json:"settings"`
		Models   []publicModelView `json:"models"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/model-list", nil, ""), &view)
	if view.Settings.Hidden != "claude-*" || len(view.Models) != 4 {
		t.Fatalf("管理端应拿到规则和不受规则影响的对外模型：%+v", view)
	}
	for _, m := range view.Models {
		if m.ID == "claude-opus-5-5" && m.UpstreamID != "claude-opus-5.5" {
			t.Fatalf("对外模型应带上 Kiro 的 ID：%+v", m)
		}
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
	if !other.hidden.hides("claude-haiku-4.5") || other.hidden.hides("grok-4.7") {
		t.Fatal("重启后应从库加载隐藏规则")
	}
}

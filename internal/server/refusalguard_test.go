package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shiceai/kiro2api/internal/config"
	"github.com/shiceai/kiro2api/internal/mockupstream"
	"github.com/shiceai/kiro2api/internal/relay"
)

// 拒答保护：同一对话拒答达到上限后，下一个请求返回 Anthropic 的 403 permission_error（带 Retry-After，说明里没有网关自动禁用渠道的关键词）；管理端能看到暂停的
// 调用方（带 Key 名称）并提前解除，解除后恢复。上限超出范围时保存失败。
func TestRefusalGuardAdmin(t *testing.T) {
	up := mockupstream.New()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, "ksk_refusal")
	key := createTestKey(t, srv, `{"name":"apibox"}`)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"refusal_account_limit":5}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("账号上限 5 应被拒绝：%d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"refusal_session_limit":3}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存设置失败：%d %s", resp.StatusCode, readBody(resp))
	}
	up.Script("ksk_refusal", mockupstream.Refusal, mockupstream.Refusal, mockupstream.Refusal)
	h := map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01", "X-End-User": "42", "X-Session-Id": "s1"}
	for i := range 3 {
		resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, messagesBody("hi "+string(rune('a'+i)))) // 内容不同，不算原样重发
		if body := readBody(resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"refusal"`) {
			t.Fatalf("第 %d 次应是拒答：%d %s", i+1, resp.StatusCode, body)
		}
	}
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, messagesBody("hi d"))
	if body := readBody(resp); resp.StatusCode != http.StatusForbidden || resp.Header.Get("Retry-After") == "" ||
		resp.Header.Get("x-should-retry") != "false" || !strings.Contains(body, `"permission_error"`) ||
		!strings.Contains(body, "Start a new conversation to continue") || strings.Contains(strings.ToLower(body), "permission denied") {
		t.Fatalf("应被暂停：%d %q %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("x-should-retry"), body)
	}

	var list struct {
		Enabled bool               `json:"enabled"`
		Paused  []refusalPauseView `json:"paused"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/refusal-guard", nil, ""), &list)
	if !list.Enabled || len(list.Paused) != 1 || list.Paused[0].Scope != relay.RefusalScopeSession || list.Paused[0].APIKeyName != "apibox" ||
		list.Paused[0].EndUser != "42" || list.Paused[0].Session != "s1" || list.Paused[0].Refusals != 3 {
		t.Fatalf("暂停列表：%+v", list)
	}
	var resumed struct {
		Resumed bool `json:"resumed"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/refusal-guard/"+list.Paused[0].ID+"/resume", nil, ""), &resumed)
	if !resumed.Resumed {
		t.Fatal("应已解除")
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, messagesBody("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("解除后应恢复：%d %s", resp.StatusCode, readBody(resp))
	}
}

// 通知里的调用方：下游用户像邮箱时打码，会话写明是对话，没有 Key 名称时写 ID。
func TestRefusalCallerLabel(t *testing.T) {
	cases := []struct {
		p    relay.RefusalPause
		key  string
		want string
	}{
		{relay.RefusalPause{Scope: relay.RefusalScopeUser, EndUser: "42", APIKeyID: 1}, "apibox", "下游用户 42（Key apibox）"},
		{relay.RefusalPause{Scope: relay.RefusalScopeUser, EndUser: "alice@example.com", APIKeyID: 1}, "", "下游用户 a***@example.com（Key #1）"},
		{relay.RefusalPause{Scope: relay.RefusalScopeSession, ClientIP: "10.0.0.1", APIKeyID: 2}, "k", "IP 10.0.0.1 的一个对话（Key k）"},
	}
	for _, c := range cases {
		if got := refusalCallerLabel(&c.p, c.key); got != c.want {
			t.Errorf("%+v：%q，应为 %q", c.p, got, c.want)
		}
	}
}

// 拒答保护的状态关停时存进数据目录、启动时读回：暂停中的对话重启后还在暂停。
func TestRefusalGuardPersist(t *testing.T) {
	up := mockupstream.New()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, "ksk_persist")
	key := createTestKey(t, srv, `{"name":"k"}`)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"refusal_session_limit":3}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存设置失败：%d %s", resp.StatusCode, readBody(resp))
	}
	up.Script("ksk_persist", mockupstream.Refusal, mockupstream.Refusal, mockupstream.Refusal)
	h := map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01", "X-End-User": "42", "X-Session-Id": "s1"}
	for i := range 3 {
		readBody(doReq(t, srv, http.MethodPost, "/v1/messages", h, messagesBody("hi "+string(rune('a'+i)))))
	}
	if len(svc.relay.RefusalPauses()) != 1 {
		t.Fatal("应暂停这个对话")
	}
	svc.saveRefusalGuard(context.Background())
	raw, err := os.ReadFile(filepath.Join(svc.cfg.DataDir, refusalGuardFile))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, refusalGuardFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	svc2, _ := newTestServiceWith(t, mockupstream.New(), func(c *config.Config) { c.DataDir = dir })
	if ps := svc2.relay.RefusalPauses(); len(ps) != 1 || ps[0].Scope != relay.RefusalScopeSession || ps[0].EndUser != "42" {
		t.Fatalf("重启后应读回暂停：%+v", ps)
	}
}

package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shiceai/kiro2api/internal/mockupstream"
	"github.com/shiceai/kiro2api/internal/store"
)

// webSearchBody 是 Claude Code 的 WebSearch 工具发的请求形态。
func webSearchBody(stream bool) string {
	s := "false"
	if stream {
		s = "true"
	}
	return `{"model":"claude-haiku-5-5","max_tokens":32000,"stream":` + s + `,
		"system":[{"type":"text","text":"You are an assistant for performing a web search tool use"}],
		"messages":[{"role":"user","content":"Perform a web search for the query: go latest version"}],
		"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["go.dev"],"max_uses":8}]}`
}

// recordGenerate 包一层模拟上游，记下非流式生成请求的信封。
func recordGenerate() (http.Handler, func() []map[string]any) {
	var mu sync.Mutex
	var envs []map[string]any
	mock := mockupstream.Handler()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":generateContent") {
			raw, _ := io.ReadAll(r.Body)
			var env map[string]any
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			envs = append(envs, env)
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		mock.ServeHTTP(w, r)
	})
	return h, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), envs...)
	}
}

func webSearchDetail(t *testing.T, l *store.UsageLog) store.UsageDetail {
	t.Helper()
	var d store.UsageDetail
	if err := json.Unmarshal(l.Detail, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// 单独的搜索请求交给目录里的搜索模型（mock 的 gemini-3-flash-high），结果转成服务端工具格式；用量的请求模型
// 仍是客户端的，详情里有搜索词。
func TestMessagesWebSearch(t *testing.T) {
	upstream, envelopes := recordGenerate()
	svc, st := newTestServiceWith(t, upstream)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, webSearchBody(false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var msg struct {
		Model   string           `json:"model"`
		Content []map[string]any `json:"content"`
		Usage   map[string]any   `json:"usage"`
	}
	decode(t, resp, &msg)
	if msg.Model != "claude-haiku-5-5" || len(msg.Content) != 4 {
		t.Fatalf("message = %+v", msg)
	}
	if msg.Content[0]["type"] != "server_tool_use" ||
		msg.Content[0]["input"].(map[string]any)["query"] != "searched: Perform a web search for the query: go latest version" {
		t.Fatalf("server_tool_use = %v", msg.Content[0])
	}
	if results := msg.Content[1]["content"].([]any); msg.Content[1]["type"] != "web_search_tool_result" || len(results) != 2 ||
		results[0].(map[string]any)["url"] != "https://example.com/a" {
		t.Fatalf("web_search_tool_result = %v", msg.Content[1])
	}
	if msg.Content[2]["text"] != "第一句有来源。" || len(msg.Content[2]["citations"].([]any)) != 2 ||
		msg.Content[3]["text"] != "第二句没有。" || msg.Content[3]["citations"] != nil {
		t.Fatalf("text = %v %v", msg.Content[2], msg.Content[3])
	}
	if su, _ := msg.Usage["server_tool_use"].(map[string]any); su["web_search_requests"] != float64(1) {
		t.Fatalf("usage = %v", msg.Usage)
	}

	envs := envelopes()
	if len(envs) != 1 {
		t.Fatalf("upstream requests = %d", len(envs))
	}
	env := envs[0]
	if env["requestType"] != "web_search" || env["model"] != "gemini-3-flash-high" {
		t.Fatalf("envelope = %v", env)
	}
	if got := mustMarshal(t, env["request"].(map[string]any)["tools"]); got != `[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}},"includedDomains":["go.dev"]}}]` {
		t.Fatalf("tools = %s", got)
	}

	l := waitUsage(t, st, 1)[0]
	d := webSearchDetail(t, l)
	if l.RequestModel != "claude-haiku-5-5" || l.ResolvedModel != "gemini-3-flash-high" || l.StatusCode != http.StatusOK || l.Stream ||
		d.FakeStream || d.WebSearch == nil || d.WebSearch.Query != "Perform a web search for the query: go latest version" {
		t.Fatalf("usage = %+v, detail = %s", l, l.Detail)
	}
}

// 客户端要流式时上游仍用非流式，结果按流式事件写出，用量按假流式记。
func TestMessagesWebSearchStream(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, webSearchBody(true))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), readBody(resp))
	}
	body := readBody(resp)
	for _, want := range []string{`"type":"server_tool_use"`, `"type":"web_search_tool_result"`, `"type":"citations_delta"`,
		`"server_tool_use":{"web_search_requests":1}`, "event: message_stop"} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream lacks %s:\n%s", want, body)
		}
	}
	l := waitUsage(t, st, 1)[0]
	if d := webSearchDetail(t, l); l.Stream || !d.FakeStream || d.WebSearch == nil {
		t.Fatalf("usage = %+v, detail = %s", l, l.Detail)
	}
}

// 关掉联网搜索后和以前一样：去掉搜索工具，按普通请求生成。
func TestMessagesWebSearchDisabled(t *testing.T) {
	upstream, envelopes := recordGenerate()
	svc, _ := newTestServiceWith(t, upstream)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/request-handling", nil, `{"web_search":false}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("save settings: status %d: %s", resp.StatusCode, readBody(resp))
	}

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, strings.Replace(webSearchBody(false), "claude-haiku-5-5", "gemini-3-flash-high", 1))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	body := readBody(resp)
	if !strings.Contains(body, "echo: ") || strings.Contains(body, "server_tool_use") {
		t.Fatalf("body = %s", body)
	}
	if envs := envelopes(); len(envs) != 1 || envs[0]["requestType"] != "agent" {
		t.Fatalf("envelopes = %v", envs)
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// 目录里没有搜索模型时返回 404（客户端不该重试），记一条带搜索词的用量。
func TestMessagesWebSearchNoModel(t *testing.T) {
	mock := mockupstream.Handler()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":fetchAvailableModels") {
			mock.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		mock.ServeHTTP(rec, r)
		var catalog map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &catalog)
		delete(catalog, "webSearchModelIds")
		writeJSON(w, http.StatusOK, catalog)
	})
	svc, st := newTestServiceWith(t, upstream)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, webSearchBody(false))
	if body := readBody(resp); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "web search is unavailable") ||
		!strings.Contains(body, "not_found_error") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	l := waitUsage(t, st, 1)[0]
	if d := webSearchDetail(t, l); l.StatusCode != http.StatusNotFound || d.Error == nil || d.Error.Kind != "model_not_found" || d.WebSearch == nil {
		t.Fatalf("usage = %+v, detail = %s", l, l.Detail)
	}
}

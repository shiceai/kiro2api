package antigravity

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// 目录的 webSearchModelIds 标成搜索模型，存库读回来还在。
func TestCatalogMarksWebSearchModel(t *testing.T) {
	var search []string
	for _, m := range UnmarshalModels(MarshalModels(parseCatalogFixture(t))) {
		if m.WebSearch {
			search = append(search, m.ID)
		}
	}
	if !reflect.DeepEqual(search, []string{"gemini-3.5-flash-lite"}) {
		t.Fatalf("web search models = %v", search)
	}
}

func TestBuildWebSearchEnvelope(t *testing.T) {
	body := WebSearchRequest("go latest version", []string{"go.dev"})
	raw, err := BuildWebSearchEnvelope(BuildParams{ProjectID: "proj", WireModel: "gemini-3.5-flash-lite", GeminiRequest: body,
		AccountID: 7, Caller: "key:1", Email: "a@gmail.com"})
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	// 和参考项目、实测的形态一致：没有 requestId 和会话字段。
	keys := slices.Sorted(maps.Keys(env))
	if want := "model project request requestType userAgent"; strings.Join(keys, " ") != want {
		t.Fatalf("envelope keys = %v", keys)
	}
	if env["requestType"] != "web_search" || env["model"] != "gemini-3.5-flash-lite" || env["project"] != "proj" || env["userAgent"] != "antigravity" {
		t.Fatalf("envelope = %v", env)
	}
	want := `{"contents":[{"parts":[{"text":"go latest version"}],"role":"user"}],"generationConfig":{"candidateCount":1},` +
		`"systemInstruction":{"parts":[{"text":"` + webSearchPrompt + `"}],"role":"user"},` +
		`"tools":[{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}},"includedDomains":["go.dev"]}}]}`
	if got, _ := json.Marshal(env["request"]); string(got) != want {
		t.Fatalf("request =\n%s\nwant\n%s", got, want)
	}

	// 非 Gmail 账号用 jetski 标识；不改传入的请求体（换号重试还要用）。
	raw, _ = BuildWebSearchEnvelope(BuildParams{ProjectID: "proj", WireModel: "m", GeminiRequest: body, Email: "a@corp.example"})
	if !strings.Contains(string(raw), `"userAgent":"jetski"`) || !strings.Contains(string(raw), `"metadata":{"ideType":"JETSKI"}`) {
		t.Fatalf("jetski envelope = %s", raw)
	}
	if _, ok := body["metadata"]; ok {
		t.Fatal("BuildWebSearchEnvelope modified the request body")
	}
	// 不限网站时不带 includedDomains。
	if got, _ := json.Marshal(WebSearchRequest("q", nil)["tools"]); strings.Contains(string(got), "includedDomains") {
		t.Fatalf("tools = %s", got)
	}
}

// 跳转链接发 HEAD、不跟随跳转，取 Location；失败的、不是跳转链接的不在结果里。
func TestResolveGroundingRedirects(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		switch r.URL.Path {
		case "/redirect/ok":
			http.Redirect(w, r, "https://go.dev/doc/devel/release", http.StatusFound)
		case "/redirect/relative":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := groundingRedirectPrefix
	groundingRedirectPrefix = srv.URL + "/redirect/"
	defer func() { groundingRedirectPrefix = old }()

	links := []string{srv.URL + "/redirect/ok", srv.URL + "/redirect/ok", srv.URL + "/redirect/missing",
		srv.URL + "/redirect/relative", "https://example.com/not-a-redirect"}
	got := NewClient(Options{}).ResolveGroundingRedirects(context.Background(), "", links)
	want := map[string]string{srv.URL + "/redirect/ok": "https://go.dev/doc/devel/release"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %v", got)
	}
	if len(methods) != 3 {
		t.Fatalf("requests = %v, want 3 (deduplicated, redirects only)", methods)
	}
	for _, m := range methods {
		if m != http.MethodHead {
			t.Fatalf("method = %s", m)
		}
	}
}

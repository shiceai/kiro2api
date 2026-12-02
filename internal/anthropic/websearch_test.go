package anthropic

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// claudeCodeSearch 是 Claude Code 的 WebSearch 工具发的请求形态。
const claudeCodeSearch = `{"model":"claude-haiku-5-5","max_tokens":32000,"stream":true,
	"system":[{"type":"text","text":"You are an assistant for performing a web search tool use"}],
	"messages":[{"role":"user","content":[{"type":"text","text":"Perform a web search for the query: go latest version"}]}],
	"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["go.dev"," "],"max_uses":8}]}`

func TestWebSearchDetection(t *testing.T) {
	req, err := ParseRequest([]byte(claudeCodeSearch), false)
	if err != nil {
		t.Fatal(err)
	}
	want := &WebSearch{Query: "Perform a web search for the query: go latest version", Domains: []string{"go.dev"}}
	if !reflect.DeepEqual(req.WebSearch, want) {
		t.Fatalf("WebSearch = %+v", req.WebSearch)
	}
	// count_tokens 不按搜索处理。
	if req, _ := ParseRequest([]byte(claudeCodeSearch), true); req.WebSearch != nil {
		t.Fatal("count_tokens request detected as web search")
	}

	base := `"model":"m","max_tokens":10,"messages":[{"role":"user","content":"q"}]`
	for name, c := range map[string]struct {
		body   string
		search bool
	}{
		"newer tool version":   {`{` + base + `,"tools":[{"type":"web_search_20260209","name":"web_search"}]}`, true},
		"tool_choice auto":     {`{` + base + `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"auto"}}`, true},
		"tool_choice named":    {`{` + base + `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"web_search"}}`, true},
		"tool_choice none":     {`{` + base + `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"none"}}`, false},
		"tool_choice other":    {`{` + base + `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"read"}}`, false},
		"with custom tool":     {`{` + base + `,"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"read","input_schema":{"type":"object"}}]}`, false},
		"no tools":             {`{` + base + `}`, false},
		"other server tool":    {`{` + base + `,"tools":[{"type":"web_fetch_20250910","name":"web_fetch"}]}`, false},
		"no user text":         {`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, false},
		"last user text wins":  {`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"old"},{"role":"assistant","content":"x"},{"role":"user","content":"q"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, true},
		"assistant last is ok": {`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"x"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, true},
	} {
		req, err := ParseRequest([]byte(c.body), false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (req.WebSearch != nil) != c.search {
			t.Errorf("%s: WebSearch = %+v, want search %v", name, req.WebSearch, c.search)
		}
		if req.WebSearch != nil && req.WebSearch.Query != "q" {
			t.Errorf("%s: query = %q", name, req.WebSearch.Query)
		}
	}
}

// searchFixture 是按 2026-11-29 实测裁出来的搜索结果：中文正文（引用位置按 UTF-8 字节计），第一句引用两个来源、
// 来源链接是跳转链接；另加一个第二个 part 里的引用（partIndex）和一个对不上位置、要按文字找的引用。
const searchFixture = `{"candidates":[{"content":{"role":"model","parts":[
	{"text":"Go 最新的稳定版本是 **Go 1.27.4**。可以从 go.dev 下载。","thoughtSignature":"sig"},
	{"text":"另见发布说明。"}]},
	"finishReason":"STOP",
	"groundingMetadata":{
		"webSearchQueries":["golang current stable version","Go language latest stable version"],
		"groundingChunks":[
			{"web":{"uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA","title":"go.dev"}},
			{"web":{"uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB","title":"current-version.com"}},
			{"web":{"uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA","title":"go.dev"}}],
		"groundingSupports":[
			{"segment":{"endIndex":44,"text":"Go 最新的稳定版本是 **Go 1.27.4**。"},"groundingChunkIndices":[0,1,2]},
			{"segment":{"startIndex":999,"endIndex":1005,"text":"可以从 go.dev 下载。"},"groundingChunkIndices":[0]},
			{"segment":{"partIndex":1,"endIndex":21,"text":"另见发布说明。"},"groundingChunkIndices":[1,9]}]}}],
	"usageMetadata":{"promptTokenCount":73,"candidatesTokenCount":69,"totalTokenCount":142},
	"modelVersion":"gemini-3.5-flash-lite"}`

func TestWebSearchResultJSON(t *testing.T) {
	res, err := ParseWebSearch([]byte(searchFixture), "claude-haiku-5-5", "go latest version")
	if err != nil {
		t.Fatal(err)
	}
	links := res.Links()
	if len(links) != 2 || !strings.HasSuffix(links[0], "/AAA") || !strings.HasSuffix(links[1], "/BBB") {
		t.Fatalf("links = %v", links)
	}
	res.Resolve(map[string]string{links[0]: "https://go.dev/doc/devel/release"}) // BBB 解析失败，保留跳转链接
	raw, err := res.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Model      string           `json:"model"`
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
		Usage      map[string]any   `json:"usage"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Model != "claude-haiku-5-5" || msg.StopReason != "end_turn" {
		t.Fatalf("message = %s", raw)
	}
	if got := mustJSON(t, msg.Usage); got != `{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":73,"output_tokens":69,"server_tool_use":{"web_search_requests":1}}` {
		t.Fatalf("usage = %s", got)
	}
	if len(msg.Content) != 5 {
		t.Fatalf("content = %s", mustJSON(t, msg.Content))
	}
	use, result := msg.Content[0], msg.Content[1]
	if use["type"] != "server_tool_use" || use["name"] != "web_search" || mustJSON(t, use["input"]) != `{"query":"golang current stable version"}` ||
		!strings.HasPrefix(use["id"].(string), "srvtoolu_01") {
		t.Fatalf("server_tool_use = %v", use)
	}
	if result["type"] != "web_search_tool_result" || result["tool_use_id"] != use["id"] {
		t.Fatalf("web_search_tool_result = %v", result)
	}
	wantResults := `[{"encrypted_content":"","page_age":null,"title":"go.dev","type":"web_search_result","url":"https://go.dev/doc/devel/release"},` +
		`{"encrypted_content":"","page_age":null,"title":"current-version.com","type":"web_search_result","url":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB"}]`
	if got := mustJSON(t, result["content"]); got != wantResults {
		t.Fatalf("results =\n%s\nwant\n%s", got, wantResults)
	}
	// 正文切成三段带引用的文本（按位置、按文字找到、第二个 part 里的），原文完整，来源去重。
	var text strings.Builder
	var cited []string
	for _, b := range msg.Content[2:] {
		if b["type"] != "text" {
			t.Fatalf("block = %v", b)
		}
		text.WriteString(b["text"].(string))
		var urls []string
		for _, c := range b["citations"].([]any) {
			cm := c.(map[string]any)
			if cm["type"] != "web_search_result_location" || cm["cited_text"] != b["text"] || cm["encrypted_index"] != "" {
				t.Fatalf("citation = %v", cm)
			}
			urls = append(urls, cm["title"].(string))
		}
		cited = append(cited, strings.Join(urls, "+"))
	}
	if got := text.String(); got != "Go 最新的稳定版本是 **Go 1.27.4**。可以从 go.dev 下载。另见发布说明。" {
		t.Fatalf("text = %q", got)
	}
	if want := []string{"go.dev+current-version.com", "go.dev", "current-version.com"}; !reflect.DeepEqual(cited, want) {
		t.Fatalf("citations = %v", cited)
	}
}

// 正文里没被引用的部分是不带引用的文本块；上游没报实际搜的词时用发出的搜索词；没有候选（被拦截）时只有工具块。
func TestWebSearchResultEdges(t *testing.T) {
	res, _ := ParseWebSearch([]byte(`{"candidates":[{"content":{"parts":[{"text":"前面。引用。后面。"}]},"finishReason":"STOP",
		"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.com/a"}}],
		"groundingSupports":[{"segment":{"startIndex":9,"endIndex":18,"text":"引用。"},"groundingChunkIndices":[0]}]}}]}`), "m", "q")
	raw, _ := res.JSON()
	var msg struct {
		Content []map[string]any `json:"content"`
	}
	_ = json.Unmarshal(raw, &msg)
	if got := mustJSON(t, msg.Content[0]["input"]); got != `{"query":"q"}` {
		t.Fatalf("input = %s", got)
	}
	if got := mustJSON(t, msg.Content[1]["content"]); got != `[{"encrypted_content":"","page_age":null,"title":"example.com","type":"web_search_result","url":"https://example.com/a"}]` {
		t.Fatalf("results = %s", got)
	}
	var parts []string
	for _, b := range msg.Content[2:] {
		parts = append(parts, b["text"].(string)+map[bool]string{true: "[c]"}[b["citations"] != nil])
	}
	if want := []string{"前面。", "引用。[c]", "后面。"}; !reflect.DeepEqual(parts, want) {
		t.Fatalf("text blocks = %v", parts)
	}

	res, _ = ParseWebSearch([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`), "m", "q")
	raw, _ = res.JSON()
	if !bytes.Contains(raw, []byte(`"stop_reason":"refusal"`)) || !bytes.Contains(raw, []byte(`"content":[]`)) {
		t.Fatalf("blocked = %s", raw)
	}
}

// 流式按 Messages 的事件顺序一次写出：工具块、结果块、带引用的文本（先 citations_delta 再 text_delta），用量带搜索次数。
func TestWebSearchResultStream(t *testing.T) {
	res, _ := ParseWebSearch([]byte(searchFixture), "claude-haiku-5-5", "q")
	var buf bytes.Buffer
	if err := res.Stream(&buf, nil); err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, line := range strings.Split(buf.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type         string         `json:"type"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        map[string]any `json:"delta"`
			Usage        map[string]any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		name := ev.Type
		switch {
		case ev.ContentBlock != nil:
			name += ":" + ev.ContentBlock["type"].(string)
		case ev.Type == "content_block_delta":
			name += ":" + ev.Delta["type"].(string)
		case ev.Type == "message_delta":
			if mustJSON(t, ev.Usage["server_tool_use"]) != `{"web_search_requests":1}` || ev.Delta["stop_reason"] != "end_turn" {
				t.Fatalf("message_delta = %s", data)
			}
		}
		events = append(events, name)
	}
	want := []string{"message_start",
		"content_block_start:server_tool_use", "content_block_delta:input_json_delta", "content_block_stop",
		"content_block_start:web_search_tool_result", "content_block_stop",
		// 第一段引用两个来源：两个 citations_delta。
		"content_block_start:text", "content_block_delta:citations_delta", "content_block_delta:citations_delta",
		"content_block_delta:text_delta", "content_block_stop",
		"content_block_start:text", "content_block_delta:citations_delta", "content_block_delta:text_delta", "content_block_stop",
		"content_block_start:text", "content_block_delta:citations_delta", "content_block_delta:text_delta", "content_block_stop",
		"message_delta", "message_stop"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events =\n%v\nwant\n%v", events, want)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

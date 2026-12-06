package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/store"
)

// sseData 取出 SSE 里每个 data 行的 JSON（跳过 [DONE] 和注释）。
func sseData(raw string) []gjson.Result {
	var out []gjson.Result
	for _, chunk := range strings.Split(raw, "\n\n") {
		for _, line := range strings.Split(chunk, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && data != "[DONE]" {
				out = append(out, gjson.Parse(data))
			}
		}
	}
	return out
}

// 结构化输出：四个入站的写法都转成同一要求，模拟上游回"一句话 + ```json 围栏"，非流式、流式都只把 JSON 发给客户端；
// 用量详情记"已提取"和扣掉的指令。
func TestStructuredOutputInbounds(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	key := importAndKey(t, srv)["x-api-key"]
	anthropic := map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}
	bearer := map[string]string{"Authorization": "Bearer " + key}
	goog := map[string]string{"x-goog-api-key": key}
	schema := `{"type":"object","properties":{"from":{"type":"string"},"model":{"type":"string"}},"required":["from","model"],"additionalProperties":false}`
	want := `{"from":"ksk_test","model":"claude-sonnet-4.5"}`

	type call struct {
		name, path string
		headers    map[string]string
		body       string
		text       func(raw string) string // 从响应里取回复的文字
	}
	messages := `"model":"claude-sonnet-4-5","max_tokens":100,"messages":[{"role":"user","content":"who are you"}]`
	chat := `"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"who are you"}]`
	responses := `"model":"claude-sonnet-4-5","input":"who are you"`
	gemini := `"contents":[{"parts":[{"text":"who are you"}]}]`
	join := func(raw, path string) string {
		var b strings.Builder
		for _, d := range sseData(raw) {
			b.WriteString(d.Get(path).String())
		}
		return b.String()
	}
	calls := []call{
		{"messages", "/v1/messages", anthropic, `{` + messages + `,"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}}`,
			func(raw string) string { return gjson.Get(raw, "content.0.text").String() }},
		{"messages stream", "/v1/messages", anthropic, `{` + messages + `,"stream":true,"output_format":{"type":"json_schema","schema":` + schema + `}}`,
			func(raw string) string { return join(raw, `delta.text`) }},
		{"chat", "/v1/chat/completions", bearer, `{` + chat + `,"response_format":{"type":"json_schema","json_schema":{"name":"who","strict":true,"schema":` + schema + `}}}`,
			func(raw string) string { return gjson.Get(raw, "choices.0.message.content").String() }},
		{"chat stream", "/v1/chat/completions", bearer, `{` + chat + `,"stream":true,"response_format":{"type":"json_object"}}`,
			func(raw string) string { return join(raw, "choices.0.delta.content") }},
		{"responses", "/v1/responses", bearer, `{` + responses + `,"text":{"format":{"type":"json_schema","name":"who","schema":` + schema + `}}}`,
			func(raw string) string { return gjson.Get(raw, `output.#(type=="message").content.0.text`).String() }},
		{"responses stream", "/v1/responses", bearer, `{` + responses + `,"stream":true,"text":{"format":{"type":"json_object"}}}`,
			func(raw string) string {
				var b strings.Builder
				for _, d := range sseData(raw) {
					if d.Get("type").String() == "response.output_text.delta" {
						b.WriteString(d.Get("delta").String())
					}
				}
				return b.String()
			}},
		{"gemini", "/v1beta/models/claude-sonnet-4-5:generateContent", goog,
			`{` + gemini + `,"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":` + schema + `}}`,
			func(raw string) string { return gjson.Get(raw, "candidates.0.content.parts.0.text").String() }},
		{"gemini stream", "/v1beta/models/claude-sonnet-4-5:streamGenerateContent?alt=sse", goog,
			`{` + gemini + `,"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"from":{"type":"STRING"}}}}}`,
			func(raw string) string { return join(raw, "candidates.0.content.parts.0.text") }},
	}
	for _, c := range calls {
		resp := doReq(t, srv, http.MethodPost, c.path, c.headers, c.body)
		raw := readBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.name, resp.StatusCode, raw)
		}
		if got := c.text(raw); got != want {
			t.Errorf("%s: text %q, want %q (%s)", c.name, got, want, raw)
		}
	}
	for _, r := range waitUsage(t, st, len(calls)) {
		var d store.UsageDetail
		_ = json.Unmarshal(r.Detail, &d)
		if d.Structured == nil || d.Structured.Result != kiro.StructuredExtracted || d.Structured.InstructionTokens <= 0 {
			t.Errorf("usage record %s stream=%v: structured %+v", r.Protocol, r.Stream, d.Structured)
		}
	}
}

package kiro

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func mustStructured(t *testing.T, schema string) *structuredOutput {
	t.Helper()
	s, err := parseStructured(&MessagesRequest{OutputConfig: &OutputConfig{Format: &OutputFormat{Type: "json_schema", Schema: json.RawMessage(schema)}}})
	if err != nil || s == nil {
		t.Fatalf("parseStructured(%s)：%v", schema, err)
	}
	return s
}

const citySchema = `{"type":"object","properties":{"city":{"type":"string"},"rank":{"type":"integer"}},` +
	`"required":["city"],"additionalProperties":false}`

// 校验：类型（integer 认 1.0）、必填、additionalProperties、enum、const、$ref、anyOf、oneOf、items；不认识的关键字跳过。
func TestStructuredValid(t *testing.T) {
	cases := []struct {
		schema, value string
		want          bool
	}{
		{citySchema, `{"city":"Paris","rank":1}`, true},
		{citySchema, `{"city":"Paris","rank":1.0}`, true},
		{citySchema, `{"city":"Paris","rank":1.5}`, false},
		{citySchema, `{"rank":1}`, false},
		{citySchema, `{"city":"Paris","extra":true}`, false},
		{citySchema, `["Paris"]`, false},
		{`{"type":"object","properties":{"c":{"enum":["red","green"]}}}`, `{"c":"green"}`, true},
		{`{"type":"object","properties":{"c":{"enum":["red","green"]}}}`, `{"c":"blue"}`, false},
		{`{"const":3}`, `3.0`, true},
		{`{"$defs":{"P":{"type":"string"}},"type":"array","items":{"$ref":"#/$defs/P"}}`, `["a","b"]`, true},
		{`{"$defs":{"P":{"type":"string"}},"type":"array","items":{"$ref":"#/$defs/P"}}`, `["a",1]`, false},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `null`, true},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `1`, false},
		{`{"oneOf":[{"type":"number"},{"type":"integer"}]}`, `2`, false},
		{`{"type":["string","null"],"minLength":99}`, `"x"`, true},
		{`{}`, `"anything"`, true},
		{`true`, `[1]`, true},
	}
	for _, c := range cases {
		s := mustStructured(t, c.schema)
		if got := s.conformsText(c.value); got != c.want {
			t.Errorf("%s ⊨ %s = %v，应为 %v", c.schema, c.value, got, c.want)
		}
	}
}

// 取 JSON：合规原样；围栏、前后的文字去掉；取最后一个合规的；解析成功的候选整个跳过（不取外层里面的子对象）；
// 标量根只认整段；取不到原样返回。
func TestStructuredResolve(t *testing.T) {
	s := mustStructured(t, citySchema)
	cases := []struct{ text, want, result string }{
		{` {"city":"Paris"} `, ` {"city":"Paris"} `, StructuredOK},
		{"```json\n{\"city\":\"Paris\"}\n```", `{"city":"Paris"}`, StructuredExtracted},
		{"Sure! Example: {\"city\":\"X\"}.\nFinal:\n{\"city\":\"Paris\", \"rank\": 1}\nHope it helps {", `{"city":"Paris", "rank": 1}`, StructuredExtracted},
		{`Outer {"wrap":{"city":"Paris"}}`, `Outer {"wrap":{"city":"Paris"}}`, StructuredFailed},
		{"Paris is the capital of France.", "Paris is the capital of France.", StructuredFailed},
	}
	for _, c := range cases {
		if got, result := s.resolve(c.text); got != c.want || result != c.result {
			t.Errorf("resolve(%q) = %q %s，应为 %q %s", c.text, got, result, c.want, c.result)
		}
	}
	str := mustStructured(t, `{"type":"string","enum":["yes","no"]}`)
	if got, result := str.resolve("```\n\"yes\"\n```"); got != `"yes"` || result != StructuredExtracted {
		t.Fatalf("标量根带围栏：%q %s", got, result)
	}
	if _, result := str.resolve(`I think "yes"`); result != StructuredFailed {
		t.Fatalf("标量根只认整段：%s", result)
	}
}

// 流式过滤：开头是 JSON（可在围栏里、可被切成任意小段）时边收边发，JSON 结束后的文字丢掉；开头是文字时一字不发。
func TestJSONStream(t *testing.T) {
	cases := []struct {
		chunks   []string
		want     string
		state    int
		stripped bool
	}{
		{[]string{"\n {\"a\":", "\"}{[\\\"\"", ",\"b\":[1]}"}, `{"a":"}{[\"","b":[1]}`, streamDone, false},
		{[]string{"`", "``js", "on\n", "\n{\"a\":1}", "\n```"}, `{"a":1}`, streamDone, true},
		{[]string{`[1,2]`, " done"}, `[1,2]`, streamDone, true},
		{[]string{`{"a":`, `1`}, `{"a":1`, streamJSON, false},
		{[]string{"Here ", "you go: {\"a\":1}"}, "", streamHold, false},
		{[]string{"```python\nprint(1)\n```"}, "", streamHold, false},
	}
	for _, c := range cases {
		j := &jsonStream{}
		var got strings.Builder
		for _, s := range c.chunks {
			got.WriteString(j.feed(s))
		}
		if got.String() != c.want || j.state != c.state || j.stripped != c.stripped {
			t.Errorf("%q → %q state %d stripped %v，应为 %q %d %v", c.chunks, got.String(), j.state, j.stripped, c.want, c.state, c.stripped)
		}
	}
}

// 请求：指令加在客户端系统提示末尾（没有时新建一对），本地估算的输入不含指令；旧写法 output_format 也认；
// 带工具时说明仍可以调用工具；type 不对、没给 schema、schema 不是对象时报错。
func TestBuildRequestStructured(t *testing.T) {
	build := func(body string) (*Request, error) {
		t.Helper()
		req, err := ParseMessagesRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return BuildRequest(req)
	}
	msgs := `"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]`
	plain, _ := build(`{` + msgs + `,"system":"Be brief."}`)
	r, err := build(`{` + msgs + `,"system":"Be brief.","output_config":{"effort":"low","format":{"type":"json_schema","schema":` + citySchema + `}}}`)
	if err != nil {
		t.Fatal(err)
	}
	sys := r.body.ConversationState.History[0].User.Content
	if !strings.HasPrefix(sys, clientSystemOpen+"\nBe brief.\n\n"+StructuredMarker) || !strings.HasSuffix(sys, `"additionalProperties":false}`+"\n"+clientSystemClose) ||
		strings.Contains(sys, "call tools") || len(r.body.ConversationState.History) != 2 {
		t.Fatalf("系统提示：%q", sys)
	}
	if r.InputEstimate != plain.InputEstimate || r.structured.tokens != estimateTokens(r.structured.instruction(false)) || r.Effort != "low" {
		t.Fatalf("估算 %d（不带格式 %d），指令 %d，强度 %q", r.InputEstimate, plain.InputEstimate, r.structured.tokens, r.Effort)
	}

	r, err = build(`{` + msgs + `,"output_format":{"type":"json_schema","schema":{"type":"object"}},` +
		`"tools":[{"name":"t","description":"d","input_schema":{"type":"object"}}]}`)
	if err != nil || r.structured == nil {
		t.Fatalf("旧写法：%v", err)
	}
	h := r.body.ConversationState.History
	if len(h) != 2 || !strings.Contains(h[0].User.Content, "You may still call tools") || h[1].Assistant.Content != clientSystemAck ||
		r.structured.tokens <= estimateTokens(r.structured.instruction(true)) {
		t.Fatalf("没有系统提示时新建一对，扣的 token 含外壳：%+v %d", h[0].User, r.structured.tokens)
	}

	for body, want := range map[string]string{
		`"output_config":{"format":{"type":"json"}}`:                         "output_config.format.type",
		`"output_config":{"format":{"type":"json_schema"}}`:                  "output_config.format.schema",
		`"output_config":{"format":{"type":"json_schema","schema":"x"}}`:     "must be a JSON object",
		`"output_config":{"format":{"type":"json_schema","schema":{"a":1}}}`: "",
	} {
		_, err := build(`{` + msgs + `,` + body + `}`)
		if (want == "") != (err == nil) || want != "" && !strings.Contains(err.Error(), want) {
			t.Errorf("%s：%v", body, err)
		}
	}
}

// 生成：非流式、流式的各种回复（合规、围栏、前面有文字、取不到、调用了工具、被截断），发给客户端的文字和结果；
// 用量的输出按模型的原文估算，指令从输入里扣掉。
func TestGenerateStructured(t *testing.T) {
	type tc struct {
		name   string
		parts  []string // 模型的原文，分段发
		extra  [][]byte
		text   string // 发给客户端的文字（流式拼起来）
		result string
	}
	cases := []tc{
		{"合规", []string{`{"city":`, `"Paris"}`}, nil, `{"city":"Paris"}`, StructuredOK},
		{"围栏", []string{"```json\n{\"city\":", "\"Paris\"}\n```"}, nil, `{"city":"Paris"}`, StructuredExtracted},
		{"前面有文字", []string{"Sure, here:\n", `{"city":"Paris"}`, " Enjoy."}, nil, `{"city":"Paris"}`, StructuredExtracted},
		{"取不到", []string{"Paris is ", "lovely."}, nil, "Paris is lovely.", StructuredFailed},
		{"不合规", []string{`{"town":"Paris"}`}, nil, `{"town":"Paris"}`, StructuredFailed},
		{"调用了工具", []string{"Let me check."}, [][]byte{ev("toolUseEvent", `{"toolUseId":"t1","name":"lookup","input":"{}","stop":true}`)},
			"Let me check.", StructuredSkipped},
		{"被截断", []string{"Here: ", `{"city":"Par`}, [][]byte{ev("metadataEvent", `{"stopReason":"MAX_TOKENS"}`)}, `Here: {"city":"Par`, StructuredFailed},
	}
	for _, stream := range []bool{false, true} {
		for _, c := range cases {
			req, err := ParseMessagesRequest([]byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"go"}],` +
				`"tools":[{"name":"lookup","description":"d","input_schema":{"type":"object"}}],` +
				`"output_config":{"format":{"type":"json_schema","schema":` + citySchema + `}}}`))
			if err != nil {
				t.Fatal(err)
			}
			r, err := BuildRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			r.SetContextWindow(1_000_000)
			var events [][]byte
			for _, p := range c.parts {
				events = append(events, ev("assistantResponseEvent", `{"content":`+jsonString(p)+`}`))
			}
			events = append(append(events, c.extra...), ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`))
			srv, _, _ := upstream(t, http.StatusOK, events...)
			resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, r, nil, stream)
			if err != nil || resp.Status != http.StatusOK {
				t.Fatalf("Generate：%v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			u := resp.Usage
			var got string
			if stream {
				u = resp.StreamUsage()
				for _, e := range sse(t, string(raw)) {
					if d := gjson.Get(e[1], "delta"); d.Get("type").String() == "text_delta" {
						got += d.Get("text").String()
					}
				}
			} else {
				got = gjson.GetBytes(raw, `content.#(type=="text").text`).String()
			}
			if got != c.text || u == nil || u.Structured != c.result {
				t.Errorf("stream=%v %s：%q %+v，应为 %q %s", stream, c.name, got, u, c.text, c.result)
				continue
			}
			if u.StructuredTokens != int64(r.structured.tokens) || u.InputTokens+u.OutputTokens+u.StructuredTokens != 25000 ||
				u.OutputTokens < int64(estimateTokens(strings.Join(c.parts, ""))) {
				t.Errorf("stream=%v %s：指令应从输入里扣掉，输出按原文估算：%+v", stream, c.name, u)
			}
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

package kiro

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// 结构化输出（output_config.format）：Kiro 收下 output_config 里的 format 但不生效（2026-12-05 实测，合法和不合法的
// schema 都照常回普通文字），只能靠提示词。网关在客户端系统提示末尾加一段指令（每轮相同，不打乱上游缓存的前缀），
// 再从回复里取出符合 schema 的 JSON：
//   - 非流式：回复本身就是合规 JSON 时原样返回；否则取最后一个合规的 JSON 值（也看 ``` 围栏里的），替换掉文字；
//     找不到时原样返回。
//   - 流式：文字一开头就是 JSON（或 ```json 围栏里的 JSON）时边收边发，JSON 结束后的文字丢掉；开头是别的文字时攒到
//     结束再按非流式的办法取出 JSON 一次发出。
//
// 只处理最后一个 text 块；调用了工具的回合不检查（最后的回复在之后的请求里）。指令的 token 按上下文占用折算输入时
// 扣掉（同 Kiro 系统提示），count_tokens 也不算它：下游不为网关加的文字付费。

// 结构化输出的处理结果（Usage.Structured），记进用量详情。
const (
	StructuredOK        = "ok"        // 回复本身就是合规 JSON
	StructuredExtracted = "extracted" // 从回复里取出了合规 JSON（去掉了围栏或前后的文字）
	StructuredFailed    = "failed"    // 没取到合规 JSON，原样返回
	StructuredSkipped   = "skipped"   // 这轮调用了工具，不检查
)

const (
	// StructuredMarker 是指令的第一行，模拟上游据此认出要求了结构化输出。
	StructuredMarker = "[Structured output requirement]"
	// schemaMaxDepth、schemaMaxSteps 限制校验的递归深度和步数，防止病态的 schema 或回复拖垮校验。
	schemaMaxDepth = 64
	schemaMaxSteps = 100_000
	// extractMaxFailures 是取 JSON 时最多尝试的解析失败次数，避免病态输入造成二次方开销。
	extractMaxFailures = 2000
	// fenceLineMax 是流式时等围栏行（```json）换行最多攒的字节数，超过就当成不是围栏。
	fenceLineMax = 32
)

// structuredOutput 是一次请求的结构化输出要求。
type structuredOutput struct {
	schema any    // 解析后的 JSON Schema；空对象表示任意 JSON 值
	text   string // 压缩后的 schema，写进指令
	tokens int    // 指令的本地估算 token
}

// parseStructured 检查并取出请求里的结构化输出要求，没要求时返回 nil。
func parseStructured(req *MessagesRequest) (*structuredOutput, error) {
	f := req.outputFormat()
	if f == nil {
		return nil, nil
	}
	if f.Type != "json_schema" {
		return nil, invalid("output_config.format.type: unsupported value %q, expected json_schema", f.Type)
	}
	raw := bytes.TrimSpace(f.Schema)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, invalid("output_config.format.schema: field required")
	}
	var schema any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, invalid("output_config.format.schema: %s", err)
	}
	switch schema.(type) {
	case map[string]any, bool:
	default:
		return nil, invalid("output_config.format.schema: must be a JSON object")
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, raw)
	return &structuredOutput{schema: schema, text: compact.String()}, nil
}

// anyJSON 报告 schema 是否接受任意 JSON 值（空对象或 true）。
func (s *structuredOutput) anyJSON() bool {
	switch v := s.schema.(type) {
	case map[string]any:
		return len(v) == 0
	case bool:
		return v
	}
	return false
}

// instruction 是加在系统提示末尾的指令；tools 为真时说明仍可以先调用工具。
func (s *structuredOutput) instruction(tools bool) string {
	var b strings.Builder
	b.WriteString(StructuredMarker + "\n")
	if s.anyJSON() {
		b.WriteString("Your final reply must be ONLY a single valid JSON value")
	} else {
		b.WriteString("Your final reply must be ONLY a single JSON value that validates against the JSON Schema below")
	}
	b.WriteString(", with no prose, explanation, markdown or code fences before or after it.")
	if tools {
		b.WriteString(" You may still call tools before giving the final reply.")
	}
	if !s.anyJSON() {
		b.WriteString("\n\nJSON Schema:\n" + s.text)
	}
	return b.String()
}

// injectInstruction 把指令加到发给上游的系统提示末尾：客户端给了系统提示时（历史的第一对）加在它里面，
// 没给时新建一对。返回加进去的文字的本地估算 token（新建时含外壳和确认的回复）。
func injectInstruction(body *wireRequest, hasSystem bool, text string) int {
	h := &body.ConversationState.History
	if hasSystem && len(*h) > 0 && (*h)[0].User != nil {
		u := (*h)[0].User
		u.Content = strings.TrimSuffix(u.Content, clientSystemClose) + "\n" + text + "\n" + clientSystemClose
		return estimateTokens(text)
	}
	user := clientSystemOpen + "\n" + text + "\n" + clientSystemClose
	*h = append([]historyEntry{
		{User: &userInputMessage{Content: user, Origin: originCLI}},
		{Assistant: &assistantMessage{Content: clientSystemAck}},
	}, *h...)
	return estimateTokens(user) + estimateTokens(clientSystemAck)
}

// resolve 整段处理回复：本身就是合规 JSON 时原样返回；能找到合规的 JSON 时只留它；找不到时原样返回。
func (s *structuredOutput) resolve(text string) (string, string) {
	if s.conformsText(text) {
		return text, StructuredOK
	}
	if v, ok := s.extract(text); ok {
		return v, StructuredExtracted
	}
	return text, StructuredFailed
}

// check 判断流式时已经发给客户端的文字：stripped 表示丢过围栏或 JSON 后面的文字。
func (s *structuredOutput) check(sent string, stripped bool) string {
	switch {
	case !s.conformsText(sent):
		return StructuredFailed
	case stripped:
		return StructuredExtracted
	}
	return StructuredOK
}

// conformsText 报告 text（去掉首尾空白）是否正好是一个合规的 JSON 值。
func (s *structuredOutput) conformsText(text string) bool {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	return s.valid(v)
}

// extract 找 text 里最后一个能解析、符合 schema 的 JSON 对象或数组（也看 ``` 围栏里的），返回它在原文里的写法：
// 模型常把结论放在推理之后，宽松的 schema 也可能匹配前面引用的例子，所以取最后一个。解析成功的候选整个跳过，
// 不会取到外层值里面的子对象。根是标量（字符串、数字等）时只认整段（可带围栏）就是它的情况。
func (s *structuredOutput) extract(text string) (string, bool) {
	found, fails := "", 0
	for i := 0; i < len(text); {
		j := strings.IndexAny(text[i:], "{[")
		if j < 0 {
			break
		}
		i += j
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) != nil {
			if fails++; fails > extractMaxFailures {
				break
			}
			i++
			continue
		}
		end := i + int(dec.InputOffset())
		if s.valid(v) {
			found = text[i:end]
		}
		i = end
	}
	if found != "" {
		return found, true
	}
	if inner := strings.TrimSpace(stripFence(strings.TrimSpace(text))); inner != "" && s.conformsText(inner) {
		return inner, true
	}
	return "", false
}

// stripFence 去掉最外层的 ``` 围栏（第一行可带语言名），没有围栏时原样返回。
func stripFence(s string) string {
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") || len(s) < 6 {
		return s
	}
	body := s[3 : len(s)-3]
	if nl := strings.IndexByte(body, '\n'); nl >= 0 {
		return body[nl+1:]
	}
	return s
}

// valid 报告 v（UseNumber 解码的 JSON）是否符合 schema。只做轻量校验：type、enum、const、properties、required、
// additionalProperties、items、allOf、anyOf、oneOf、本地 $ref；不认识的关键字跳过。
func (s *structuredOutput) valid(v any) bool {
	c := &schemaCheck{root: s.schema, steps: schemaMaxSteps}
	return c.check(s.schema, v, 0) && c.steps > 0
}

type schemaCheck struct {
	root  any
	steps int
}

func (c *schemaCheck) check(schema, v any, depth int) bool {
	if depth > schemaMaxDepth || c.steps <= 0 {
		c.steps = 0
		return false
	}
	c.steps--
	m, ok := schema.(map[string]any)
	if !ok {
		if b, ok := schema.(bool); ok {
			return b
		}
		return true // 不是对象或布尔值的 schema 当成接受一切
	}
	if ref, ok := m["$ref"].(string); ok && strings.HasPrefix(ref, "#") {
		if target, ok := jsonPointer(c.root, ref[1:]); ok && !c.check(target, v, depth+1) {
			return false
		}
	}
	if t, ok := m["type"]; ok && !typeMatches(t, v) {
		return false
	}
	if list, ok := m["enum"].([]any); ok {
		hit := false
		for _, e := range list {
			if jsonEqual(e, v) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if cv, ok := m["const"]; ok && !jsonEqual(cv, v) {
		return false
	}
	if list, ok := m["allOf"].([]any); ok {
		for _, sub := range list {
			if !c.check(sub, v, depth+1) {
				return false
			}
		}
	}
	if list, ok := m["anyOf"].([]any); ok && len(list) > 0 {
		hit := false
		for _, sub := range list {
			if c.check(sub, v, depth+1) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if list, ok := m["oneOf"].([]any); ok && len(list) > 0 {
		n := 0
		for _, sub := range list {
			if c.check(sub, v, depth+1) {
				n++
			}
		}
		if n != 1 {
			return false
		}
	}
	switch val := v.(type) {
	case map[string]any:
		if req, ok := m["required"].([]any); ok {
			for _, name := range req {
				if s, ok := name.(string); ok {
					if _, ok := val[s]; !ok {
						return false
					}
				}
			}
		}
		props, _ := m["properties"].(map[string]any)
		for k, x := range val {
			if ps, ok := props[k]; ok {
				if !c.check(ps, x, depth+1) {
					return false
				}
				continue
			}
			if ap, ok := m["additionalProperties"]; ok && !c.check(ap, x, depth+1) {
				return false
			}
		}
	case []any:
		if items, ok := m["items"]; ok {
			for _, x := range val {
				if !c.check(items, x, depth+1) {
					return false
				}
			}
		}
	}
	return c.steps > 0
}

// typeMatches 按 JSON Schema 的 type（字符串或字符串数组）判断值的类型；integer 认值是整数的数字（如 1.0）。
func typeMatches(t, v any) bool {
	one := func(name string) bool {
		switch name {
		case "object":
			_, ok := v.(map[string]any)
			return ok
		case "array":
			_, ok := v.([]any)
			return ok
		case "string":
			_, ok := v.(string)
			return ok
		case "boolean":
			_, ok := v.(bool)
			return ok
		case "null":
			return v == nil
		case "number":
			_, ok := v.(json.Number)
			return ok
		case "integer":
			n, ok := v.(json.Number)
			if !ok {
				return false
			}
			f, err := n.Float64()
			return err == nil && f == math.Trunc(f)
		}
		return true // 不认识的类型名不限制
	}
	switch tt := t.(type) {
	case string:
		return one(tt)
	case []any:
		for _, x := range tt {
			if name, ok := x.(string); ok && one(name) {
				return true
			}
		}
		return len(tt) == 0
	}
	return true
}

// jsonEqual 按 JSON 的值比较（数字按数值，json.Number 和 float64 可以比）。
func jsonEqual(a, b any) bool { return reflect.DeepEqual(plainNumbers(a), plainNumbers(b)) }

func plainNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		f, _ := t.Float64()
		return f
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = plainNumbers(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = plainNumbers(x)
		}
		return out
	}
	return v
}

// jsonPointer 按 JSON Pointer（如 /$defs/Address）在 root 里取值。
func jsonPointer(root any, p string) (any, bool) {
	if p == "" {
		return root, true
	}
	if !strings.HasPrefix(p, "/") {
		return nil, false
	}
	cur := root
	for _, part := range strings.Split(p[1:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch t := cur.(type) {
		case map[string]any:
			next, ok := t[part]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(t) {
				return nil, false
			}
			cur = t[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// jsonStream 是流式时一个 text 块的结构化输出过滤：开头就是 JSON 对象或数组（或 ``` 围栏里的）时边收边发，
// JSON 结束后的文字丢掉；开头是别的文字时一个字也不发，留给 assembler.finishStructured 在流结束时处理。
type jsonStream struct {
	state    int
	pending  strings.Builder // lead 阶段攒的文字
	depth    int
	inString bool
	escaped  bool
	stripped bool // 丢过非空白的文字（围栏、JSON 后面的文字）
}

const (
	streamLead    = iota // 还没看出开头是什么，先攒着
	streamJSON           // 正在转发 JSON
	streamDone           // JSON 已结束，后面的丢掉
	streamHold           // 开头不是 JSON，攒到结束
	streamFlushed        // 已整段发出（结束时处理过，或块关闭时原样发出）
)

// held 报告这个块的文字是不是还一个字都没发（攒着）。
func (j *jsonStream) held() bool { return j.state == streamLead || j.state == streamHold }

// feed 收一段文字，返回现在可以发给客户端的部分。
func (j *jsonStream) feed(s string) string {
	switch j.state {
	case streamLead:
		j.pending.WriteString(s)
		return j.lead()
	case streamJSON:
		return j.scan(s)
	case streamDone:
		if strings.TrimSpace(s) != "" {
			j.stripped = true
		}
	}
	return ""
}

// lead 看攒下的开头：是 JSON 就开始转发；是围栏就等到围栏行结束再看；是别的文字就转成攒到结束。
func (j *jsonStream) lead() string {
	p := strings.TrimLeft(j.pending.String(), " \t\r\n")
	switch {
	case p == "":
	case p[0] == '{' || p[0] == '[':
		j.state = streamJSON
		return j.scan(p)
	case strings.HasPrefix(p, "```"):
		nl := strings.IndexByte(p, '\n')
		if nl < 0 {
			if len(p) > fenceLineMax {
				j.state = streamHold
			}
			return ""
		}
		rest := strings.TrimLeft(p[nl+1:], " \t\r\n")
		switch {
		case rest == "":
		case rest[0] == '{' || rest[0] == '[':
			j.stripped = true
			j.state = streamJSON
			return j.scan(rest)
		default:
			j.state = streamHold
		}
	case strings.Trim(p, "`") == "": // 可能是围栏的开头，再等等
	default:
		j.state = streamHold
	}
	return ""
}

// scan 转发 JSON 的文字，跟踪括号深度（跳过字符串里的），顶层的值结束时切掉后面的部分。
func (j *jsonStream) scan(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case j.inString:
			switch {
			case j.escaped:
				j.escaped = false
			case c == '\\':
				j.escaped = true
			case c == '"':
				j.inString = false
			}
		case c == '"':
			j.inString = true
		case c == '{' || c == '[':
			j.depth++
		case c == '}' || c == ']':
			if j.depth--; j.depth == 0 {
				j.state = streamDone
				if strings.TrimSpace(s[i+1:]) != "" {
					j.stripped = true
				}
				return s[:i+1]
			}
		}
	}
	return s
}

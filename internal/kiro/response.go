package kiro

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Kiro 事件 → Anthropic Messages（未实抓核对）。
//
// 事件：assistantResponseEvent（正文）、reasoningContentEvent（思考文字、签名、redacted）、toolUseEvent（工具调用，
// 参数分片，stop 为真时结束）、meteringEvent（本次消耗的 credit）、contextUsageEvent（上下文占用百分比）、
// metadataEvent（tokenUsage、stopReason）；error、exception 帧是流内错误。

// Usage 是一次生成的用量。
type Usage struct {
	InputTokens      int64 // 不含缓存读写的输入
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Estimated 为真表示上游没报 token 用量，是本地估算（输入可能来自上下文占用百分比）。
	Estimated bool
	// Credits 是上游计量的消耗（meteringEvent 累加），Kiro 真实的计费口径。
	Credits float64
	// ContextPercent 是 contextUsageEvent 的原始百分比：生成结束后整段上下文（Kiro 注入的系统提示、本轮输入和输出）
	// 占模型窗口的比例；没收到时为 0。
	ContextPercent float64
	// SystemTokens 是从输入里扣掉的 Kiro 系统提示（见 Request.SetSystemOverhead），没扣时为 0。
	SystemTokens int64
	// StructuredTokens 是从输入里扣掉的结构化输出指令（见 structured.go），和 SystemTokens 一样只在按上下文占用折算
	// 输入时扣，没扣时为 0。
	StructuredTokens int64
	// Structured 是结构化输出的处理结果（StructuredOK 等），没要求结构化输出时为空。
	Structured string
	// InputEstimate 是本地估算的输入（Request.InputEstimate），只在输入按上下文占用折算时给，没用时为 0。
	// 和折算出的输入对照用：Kiro 只返回思考的摘要（不要思考时也会思考、不返回），没返回的思考在占用里、被算进了输入。
	InputEstimate int64
	// CacheWrite1hTokens 是 CacheWriteTokens 里 1 小时档的部分。
	CacheWrite1hTokens int64
	// CacheSimulated 为真表示缓存读写是模拟的（见 Request.SetCacheShares），不是上游报的。
	CacheSimulated bool
	// WebSearches 是联网搜索的次数（见 Client.WebSearch），回给客户端的 server_tool_use.web_search_requests。
	WebSearches int64
	// StopReason 是回给客户端的 stop_reason（end_turn、tool_use、max_tokens、refusal、model_context_window_exceeded）；
	// UpstreamStopReason 是 Kiro metadataEvent 的原始 stopReason（如 END_TURN、CONTENT_FILTERED），没给时为空。
	StopReason         string
	UpstreamStopReason string
	// RefusalCategory、RefusalExplanation 是拒答的类别（转成小写，如 cyber、bio）和说明，取自 metadataEvent 的
	// stopDetails.refusal（未实抓核对），回给客户端的 stop_details 也用它们。不是拒答或上游没给时为空。
	RefusalCategory    string
	RefusalExplanation string
}

// upstreamStopMax 是记下的上游原始结束原因的最大长度，防止异常的长值进用量记录；refusalCategoryMax、
// refusalExplanationMax 是拒答类别和说明的最大字符数。
const (
	upstreamStopMax       = 64
	refusalCategoryMax    = 64
	refusalExplanationMax = 1000
)

// block 是一个输出内容块。
type block struct {
	kind      string // text、thinking、redacted_thinking、tool_use
	index     int
	text      strings.Builder // text 的正文、thinking 的思考文字
	signature string
	data      string // redacted_thinking
	id, name  string // tool_use
	input     strings.Builder
	closed    bool
	// json、shown 只在要求了结构化输出的 text 块上有：json 是流式的过滤（非流式也跑，结果在结束时重算），
	// shown 是发给客户端的文字（text 里留着模型的原文，估算输出用）。
	json  *jsonStream
	shown strings.Builder
}

// stopDetails 是 metadataEvent 里拒答的类别和说明。
type stopDetails struct {
	Refusal *struct {
		Category    string `json:"category"`
		Explanation string `json:"explanation"`
	} `json:"refusal"`
}

// assembler 消化 Kiro 事件，产出 Messages 的流式事件（emit 非空时）并攒出完整消息。
type assembler struct {
	req   *Request
	msgID string
	emit  func(name string, data any) // 流式时写 SSE；非流式为 nil

	started  bool
	blocks   []*block
	open     *block
	tools    map[string]*block // toolUseId → 块
	sawTool  bool
	stop     string // 已确定的结束原因（refusal、max_tokens 等）
	native   string // metadataEvent.stopReason
	tokens   *tokenUsage
	ctxPct   float64
	ctxInput int
	ctxFull  bool
	credits  float64
	firstAt  time.Time
	err      *StreamError
	// structured 是结构化输出的处理结果（见 finishStructured）。
	structured string
	// refusalCategory、refusalExplanation 是拒答的类别（小写）和说明（见 Usage）。
	refusalCategory, refusalExplanation string
}

type tokenUsage struct {
	UncachedInputTokens   int64 `json:"uncachedInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	CacheReadInputTokens  int64 `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
}

func newAssembler(req *Request, emit func(string, any)) *assembler {
	return &assembler{req: req, msgID: NewMessageID(), emit: emit, tools: map[string]*block{}}
}

// handle 处理一帧。返回 false 表示遇到错误帧（a.err 已设），流应结束。
func (a *assembler) handle(f frame) bool {
	switch f.messageType() {
	case "error":
		raw := f.payload
		if len(raw) == 0 {
			raw, _ = json.Marshal(map[string]string{"reason": f.headers[":error-code"], "message": f.headers[":error-message"]})
		}
		if a.policyBlocked(raw) {
			return true
		}
		a.err = &StreamError{UpstreamError: ClassifyError(http.StatusBadGateway, nil, raw, time.Now())}
		return false
	case "exception":
		typ := f.headers[":exception-type"]
		if typ == "ContentLengthExceededException" {
			a.setStop("max_tokens") // 输出到了上限，不是错误
			return true
		}
		if a.policyBlocked(f.payload) {
			return true
		}
		h := http.Header{}
		h.Set("X-Amzn-Errortype", typ)
		a.err = &StreamError{UpstreamError: ClassifyError(streamErrorStatus(typ), h, f.payload, time.Now())}
		return false
	}
	switch f.eventType() {
	case "assistantResponseEvent":
		var e struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.Content != "" {
			a.textDelta(e.Content)
		}
	case "reasoningContentEvent":
		var e struct {
			Text            string `json:"text"`
			Signature       string `json:"signature"`
			RedactedContent string `json:"redactedContent"`
		}
		if json.Unmarshal(f.payload, &e) != nil {
			return true
		}
		if !a.req.Thinking {
			// 客户端没要思考：思考文字当正文，签名和 redacted 内容不输出。
			if e.Text != "" {
				a.textDelta(e.Text)
			}
			return true
		}
		if e.Text != "" {
			a.thinkingDelta(e.Text)
		}
		if e.Signature != "" {
			a.signature(e.Signature)
		}
		if e.RedactedContent != "" {
			a.redacted(e.RedactedContent)
		}
	case "toolUseEvent":
		var e struct {
			Name      string `json:"name"`
			ToolUseID string `json:"toolUseId"`
			Input     string `json:"input"`
			Stop      bool   `json:"stop"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.ToolUseID != "" {
			a.toolUse(e.ToolUseID, e.Name, e.Input, e.Stop)
		}
	case "meteringEvent":
		var e struct {
			Usage float64 `json:"usage"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.Usage > 0 {
			a.credits += e.Usage
		}
	case "contextUsageEvent":
		var e struct {
			Percentage float64 `json:"contextUsagePercentage"`
		}
		if json.Unmarshal(f.payload, &e) == nil {
			window := a.req.contextWindow
			if window <= 0 {
				window = 200_000
			}
			a.ctxPct = e.Percentage
			a.ctxInput = int(e.Percentage * float64(window) / 100)
			a.ctxFull = e.Percentage >= 100
		}
	case "metadataEvent":
		var e struct {
			TokenUsage *tokenUsage `json:"tokenUsage"`
			StopReason string      `json:"stopReason"`
			// StopDetails 是拒答的类别和说明（未实抓核对）。只取这两个标准字段，上游的其它字段不透传。
			StopDetails *stopDetails `json:"stopDetails"`
		}
		if json.Unmarshal(f.payload, &e) != nil {
			return true
		}
		if e.TokenUsage != nil {
			a.tokens = e.TokenUsage // 最终快照，取最后一份，不累加
		}
		if e.StopReason != "" {
			if a.restricted(e.StopReason, e.StopDetails) {
				return false
			}
			a.native = e.StopReason
			if strings.EqualFold(e.StopReason, "CONTENT_FILTERED") {
				a.setStop("refusal")
				if d := e.StopDetails; d != nil && d.Refusal != nil {
					a.refusalCategory = truncateRunes(strings.ToLower(strings.TrimSpace(d.Refusal.Category)), refusalCategoryMax)
					a.refusalExplanation = truncateRunes(strings.TrimSpace(d.Refusal.Explanation), refusalExplanationMax)
				}
			}
		}
	}
	return true
}

// stopDetails 是拒答时回给客户端的 stop_details（和官方一样，类别、说明没有时为 null），不是拒答时为 nil。
func (a *assembler) stopDetails() map[string]any {
	if a.stopReason() != "refusal" {
		return nil
	}
	d := map[string]any{"type": "refusal", "category": nil, "explanation": nil}
	if a.refusalCategory != "" {
		d["category"] = a.refusalCategory
	}
	if a.refusalExplanation != "" {
		d["explanation"] = a.refusalExplanation
	}
	return d
}

// policyBlocked 处理内容策略拦截：上游在生成中途推来流内错误（2026-12 线上：exception 帧 validationError，原因
// CONTENT_POLICY_BLOCKED，说明却是 "Improperly formed request."，几个账号都一样）。和内容过滤一样按拒答结束，不当错误：
// 换号重发多半还被拦，官方 API 的内容拦截也是 stop_reason refusal。原始值记成 CONTENT_POLICY_BLOCKED。
// 是拦截时返回 true，流照常结束。
func (a *assembler) policyBlocked(raw []byte) bool {
	var e struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Reason != reasonContentPolicyBlocked {
		return false
	}
	a.native = reasonContentPolicyBlocked
	a.setStop("refusal")
	return true
}

// restricted 处理"账号的模型访问受限"（见 ModelRestricted）：还没有输出时不当拒答，转成上游错误（403、
// KindModelRestricted），调用方换号；已经有输出的（没见过）照常按拒答结束。是时返回 true，a.err 已设。
func (a *assembler) restricted(stopReason string, details *stopDetails) bool {
	if a.started || !strings.EqualFold(stopReason, "CONTENT_FILTERED") || details == nil || details.Refusal == nil ||
		!ModelRestricted(details.Refusal.Explanation) {
		return false
	}
	raw, _ := json.Marshal(map[string]string{"reason": reasonModelRestricted, "message": strings.TrimSpace(details.Refusal.Explanation)})
	a.err = &StreamError{UpstreamError: ClassifyError(http.StatusForbidden, nil, raw, time.Now())}
	return true
}

// setStop 记下结束原因；拒答一旦确定不再被覆盖。
func (a *assembler) setStop(reason string) {
	if a.stop != "refusal" {
		a.stop = reason
	}
}

func (a *assembler) start() {
	if a.started {
		return
	}
	a.started = true
	a.firstAt = time.Now()
	a.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": a.msgID, "type": "message", "role": "assistant", "model": a.req.clientModel,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": a.startUsage(),
		},
	})
}

// startUsage 是 message_start 里的用量：输入是本地估算（模拟了提示缓存时按占比拆开），输出先写 1，结束时
// message_delta 给出准确的数。
func (a *assembler) startUsage() map[string]any {
	u := Usage{InputTokens: int64(a.req.InputEstimate), OutputTokens: 1}
	if s := a.req.cacheShares; s.simulated() {
		u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = s.split(u.InputTokens)
	}
	return usageJSON(u)
}

func (a *assembler) send(name string, data any) {
	if a.emit != nil {
		a.emit(name, data)
	}
}

// openBlock 关掉当前块，开一个新块。
func (a *assembler) openBlock(b *block, start map[string]any) {
	a.start()
	a.closeOpen()
	b.index = len(a.blocks)
	a.blocks = append(a.blocks, b)
	a.open = b
	a.send("content_block_start", map[string]any{"type": "content_block_start", "index": b.index, "content_block": start})
}

func (a *assembler) closeOpen() {
	if a.open != nil {
		a.closeBlock(a.open)
	}
}

func (a *assembler) closeBlock(b *block) {
	if b.closed {
		return
	}
	if b.json != nil && b.json.held() {
		// 结构化输出攒着的文字：后面还有别的块（如工具调用），这块不是最后的回复，原样发出。
		a.emitText(b, b.text.String())
		b.json.state = streamFlushed
	}
	b.closed = true
	if a.open == b {
		a.open = nil
	}
	a.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": b.index})
}

func (a *assembler) delta(b *block, d map[string]any) {
	a.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": b.index, "delta": d})
}

func (a *assembler) textDelta(s string) {
	if a.open == nil || a.open.kind != "text" {
		b := &block{kind: "text"}
		if a.req.structured != nil {
			b.json = &jsonStream{}
		}
		a.openBlock(b, map[string]any{"type": "text", "text": ""})
	}
	a.open.text.WriteString(s)
	if a.open.json != nil {
		a.emitText(a.open, a.open.json.feed(s))
		return
	}
	a.delta(a.open, map[string]any{"type": "text_delta", "text": s})
}

// emitText 发出结构化输出过滤后的文字，记进 shown。
func (a *assembler) emitText(b *block, s string) {
	if s == "" {
		return
	}
	b.shown.WriteString(s)
	a.delta(b, map[string]any{"type": "text_delta", "text": s})
}

// finishStructured 在流结束、关块之前处理结构化输出的最后一个 text 块，记下结果：
//   - 调用了工具：不检查，攒着的文字原样发出。
//   - 其它结束原因：还没发出文字（开头不是 JSON，或非流式）时整段处理（resolve：合规原样、能取到 JSON 就只留它、
//     取不到原样）；已经边收边发的，检查发出的部分。被截断、拒答的通常取不到，记为没取到。
func (a *assembler) finishStructured() {
	s := a.req.structured
	if s == nil {
		return
	}
	if a.emit == nil {
		// 非流式：过滤器的结果不用，只改写最后的回复，其它 text 块（和调用了工具的回合）原样返回。
		for _, b := range a.blocks {
			if b.json != nil {
				b.shown.Reset()
				b.shown.WriteString(b.text.String())
			}
		}
	}
	stop := a.stopReason()
	var last *block
	for i := len(a.blocks) - 1; i >= 0; i-- {
		if a.blocks[i].kind == "text" {
			last = a.blocks[i]
			break
		}
	}
	switch {
	case stop == "tool_use":
		a.structured = StructuredSkipped
		if last != nil && !last.closed && last.json.held() {
			a.emitText(last, last.text.String())
			last.json.state = streamFlushed
		}
	case last == nil:
		a.structured = StructuredFailed
	case a.emit == nil || !last.closed && last.json.held():
		shown, result := s.resolve(last.text.String())
		last.shown.Reset()
		a.emitText(last, shown)
		last.json.state = streamFlushed
		a.structured = result
	default:
		a.structured = s.check(last.shown.String(), last.json.stripped)
	}
}

func (a *assembler) thinkingDelta(s string) {
	if a.open == nil || a.open.kind != "thinking" || a.open.signature != "" {
		a.openBlock(&block{kind: "thinking"}, map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	a.open.text.WriteString(s)
	if !a.req.omitThinking { // 不带思考文字时只记下（估算输出、交给 thinkingSink），不发给客户端
		a.delta(a.open, map[string]any{"type": "thinking_delta", "thinking": s})
	}
}

func (a *assembler) signature(sig string) {
	if a.open == nil || a.open.kind != "thinking" {
		a.openBlock(&block{kind: "thinking"}, map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	a.open.signature += sig
	a.delta(a.open, map[string]any{"type": "signature_delta", "signature": sig})
}

func (a *assembler) redacted(data string) {
	b := &block{kind: "redacted_thinking", data: data}
	a.openBlock(b, map[string]any{"type": "redacted_thinking", "data": data})
	a.closeBlock(b)
}

func (a *assembler) toolUse(id, name, input string, stop bool) {
	a.sawTool = true
	b := a.tools[id]
	if b == nil {
		if orig, ok := a.req.toolNames[name]; ok {
			name = orig
		}
		b = &block{kind: "tool_use", id: id, name: name}
		a.tools[id] = b
		a.openBlock(b, map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}})
	}
	if input != "" && !b.closed {
		b.input.WriteString(input)
		a.delta(b, map[string]any{"type": "input_json_delta", "partial_json": input})
	}
	if stop {
		a.closeBlock(b)
	}
}

// finish 在流正常结束时调用：关掉还开着的块，定结束原因和用量，发 message_delta、message_stop。
func (a *assembler) finish() Usage {
	a.start()
	a.finishStructured()
	a.closeOpen()
	if a.req.omitThinking && a.req.thinkingSink != nil {
		for _, b := range a.blocks {
			if b.kind == "thinking" && b.signature != "" && b.text.Len() > 0 {
				a.req.thinkingSink(b.signature, b.text.String())
			}
		}
	}
	usage := a.usage()
	usage.StopReason = a.stopReason()
	usage.Structured = a.structured
	if usage.UpstreamStopReason = a.native; len(a.native) > upstreamStopMax {
		usage.UpstreamStopReason = a.native[:upstreamStopMax]
	}
	delta := map[string]any{"stop_reason": usage.StopReason, "stop_sequence": nil}
	if d := a.stopDetails(); d != nil {
		delta["stop_details"] = d
		usage.RefusalCategory, usage.RefusalExplanation = a.refusalCategory, a.refusalExplanation
	}
	a.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": delta,
		"usage": usageJSON(usage),
	})
	a.send("message_stop", map[string]any{"type": "message_stop"})
	return usage
}

func (a *assembler) stopReason() string {
	switch strings.ToUpper(a.native) {
	case "MAX_TOKENS":
		a.setStop("max_tokens")
	case "MODEL_CONTEXT_WINDOW_EXCEEDED":
		a.setStop("model_context_window_exceeded")
	case "":
		if a.ctxFull && a.stop == "" {
			a.setStop("model_context_window_exceeded")
		}
	}
	switch {
	case a.stop != "":
		return a.stop
	case a.sawTool:
		return "tool_use"
	}
	return "end_turn"
}

func (a *assembler) usage() Usage {
	u := Usage{Credits: a.credits, ContextPercent: a.ctxPct}
	if t := a.tokens; t != nil {
		u.InputTokens = max(t.UncachedInputTokens, 0)
		u.OutputTokens = max(t.OutputTokens, 0)
		u.CacheReadTokens = max(t.CacheReadInputTokens, 0)
		u.CacheWriteTokens = max(t.CacheWriteInputTokens, 0)
		return u
	}
	u.Estimated = true
	var out strings.Builder
	for _, b := range a.blocks {
		out.WriteString(b.text.String())
		out.WriteString(b.input.String())
	}
	u.OutputTokens = int64(estimateTokens(out.String()))
	u.InputTokens = int64(a.req.InputEstimate)
	if a.ctxInput > 0 {
		// 上下文占用含本轮输出，扣掉才是输入，否则输出算了两遍（2026-12-02 实测：输出变长时
		// 占用涨的量和输出相当，和模型窗口大小无关）。
		in := max(int64(a.ctxInput)-u.OutputTokens, 0)
		if s := a.req.structured; s != nil {
			// 结构化输出的指令是网关加的，客户端没发，同样扣掉。
			u.StructuredTokens = min(int64(s.tokens), in)
			in -= u.StructuredTokens
		}
		// 占用里还有 Kiro 自带的系统提示，客户端没发，官方 API 也不算；设了就扣掉（最多扣到 0）。
		u.SystemTokens = min(int64(a.req.systemOverhead), in)
		u.InputTokens = in - u.SystemTokens
		u.InputEstimate = int64(a.req.InputEstimate)
	}
	if s := a.req.cacheShares; s.simulated() {
		u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = s.split(u.InputTokens)
		u.CacheSimulated = true
	}
	if a.req.usageAdjust != nil {
		a.req.usageAdjust(&u)
	}
	return u
}

func usageJSON(u Usage) map[string]any {
	m := map[string]any{
		"input_tokens":                u.InputTokens,
		"output_tokens":               u.OutputTokens,
		"cache_read_input_tokens":     u.CacheReadTokens,
		"cache_creation_input_tokens": u.CacheWriteTokens,
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": u.CacheWriteTokens - u.CacheWrite1hTokens,
			"ephemeral_1h_input_tokens": u.CacheWrite1hTokens,
		},
	}
	if u.WebSearches > 0 {
		m["server_tool_use"] = map[string]any{"web_search_requests": u.WebSearches}
	}
	return m
}

// message 拼出非流式的完整消息。
func (a *assembler) message(u Usage) map[string]any {
	content := make([]any, 0, len(a.blocks))
	for _, b := range a.blocks {
		switch b.kind {
		case "text":
			text := b.text.String()
			if b.json != nil {
				text = b.shown.String()
			}
			content = append(content, map[string]any{"type": "text", "text": text})
		case "thinking":
			text := b.text.String()
			if a.req.omitThinking {
				text = ""
			}
			content = append(content, map[string]any{"type": "thinking", "thinking": text, "signature": b.signature})
		case "redacted_thinking":
			content = append(content, map[string]any{"type": "redacted_thinking", "data": b.data})
		case "tool_use":
			var input any = map[string]any{}
			if s := strings.TrimSpace(b.input.String()); s != "" {
				if err := json.Unmarshal([]byte(s), &input); err != nil {
					input = map[string]any{}
				}
			}
			content = append(content, map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": input})
		}
	}
	msg := map[string]any{
		"id": a.msgID, "type": "message", "role": "assistant", "model": a.req.clientModel,
		"content": content, "stop_reason": a.stopReason(), "stop_sequence": nil, "usage": usageJSON(u),
	}
	if d := a.stopDetails(); d != nil {
		msg["stop_details"] = d
	}
	return msg
}

// sseEvent 把一个事件写成 SSE。
func sseEvent(buf *bytes.Buffer, name string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	fmt.Fprintf(buf, "event: %s\ndata: %s\n\n", name, raw)
}

// NewMessageID 生成消息 id：msg_01 加 22 位 base58，和 Anthropic 的形态一致。
func NewMessageID() string { return "msg_01" + randomBase58(22) }

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func randomBase58(n int) string {
	b := make([]byte, n)
	limit := big.NewInt(int64(len(base58Alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err) // crypto/rand 不会失败
		}
		b[i] = base58Alphabet[v.Int64()]
	}
	return string(b)
}

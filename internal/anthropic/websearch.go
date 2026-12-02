package anthropic

import (
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"
)

// 联网搜索：Claude Code 的 WebSearch 工具发的是单独的搜索请求（工具只有 web_search，最后一条用户消息是搜索词），
// 由 Anthropic 的服务端执行搜索。这类请求交给上游的搜索模型（见 antigravity.WebSearchRequest），结果按 Messages 的
// 服务端工具格式回给客户端：server_tool_use（实际搜的词）、web_search_tool_result（来源）、带引用的正文。
// 带别的工具的普通请求里的 web_search 照旧去掉（见 converter.tools）。

// WebSearch 是单独的联网搜索请求（见 Request.WebSearch）。
type WebSearch struct {
	// Query 是最后一条用户消息的文字。
	Query string
	// Domains 是 allowed_domains：只在这些网站里搜。blocked_domains 上游没有确定的对应字段，不支持。
	Domains []string
}

// isWebSearchTool 报告工具是不是 Messages 的联网搜索工具。
func isWebSearchTool(tool map[string]any) bool {
	typ, _ := tool["type"].(string)
	return typ == "web_search_20250305" || typ == "web_search_20260209"
}

// webSearchOnly 识别单独的联网搜索请求：工具都是联网搜索、tool_choice 没禁止它、最后一条用户消息有文字。
// 不是时返回 nil。
func webSearchOnly(in map[string]any) *WebSearch {
	tools, _ := in["tools"].([]any)
	var search map[string]any
	for _, t := range tools {
		tool, _ := t.(map[string]any)
		if tool == nil || !isWebSearchTool(tool) {
			return nil
		}
		if search == nil {
			search = tool
		}
	}
	if search == nil || !allowsWebSearch(in["tool_choice"], search) {
		return nil
	}
	query := lastUserText(in["messages"])
	if query == "" {
		return nil
	}
	ws := &WebSearch{Query: query}
	domains, _ := search["allowed_domains"].([]any)
	for _, d := range domains {
		if s, _ := d.(string); strings.TrimSpace(s) != "" {
			ws.Domains = append(ws.Domains, strings.TrimSpace(s))
		}
	}
	return ws
}

// allowsWebSearch 报告 tool_choice 是否允许调用联网搜索：没给、auto、any，或 tool 指名这个工具。
func allowsWebSearch(choice any, tool map[string]any) bool {
	if choice == nil {
		return true
	}
	tc, _ := choice.(map[string]any)
	switch tc["type"] {
	case "auto", "any":
		return true
	case "tool":
		name, _ := tc["name"].(string)
		toolName, _ := tool["name"].(string)
		return name != "" && (name == toolName || name == "web_search")
	}
	return false
}

// lastUserText 返回最后一条有文字的用户消息的文字（多个文本块用换行连接）。
func lastUserText(v any) string {
	msgs, _ := v.([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, _ := msgs[i].(map[string]any)
		if msg == nil || msg["role"] != "user" {
			continue
		}
		var texts []string
		switch c := msg["content"].(type) {
		case string:
			texts = append(texts, c)
		case []any:
			for _, b := range c {
				if block, _ := b.(map[string]any); block != nil && block["type"] == "text" {
					text, _ := block["text"].(string)
					texts = append(texts, text)
				}
			}
		}
		if text := strings.TrimSpace(strings.Join(texts, "\n")); text != "" {
			return text
		}
	}
	return ""
}

// groundingResponse 是搜索请求的 Gemini 响应里用到的字段。
type groundingResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason      string             `json:"finishReason"`
		GroundingMetadata *groundingMetadata `json:"groundingMetadata"`
	} `json:"candidates"`
	UsageMetadata  *geminiUsage `json:"usageMetadata"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

// groundingMetadata 是搜索结果：实际搜的词、来源（groundingChunks，链接是跳转链接、标题是域名）和逐句引用
// （groundingSupports：segment 按 UTF-8 字节计位置，相对于 partIndex 指的 part，2026-11-29 实测）。
type groundingMetadata struct {
	WebSearchQueries []string `json:"webSearchQueries"`
	GroundingChunks  []struct {
		Web *struct {
			URI   string `json:"uri"`
			Title string `json:"title"`
		} `json:"web"`
	} `json:"groundingChunks"`
	GroundingSupports []groundingSupport `json:"groundingSupports"`
}

type groundingSupport struct {
	Segment               groundingSegment `json:"segment"`
	GroundingChunkIndices []int            `json:"groundingChunkIndices"`
}

type groundingSegment struct {
	PartIndex  int    `json:"partIndex"`
	StartIndex int    `json:"startIndex"`
	EndIndex   int    `json:"endIndex"`
	Text       string `json:"text"`
}

// citedTextLimit 是引用里 cited_text 的最大字符数（Messages 的引用最多给 150 个字符）。
const citedTextLimit = 150

// WebSearchResult 是一次搜索的上游结果，转成 Messages 响应（JSON 或流式事件）。
type WebSearchResult struct {
	g     groundingResponse
	model string
	query string
	links map[string]string // 跳转链接 → 真实地址
}

// ParseWebSearch 解析搜索请求的 Gemini 响应。model 原样回传客户端请求的模型名，query 是发给上游的搜索词
// （上游没报实际搜的词时用它）。
func ParseWebSearch(raw []byte, model, query string) (*WebSearchResult, error) {
	res := &WebSearchResult{model: model, query: query}
	if err := json.Unmarshal(raw, &res.g); err != nil {
		return nil, err
	}
	return res, nil
}

func (res *WebSearchResult) grounding() *groundingMetadata {
	if len(res.g.Candidates) == 0 || res.g.Candidates[0].GroundingMetadata == nil {
		return &groundingMetadata{}
	}
	return res.g.Candidates[0].GroundingMetadata
}

// Links 返回来源的链接（去重）。
func (res *WebSearchResult) Links() []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range res.grounding().GroundingChunks {
		if c.Web != nil && c.Web.URI != "" && !seen[c.Web.URI] {
			seen[c.Web.URI] = true
			out = append(out, c.Web.URI)
		}
	}
	return out
}

// Resolve 设置跳转链接的真实地址（Links 里的链接 → 真实地址），没有的保留原链接。
func (res *WebSearchResult) Resolve(links map[string]string) { res.links = links }

// source 是一个来源：标题和链接（解析过跳转的）。没有网页信息的来源 url 为空。
type source struct{ title, url string }

// sources 按 groundingChunks 的下标返回来源。上游给的标题只是域名，没有时用链接的主机名。
func (res *WebSearchResult) sources() []source {
	chunks := res.grounding().GroundingChunks
	out := make([]source, len(chunks))
	for i, c := range chunks {
		if c.Web == nil || c.Web.URI == "" {
			continue
		}
		link := c.Web.URI
		if target, ok := res.links[link]; ok {
			link = target
		}
		title := c.Web.Title
		if title == "" {
			if u, err := url.Parse(link); err == nil {
				title = u.Hostname()
			}
		}
		out[i] = source{title: title, url: link}
	}
	return out
}

// searchedQuery 返回 server_tool_use 里的搜索词：上游实际搜的第一个词，没有时用发出的搜索词。
func (res *WebSearchResult) searchedQuery() string {
	for _, q := range res.grounding().WebSearchQueries {
		if q = strings.TrimSpace(q); q != "" {
			return q
		}
	}
	return res.query
}

// content 生成消息的内容块：server_tool_use、web_search_tool_result 和正文（按 groundingSupports 切成带引用和
// 不带引用的文本块），以及 stop_reason。
func (res *WebSearchResult) content() ([]map[string]any, string) {
	id := "srvtoolu_01" + randomBase58(22)
	sources := res.sources()
	results := []any{}
	seen := map[string]bool{}
	for _, s := range sources {
		if s.url == "" || seen[s.url] {
			continue
		}
		seen[s.url] = true
		results = append(results, map[string]any{"type": "web_search_result", "title": s.title, "url": s.url,
			"encrypted_content": "", "page_age": nil})
	}
	blocks := []map[string]any{
		{"type": "server_tool_use", "id": id, "name": "web_search", "input": map[string]any{"query": res.searchedQuery()}},
		{"type": "web_search_tool_result", "tool_use_id": id, "content": results},
	}

	finish := ""
	if len(res.g.Candidates) == 0 {
		if res.g.PromptFeedback != nil && res.g.PromptFeedback.BlockReason != "" {
			finish = "SAFETY"
		}
		return blocks, stopReason(finish, false)
	}
	cand := res.g.Candidates[0]
	finish = cand.FinishReason
	// 正文是非思考的文本 part 连起来；base 是每个 part 在正文里的起点，不是正文的 part 为 -1。
	var text strings.Builder
	base := make([]int, len(cand.Content.Parts))
	for i, p := range cand.Content.Parts {
		base[i] = -1
		if !p.Thought && p.FunctionCall == nil && p.Text != "" {
			base[i] = text.Len()
			text.WriteString(p.Text)
		}
	}
	full := text.String()
	plain := func(t string) {
		if t == "" {
			return
		}
		if n := len(blocks); n > 0 && blocks[n-1]["type"] == "text" && blocks[n-1]["citations"] == nil {
			blocks[n-1]["text"] = blocks[n-1]["text"].(string) + t
			return
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": t})
	}
	pos := 0
	for _, s := range res.grounding().GroundingSupports {
		start, end, ok := locateSegment(full, base, s.Segment, pos)
		if !ok || end <= pos {
			continue
		}
		start = max(start, pos)
		plain(full[pos:start])
		cited := full[start:end]
		if cites := citations(cited, s.GroundingChunkIndices, sources); len(cites) > 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": cited, "citations": cites})
		} else {
			plain(cited)
		}
		pos = end
	}
	plain(full[pos:])
	return blocks, stopReason(finish, false)
}

// locateSegment 找出引用片段在正文里的字节范围：先按 partIndex 和起止位置，对不上 segment.text 时在 from 之后
// （再不行从头）找 segment.text。找不到或不在字符边界上时 ok 为 false。
func locateSegment(full string, base []int, seg groundingSegment, from int) (start, end int, ok bool) {
	boundary := func(i int) bool { return i == len(full) || utf8.RuneStart(full[i]) }
	if seg.PartIndex >= 0 && seg.PartIndex < len(base) && base[seg.PartIndex] >= 0 {
		start, end = base[seg.PartIndex]+seg.StartIndex, base[seg.PartIndex]+seg.EndIndex
		if start >= 0 && start < end && end <= len(full) && boundary(start) && boundary(end) &&
			(seg.Text == "" || full[start:end] == seg.Text) {
			return start, end, true
		}
	}
	if seg.Text == "" {
		return 0, 0, false
	}
	if i := strings.Index(full[from:], seg.Text); i >= 0 {
		return from + i, from + i + len(seg.Text), true
	}
	if i := strings.Index(full, seg.Text); i >= 0 {
		return i, i + len(seg.Text), true
	}
	return 0, 0, false
}

// citations 生成一个片段的引用：每个来源（去重）一条 web_search_result_location。
func citations(cited string, indices []int, sources []source) []any {
	var out []any
	seen := map[string]bool{}
	text := cited
	if r := []rune(cited); len(r) > citedTextLimit {
		text = string(r[:citedTextLimit])
	}
	for _, i := range indices {
		if i < 0 || i >= len(sources) || sources[i].url == "" || seen[sources[i].url] {
			continue
		}
		seen[sources[i].url] = true
		out = append(out, map[string]any{"type": "web_search_result_location", "cited_text": text,
			"url": sources[i].url, "title": sources[i].title, "encrypted_index": ""})
	}
	return out
}

// usage 是消息的用量，带一次服务端搜索。
func (res *WebSearchResult) usage() Usage {
	u := usageFrom(res.g.UsageMetadata)
	u.ServerToolUse = &ServerToolUsage{WebSearchRequests: 1}
	return u
}

// JSON 返回非流式的 Messages 响应。
func (res *WebSearchResult) JSON() ([]byte, error) {
	content, stop := res.content()
	return json.Marshal(map[string]any{
		"id":            NewMessageID(),
		"type":          "message",
		"role":          "assistant",
		"model":         res.model,
		"content":       content,
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage":         res.usage(),
	})
}

// Stream 把结果按 Messages 的流式事件写给客户端（上游是非流式，结果一次给出）。返回写客户端时的错误。
func (res *WebSearchResult) Stream(w io.Writer, flush func()) error {
	s := NewStreamer(w, flush, res.model)
	content, stop := res.content()
	u := res.usage()
	s.event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": NewMessageID(), "type": "message", "role": "assistant", "model": res.model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": u.InputTokens, "cache_read_input_tokens": u.CacheReadInputTokens,
			"cache_creation_input_tokens": 0, "output_tokens": 0},
	}})
	for i, b := range content {
		start := b
		switch b["type"] {
		case "server_tool_use":
			start = map[string]any{"type": "server_tool_use", "id": b["id"], "name": b["name"], "input": map[string]any{}}
		case "text":
			start = map[string]any{"type": "text", "text": ""}
			if b["citations"] != nil {
				start["citations"] = []any{}
			}
		}
		s.event("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": start})
		delta := func(d map[string]any) {
			s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": d})
		}
		switch b["type"] {
		case "server_tool_use":
			input, _ := json.Marshal(b["input"])
			delta(map[string]any{"type": "input_json_delta", "partial_json": string(input)})
		case "text":
			cites, _ := b["citations"].([]any)
			for _, c := range cites {
				delta(map[string]any{"type": "citations_delta", "citation": c})
			}
			delta(map[string]any{"type": "text_delta", "text": b["text"]})
		}
		s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	s.event("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"input_tokens": u.InputTokens, "cache_read_input_tokens": u.CacheReadInputTokens,
			"cache_creation_input_tokens": 0, "output_tokens": u.OutputTokens, "server_tool_use": u.ServerToolUse}})
	s.event("message_stop", map[string]any{"type": "message_stop"})
	return s.Err()
}

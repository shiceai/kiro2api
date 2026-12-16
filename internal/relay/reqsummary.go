package relay

import (
	"encoding/json"
	"sort"
	"unicode/utf8"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/store"
)

// 失败请求的结构摘要（store.UsageRequestSummary）：从客户端的 Messages 请求里数出轮数、文字长度、图片、工具和
// 生成参数，不含任何文字内容，默认对每个上游返回了错误的请求都记，排查上游为什么拒绝。

// summarizeRequest 数出 req 的结构，bytes 是发给上游的请求体的字节数。
func summarizeRequest(req *kiro.MessagesRequest, bytes int) *store.UsageRequestSummary {
	s := &store.UsageRequestSummary{Bytes: bytes}
	if req == nil {
		return s
	}
	media := map[string]*store.UsageMedia{}
	s.Turns = len(req.Messages)
	for _, m := range req.Messages {
		if m.Role != "" {
			if s.Roles == nil {
				s.Roles = map[string]int{}
			}
			s.Roles[m.Role]++
		}
		for _, b := range m.Content {
			countBlock(s, media, b)
		}
	}
	for _, b := range req.System {
		s.SystemChars += utf8.RuneCountInString(b.Text)
	}
	mts := make([]string, 0, len(media))
	for mt := range media {
		mts = append(mts, mt)
	}
	sort.Strings(mts)
	for _, mt := range mts {
		s.Media = append(s.Media, *media[mt])
	}
	for _, t := range req.Tools {
		if t.Type == "" || t.Type == "custom" {
			s.Tools++
		} else {
			s.OtherTools = append(s.OtherTools, t.Type)
		}
	}
	sort.Strings(s.OtherTools)
	g := map[string]any{}
	if req.MaxTokens > 0 {
		g["max_tokens"] = req.MaxTokens
	}
	if t := req.Thinking; t != nil {
		th := map[string]any{"type": t.Type}
		if t.BudgetTokens > 0 {
			th["budget_tokens"] = t.BudgetTokens
		}
		g["thinking"] = th
	}
	if c := req.OutputConfig; c != nil && c.Effort != "" {
		g["effort"] = c.Effort
	}
	if len(g) > 0 {
		s.Generation = g
	}
	return s
}

// countBlock 把一个内容块计入摘要：文字、思考、工具参数和工具结果的字符数，图片和文档（按媒体类型），工具调用和结果的个数。
func countBlock(s *store.UsageRequestSummary, media map[string]*store.UsageMedia, b kiro.Block) {
	s.TextChars += utf8.RuneCountInString(b.Text) + utf8.RuneCountInString(b.Thinking)
	switch b.Type {
	case "image", "document":
		mt := "unknown"
		if b.Source != nil && b.Source.MediaType != "" {
			mt = b.Source.MediaType
		}
		if media[mt] == nil {
			media[mt] = &store.UsageMedia{MimeType: mt}
		}
		m := media[mt]
		if b.Source != nil && b.Source.Type == "base64" {
			m.Count++
			m.Bytes += len(b.Source.Data) * 3 / 4 // base64 解码后的大小
		} else {
			m.Files++
		}
	case "tool_use":
		s.FunctionCalls++
		s.TextChars += utf8.RuneCount(b.Input)
	case "tool_result":
		s.FunctionResponses++
		countToolResult(s, media, b.ResultContent)
	}
}

// countToolResult 把工具结果计入摘要：字符串计字数；内容块数组（文字、图片、文档）逐块计，图片、文档计进媒体，
// 不按原文计进文字（base64 截图按原文会算出上百万字）。
func countToolResult(s *store.UsageRequestSummary, media map[string]*store.UsageMedia, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		s.TextChars += utf8.RuneCountInString(text)
		return
	}
	var blocks []kiro.Block
	if json.Unmarshal(raw, &blocks) == nil {
		for _, b := range blocks {
			countBlock(s, media, b)
		}
	}
}

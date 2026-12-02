package server

import (
	"io"
	"log/slog"
	"net/http"

	"github.com/shiceai/kiro2api/internal/anthropic"
	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/relay"
)

// 联网搜索（Anthropic 入站）：Claude Code 的 WebSearch 工具发的单独搜索请求（见 anthropic.Request.WebSearch）
// 交给上游的搜索模型，结果转成 Messages 的服务端工具格式。请求处理设置里的开关关掉时按普通请求处理（去掉搜索工具）。
// 上游只用非流式：客户端要流式时整段结果按流式事件一次写出，用量按假流式记。

// webSearchRequest 把生成请求改成联网搜索：请求体换成搜索请求，模型由执行层换成目录里的搜索模型
// （用量里的请求模型仍是客户端的）。
func webSearchRequest(req *relay.Request, in *anthropic.Request) {
	req.Body = antigravity.WebSearchRequest(in.WebSearch.Query, in.WebSearch.Domains)
	req.WebSearchQuery = in.WebSearch.Query
	req.FakeStream = in.Stream
	req.Stream = false
}

// writeWebSearch 读搜索结果，经所用账号的代理把来源的跳转链接换成真实地址，按客户端要的形态写回。
func writeWebSearch(w http.ResponseWriter, r *http.Request, resp *relay.Response, in *anthropic.Request) {
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, anthropic.ErrorBody(http.StatusBadGateway, "read upstream response: "+err.Error()))
		return
	}
	res, err := anthropic.ParseWebSearch(raw, in.Model, in.WebSearch.Query)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, anthropic.ErrorBody(http.StatusBadGateway, "invalid upstream response"))
		return
	}
	links := res.Links()
	resolved := resp.ResolveGroundingRedirects(r.Context(), links)
	res.Resolve(resolved)
	slog.DebugContext(r.Context(), "联网搜索", "sources", len(links), "resolved", len(resolved))
	if !in.Stream {
		out, err := res.JSON()
		if err != nil {
			writeJSON(w, http.StatusBadGateway, anthropic.ErrorBody(http.StatusBadGateway, "invalid upstream response"))
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	startSSE(w)
	_ = res.Stream(w, func() { flush(w) })
}

package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/kiro2api/internal/openai"
	"github.com/shiceai/kiro2api/internal/relay"
	"github.com/shiceai/kiro2api/internal/store"
)

// OpenAI Chat Completions 入站：/v1/chat/completions（模型列表见 models.go）。请求转成 Messages 交给执行层
// （选号、换号、会话粘性、用量记录等都复用），响应再转回 OpenAI 格式（转换见 internal/openai）。

// readOpenAIRequest 读取并转换 Chat Completions 请求体，失败时已写回 413 或 400；超过上限时另记一条用量。
func (s *Service) readOpenAIRequest(w http.ResponseWriter, r *http.Request, start time.Time) (*openai.Request, bool) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		s.recordTooLarge(r, body, start, msg)
		inboundError(w, r, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	req, err := openai.ParseRequest(body)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if len(req.Dropped) > 0 {
		slog.DebugContext(r.Context(), "Chat Completions 请求里有上游不支持的内容，已去掉", "dropped", req.Dropped)
	}
	return req, true
}

// handleChatCompletions 处理 POST /v1/chat/completions。
func (s *Service) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	in, ok := s.readOpenAIRequest(w, r, start)
	if !ok {
		return
	}
	model := s.resolveModel(in.Model)
	in.Messages.Model = model
	req := inboundRequest(r, in.Model, in.Stream)
	req.Messages = in.Messages
	if req.Session == "" && in.PromptCacheKey != "" {
		// OpenAI 官方的缓存路由字段：同一个 key 的请求共享缓存，正好用来认对话。会话头优先。
		req.Session, req.SessionSource = in.PromptCacheKey, store.SessionPromptCacheKey
	}
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
			relay.KindModelNotAllowed, "model "+model+" is not allowed for this API key")
		modelNotAllowed(w, r, model)
		return
	}
	if s.quotaExceeded(w, r, req, start) {
		return
	}
	resp, err := s.relay.Generate(r.Context(), req)
	if err != nil {
		writeRelayError(w, r, err, model, in.Stream)
		return
	}
	defer resp.Close()

	if !in.Stream {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "read upstream response: "+err.Error())
			return
		}
		out, err := openai.ConvertResponse(raw, in.Model)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "invalid upstream response")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	out := newSSEWriter(w, openaiPing)
	defer out.Close()
	convertStream(resp.Body, openai.NewStreamer(out, in.Model, in.IncludeUsage))
}

// streamConverter 把执行层的 Messages 流式事件转成另一种入站接口的流式响应（如 openai.Streamer）。
type streamConverter interface {
	// Chunk 处理一个事件（SSE data 的内容）。
	Chunk(data []byte)
	// Finish 在流正常结束时调用。
	Finish()
	// Error 在流中途出错时调用（状态码已经发出去了，写一个错误事件）。
	Error(status int, message string)
	// Err 返回写客户端时的错误（客户端断开等）。
	Err() error
}

// convertStream 逐行读执行层的 SSE，把每个 data 交给转换器；读完调 Finish，上游中途出错（太久没数据被断开、
// 推来错误帧）时调 Error。客户端断开后不再读。
func convertStream(body io.Reader, st streamConverter) {
	br := bufio.NewReaderSize(body, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data: ")); ok {
			st.Chunk(data)
		}
		if st.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			st.Finish()
		} else if re := relay.StreamFailure(err); re != nil {
			st.Error(re.Status, re.Message)
		}
		return
	}
}

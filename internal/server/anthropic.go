package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tidwall/gjson"

	"github.com/shiceai/kiro2api/internal/anthropic"
	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/relay"
)

// Anthropic Messages 入站：/v1/messages、/v1/messages/count_tokens、/v1/models。请求交给执行层（选号、换号、
// 会话粘性、用量记录），执行层返回的已经是 Messages 格式（转换见 internal/kiro），原样转发。

// readMessagesRequest 读取并解析 Messages 请求体，失败时已写回 413 或 400。record 为真（生成请求）时，超过上限的
// 也记一条用量（见 recordTooLarge）；计数请求不记。
func (s *Service) readMessagesRequest(w http.ResponseWriter, r *http.Request, start time.Time, record bool) (*kiro.MessagesRequest, bool) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		if record {
			s.recordTooLarge(r, body, start, msg)
		}
		inboundError(w, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	req, err := kiro.ParseMessagesRequest(body)
	if err != nil {
		inboundError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if strings.TrimSpace(req.Model) == "" {
		inboundError(w, http.StatusBadRequest, "model: field required")
		return nil, false
	}
	return req, true
}

// recordTooLarge 给超过上限的生成请求记一条用量，用量页能看到，不用翻日志。请求体没读完，模型和是否流式从读到的部分里
// 尽量取（这两个字段排在大段内容后面时取不到）；大小取 Content-Length（分块上传时没有），写在说明里。
func (s *Service) recordTooLarge(r *http.Request, partial []byte, start time.Time, msg string) {
	req := inboundRequest(r, gjson.GetBytes(partial, "model").String(), gjson.GetBytes(partial, "stream").Bool())
	if r.ContentLength > 0 {
		msg += fmt.Sprintf(" (%.1f MiB)", float64(r.ContentLength)/(1<<20))
	}
	s.relay.RecordRejected(r.Context(), req, start, http.StatusRequestEntityTooLarge, relay.KindRequestTooLarge, msg)
}

// handleMessages 处理 POST /v1/messages。
func (s *Service) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	in, ok := s.readMessagesRequest(w, r, start, true)
	if !ok {
		return
	}
	requested := in.Model
	model := s.resolveModel(requested)
	in.Model = model
	req := inboundRequest(r, requested, in.Stream)
	req.Messages = in
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
			relay.KindModelNotAllowed, "model "+model+" is not allowed for this API key")
		modelNotAllowed(w, model)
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
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	streamMessages(w, resp.Body)
}

// streamMessages 把执行层的 SSE 逐块转发给客户端，每块立即 flush，上游太久没数据时补 ping（见 sseWriter）；
// 上游中途出错（太久没数据被断开、推来错误帧）时状态码已经发出去了，补一个 Messages 的 error 事件。
func streamMessages(w http.ResponseWriter, body io.Reader) {
	out := newSSEWriter(w, anthropicPing)
	defer out.Close()
	buf := make([]byte, 16<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if werr := out.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if re := relay.StreamFailure(err); re != nil {
				raw, _ := json.Marshal(anthropic.ErrorBody(re.Status, re.Message))
				_ = out.Write(fmt.Appendf(nil, "event: error\ndata: %s\n\n", raw))
			}
			return
		}
	}
}

// handleMessagesCountTokens 处理 POST /v1/messages/count_tokens：本地估算（上游没有计数接口），按发给上游的转换规则数文字。
func (s *Service) handleMessagesCountTokens(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readMessagesRequest(w, r, time.Now(), false)
	if !ok {
		return
	}
	model := s.resolveModel(in.Model)
	in.Model = model
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, model)
		return
	}
	n, err := kiro.CountTokens(in)
	if err != nil {
		inboundError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": n})
}

// listModels 返回对外列出的模型（Anthropic 格式）：Claude 模型用官方写法（claude-opus-5-5），其它模型用 Kiro 的 ID；
// Key 限定了分组时只列这些分组的账号支持的，Key 限制了模型时只列允许的；设置里隐藏的模型不列（见 modellist.go，
// 两种写法都能隐藏，按名字照样能调用）；打开"列出自定义别名"时，能用的自定义别名排在后面，显示名就是别名（见 aliasModels）。
func (s *Service) listModels(w http.ResponseWriter, r *http.Request) {
	key := apiKeyFromContext(r.Context())
	scope := keyScope(r.Context())
	listed := s.relay.Models(scope)
	models := make([]map[string]any, 0, len(listed))
	for _, m := range listed {
		id := kiro.OfficialModelID(m.ID)
		if s.hidden.hides(m.ID) || s.hidden.hides(id) || !keyAllowsModel(key, id) {
			continue
		}
		models = append(models, anthropic.ModelRecord(id, m.Name))
	}
	if s.listAliases.Load() {
		for _, a := range s.aliasModels(scope, func(m string) bool { return keyAllowsModel(key, m) }) {
			if !s.hidden.hides(a.ID) {
				models = append(models, anthropic.ModelRecord(a.ID, a.ID))
			}
		}
	}
	writeJSON(w, http.StatusOK, anthropic.ModelList(models))
}

// getModel 返回单个模型记录：模型名按别名和 Kiro 的写法解析，返回的 id 和模型列表里的一致（Claude 用官方写法）。
func (s *Service) getModel(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "*")
	model := s.resolveModel(name)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, name)
		return
	}
	if m, ok := s.relay.LookupModel(r.Context(), keyScope(r.Context()), model); ok {
		writeJSON(w, http.StatusOK, anthropic.ModelRecord(kiro.OfficialModelID(m.ID), m.Name))
		return
	}
	inboundError(w, http.StatusNotFound, "model not found: "+name)
}

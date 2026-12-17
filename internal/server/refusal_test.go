package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shiceai/kiro2api/internal/mockupstream"
	"github.com/shiceai/kiro2api/internal/store"
	"github.com/tidwall/gjson"
)

// 拒答：上游内容过滤时回 200、结束原因 refusal，带官方格式的 stop_details；用量记录算成功，记下结束原因和类别，
// 输出前的拒答不计费（单价照常记）；用量页的统计里有拒答次数，状态筛选能只看拒答。
func TestRefusal(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, "ksk_refuse")
	auth := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"k"}`)}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/claude-sonnet-4.5", nil, `{"input":1,"output":2}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("设价：%d %s", resp.StatusCode, readBody(resp))
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("正常请求：%d %s", resp.StatusCode, readBody(resp))
	}

	up.Script("ksk_refuse", mockupstream.Refusal)
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("refuse me"))
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || gjson.Get(body, "stop_reason").String() != "refusal" ||
		gjson.Get(body, "stop_details.category").String() != "cyber" || len(gjson.Get(body, "content").Array()) != 0 {
		t.Fatalf("拒答响应：%d %s", resp.StatusCode, body)
	}

	logs := waitUsage(t, st, 2)
	rec := logs[0] // 按 id 倒序，最新的是拒答
	var d store.UsageDetail
	if err := json.Unmarshal(rec.Detail, &d); err != nil {
		t.Fatal(err)
	}
	if rec.StatusCode != http.StatusOK || rec.OutputTokens != 0 || rec.CostNanos == nil || *rec.CostNanos != 0 || rec.Credits != nil ||
		d.StopReason != "refusal" || d.Refusal == nil || d.Refusal.Category != "cyber" || d.Cost == nil || !d.Cost.Refusal || d.Cost.Input == 0 {
		t.Fatalf("拒答记录：%+v %s", rec.UsageRecord, rec.Detail)
	}
	if logs[1].CostNanos == nil || *logs[1].CostNanos == 0 {
		t.Fatalf("正常请求应计费：%+v", logs[1].UsageRecord)
	}

	since := time.Now().Add(-time.Hour).UnixMilli()
	var v struct {
		Summary store.UsageSummary `json:"summary"`
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/summary?since=%d", since), nil, ""), &v)
	if v.Summary.Requests != 2 || v.Summary.Successes != 2 || v.Summary.Refusals != 1 {
		t.Fatalf("统计：%+v", v.Summary)
	}
	var list struct {
		Records []store.UsageLog `json:"records"`
		Total   int64            `json:"total"`
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs?since=%d&status=refusal", since), nil, ""), &list)
	if list.Total != 1 || len(list.Records) != 1 || list.Records[0].ID != rec.ID {
		t.Fatalf("按拒答筛选：%+v", list)
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs?since=%d&status=success", since), nil, ""), &list)
	if list.Total != 2 {
		t.Fatalf("拒答也算成功：%d", list.Total)
	}
}

// 生成中途的内容策略拦截（CONTENT_POLICY_BLOCKED）按拒答回给客户端：Messages 是 200、stop_reason refusal，OpenAI 是
// finish_reason content_filter；不换号、不冷却账号，用量记成功并记下上游原始的结束原因。
func TestPolicyBlocked(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, "ksk_block")
	auth := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"k"}`)}

	up.Script("ksk_block", mockupstream.PolicyBlocked, mockupstream.PolicyBlocked)
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("block me"))
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || gjson.Get(body, "stop_reason").String() != "refusal" || gjson.Get(body, "content.0.text").String() == "" {
		t.Fatalf("Messages：%d %s", resp.StatusCode, body)
	}
	resp = doReq(t, srv, http.MethodPost, "/v1/chat/completions", auth, `{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"block me again"}]}`) // 内容不同，不算原样重发
	body = readBody(resp)
	if resp.StatusCode != http.StatusOK || gjson.Get(body, "choices.0.finish_reason").String() != "content_filter" {
		t.Fatalf("Chat Completions：%d %s", resp.StatusCode, body)
	}
	// 账号没被冷却：下一个请求照常。
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("拦截后的请求：%d %s", resp.StatusCode, readBody(resp))
	}

	logs := waitUsage(t, st, 3)
	for _, rec := range logs[1:] {
		var d store.UsageDetail
		if err := json.Unmarshal(rec.Detail, &d); err != nil {
			t.Fatal(err)
		}
		if rec.StatusCode != http.StatusOK || d.StopReason != "refusal" || d.UpstreamStopReason != "CONTENT_POLICY_BLOCKED" || len(d.Attempts) != 1 {
			t.Fatalf("拦截记录：%+v %s", rec.UsageRecord, rec.Detail)
		}
	}
}

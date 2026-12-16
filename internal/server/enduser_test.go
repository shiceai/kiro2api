package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shiceai/kiro2api/internal/mockupstream"
	"github.com/shiceai/kiro2api/internal/store"
)

// 下游用户：X-End-User 请求头记进用量，用量页能按它筛选；没替换掉的占位符（{user_id}）当作没带。
func TestEndUser(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, "ksk_end_user")
	key := createTestKey(t, srv, `{"name":"k"}`)
	for _, v := range []string{"42", "{user_id}", ""} {
		h := map[string]string{"x-api-key": key}
		if v != "" {
			h["X-End-User"] = v
		}
		if resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, messagesBody("hi")); resp.StatusCode != http.StatusOK {
			t.Fatalf("请求：%d %s", resp.StatusCode, readBody(resp))
		}
	}
	logs := waitUsage(t, st, 3)
	if logs[2].EndUser != "42" || logs[1].EndUser != "" || logs[0].EndUser != "" {
		t.Fatalf("下游用户：%q %q %q", logs[2].EndUser, logs[1].EndUser, logs[0].EndUser)
	}
	var list struct {
		Records []store.UsageLog `json:"records"`
		Total   int64            `json:"total"`
	}
	since := time.Now().Add(-time.Hour).UnixMilli()
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs?since=%d&end_user=42", since), nil, ""), &list)
	if list.Total != 1 || len(list.Records) != 1 || list.Records[0].EndUser != "42" {
		t.Fatalf("按下游用户筛选：%+v", list)
	}
}

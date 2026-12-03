package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 用量口径：默认扣除 Kiro 系统提示、模拟提示缓存、不设下游倍率、credit 单价 0.02 美元；倍率、单价超出范围返回 400，只改一项时其余不变；
// 开着扣除时，请求过的模型会测出系统提示，随设置一起返回。
func TestMeteringEndpoints(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	var v meteringView
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/metering", nil, ""), &v)
	if !v.Settings.DeductSystemPrompt || !v.Settings.SimulateCache || v.Settings.DownstreamRate != 0 || v.Settings.CreditPrice != 0.02 ||
		len(v.Overheads) != 0 {
		t.Fatalf("默认值：%+v", v)
	}
	for _, body := range []string{`{"downstream_rate":-1}`, `{"downstream_rate":101}`, `{"credit_price":-0.01}`, `{"credit_price":101}`,
		`{"align_to_credit":true}`} { // 没设下游倍率时不能按 credit 对齐
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d", body, resp.StatusCode)
		}
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"downstream_rate":0.2}`), &v)
	if !v.Settings.DeductSystemPrompt || v.Settings.DownstreamRate != 0.2 || v.Settings.CreditPrice != 0.02 {
		t.Fatalf("只改倍率：%+v", v.Settings)
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"align_to_credit":true}`), &v)
	if r := v.Settings.alignRatio(); !v.Settings.AlignToCredit || r < 0.0999 || r > 0.1001 {
		t.Fatalf("设了倍率后能按 credit 对齐，比例 = 0.02 ÷ 0.2：%+v", v.Settings)
	}

	readBody(doReq(t, srv, http.MethodPost, "/v1/messages", auth,
		`{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	deadline := time.Now().Add(5 * time.Second)
	for len(v.Overheads) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/metering", nil, ""), &v)
	}
	if len(v.Overheads) != 1 || v.Overheads[0].Model != "claude-sonnet-4.5" || v.Overheads[0].Tokens <= 0 {
		t.Fatalf("请求过的模型应测出系统提示：%+v", v.Overheads)
	}

	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"deduct_system_prompt":false}`), &v)
	if v.Settings.DeductSystemPrompt || v.Settings.DownstreamRate != 0.2 || len(v.Overheads) != 1 {
		t.Fatalf("关掉扣除：%+v", v)
	}
}

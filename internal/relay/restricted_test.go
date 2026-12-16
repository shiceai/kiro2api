package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/logx"
	"github.com/shiceai/kiro2api/internal/mockupstream"
)

// 账号的模型访问受限：不当拒答回给客户端，换到 b 拿到完整结果（流式、非流式都一样）；a 的这个模型冷却，马上刷新 a 的
// 模型目录（受限后目录里没有这个模型了），发一次告警；用量记成功，第一次尝试记 model_restricted。
func TestModelRestrictedRetries(t *testing.T) {
	for _, stream := range []bool{true, false} {
		e := newEnv(t, "a", "b")
		e.setCatalog("a", "m1", "x1")
		e.setCatalog("b", "m1", "x1")
		e.up.SetCatalog("a", "x1") // 受限后上游的目录里只剩其它厂商的模型
		var mu sync.Mutex
		var events []Event
		e.relay.SetEventHandler(func(ev Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, ev)
		})
		e.up.Script("a", mockupstream.ModelRestricted)

		resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-restricted"), Request{Messages: messages("m1"), Stream: stream})
		if err != nil {
			t.Fatalf("stream=%v：%v", stream, err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Close()
		if served := e.account(resp.call.lease.Account.ID); err != nil || served != "b" || !strings.Contains(string(got), "from b (") ||
			strings.Contains(string(got), "refusal") {
			t.Fatalf("stream=%v：应换到 b，实际 %s %v %q", stream, served, err, got)
		}
		if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 1 || cds[0].Model != "m1" || cds[0].Reason != string(kiro.KindModelRestricted) {
			t.Fatalf("stream=%v：a 的 m1 应冷却：%+v", stream, cds)
		}
		rec, d := e.usageByRequest("r-restricted") // 关闭 relay，等后台的目录刷新做完
		if rec.StatusCode != http.StatusOK || len(d.Attempts) != 2 || d.Attempts[0].Result != string(kiro.KindModelRestricted) ||
			d.Attempts[1].Result != "success" || d.StopReason == "refusal" {
			t.Fatalf("stream=%v：用量：status %d %+v", stream, rec.StatusCode, d)
		}
		a, err := e.store.GetAccount(context.Background(), e.enc, e.ids["a"])
		if err != nil {
			t.Fatal(err)
		}
		var models []kiro.ModelInfo
		_ = json.Unmarshal([]byte(a.ModelsJSON), &models)
		if len(models) != 1 || models[0].ID != "x1" {
			t.Fatalf("stream=%v：a 的目录应已刷新：%s", stream, a.ModelsJSON)
		}
		mu.Lock()
		if len(events) != 1 || events[0].Type != EventModelRestricted || events[0].AccountID != e.ids["a"] || events[0].Model != "m1" {
			t.Fatalf("stream=%v：告警：%+v", stream, events)
		}
		mu.Unlock()
	}
}

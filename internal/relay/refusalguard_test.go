package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/logx"
	"github.com/shiceai/kiro2api/internal/mockupstream"
	"github.com/shiceai/kiro2api/internal/store"
)

func guardPolicy(user, session, account int) Policy {
	p := DefaultPolicy()
	p.RefusalUserLimit, p.RefusalSessionLimit, p.RefusalAccountLimit = user, session, account
	return p
}

// 下游用户：拒答达到上限、且占三分之一以上才暂停；拒答多但占比低（正常的大用户）不暂停。按下游用户认，没带时按 IP。
func TestRefusalGuardUser(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(5, 100, 0)
	now := time.Unix(1_800_000_000, 0)
	heavy := Request{APIKeyID: 1, EndUser: "heavy", ClientIP: "10.0.0.1"}
	for range 11 {
		g.note(heavy, 1, "m", false, p, now)
	}
	for range 5 {
		if out := g.note(heavy, 1, "m", true, p, now); len(out.paused) != 0 {
			t.Fatalf("拒答 5 次、请求 16 次，占比不到三分之一，不应暂停：%+v", out.paused)
		}
	}
	bad := Request{APIKeyID: 1, EndUser: "bad", ClientIP: "10.0.0.1"} // 同一 IP 的另一个下游用户
	var out refusalOutcome
	for range 5 {
		out = g.note(bad, 1, "m", true, p, now)
	}
	if len(out.paused) != 1 || out.paused[0].Scope != RefusalScopeUser || out.paused[0].EndUser != "bad" || out.paused[0].ClientIP != "" ||
		out.paused[0].Refusals != 5 || !out.paused[0].Until.Equal(now.Add(refusalPauseSteps[0])) {
		t.Fatalf("bad 应暂停：%+v", out.paused)
	}
	if g.active(bad, now) == nil || g.active(heavy, now) != nil {
		t.Fatal("只暂停 bad，同一 IP 的 heavy 不受影响")
	}
	if g.active(bad, now.Add(refusalPauseSteps[0])) != nil {
		t.Fatal("暂停到时应结束")
	}
	// 没带下游用户时按 IP 认。
	ip := Request{APIKeyID: 1, ClientIP: "10.0.0.2"}
	for range 5 {
		out = g.note(ip, 1, "m", true, p, now)
	}
	if len(out.paused) != 1 || out.paused[0].ClientIP != "10.0.0.2" || g.active(Request{APIKeyID: 1, ClientIP: "10.0.0.2"}, now) == nil {
		t.Fatalf("应按 IP 暂停：%+v", out.paused)
	}
	if g.active(Request{APIKeyID: 2, ClientIP: "10.0.0.2"}, now) != nil {
		t.Fatal("别的 API Key 下的同一 IP 不受影响")
	}
}

// 时间窗外的拒答不算。
func TestRefusalGuardWindow(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(3, 100, 0)
	now := time.Unix(1_800_000_000, 0)
	req := Request{APIKeyID: 1, EndUser: "u"}
	g.note(req, 1, "m", true, p, now)
	g.note(req, 1, "m", true, p, now)
	if out := g.note(req, 1, "m", true, p, now.Add(refusalCallerWindow)); len(out.paused) != 0 {
		t.Fatal("前两次已在 10 分钟外，不应暂停")
	}
}

// 会话：同一对话拒答达到上限时暂停这个对话，同一用户的其它对话照常；会话按用户分开。
func TestRefusalGuardSession(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(100, 3, 0)
	now := time.Unix(1_800_000_000, 0)
	s1 := Request{APIKeyID: 1, EndUser: "u", Session: "s1", SessionSource: store.SessionClaudeCode}
	var out refusalOutcome
	for range 3 {
		out = g.note(s1, 1, "m", true, p, now)
	}
	if len(out.paused) != 1 || out.paused[0].Scope != RefusalScopeSession || out.paused[0].Session != "s1" {
		t.Fatalf("s1 应暂停：%+v", out.paused)
	}
	if g.active(s1, now) == nil {
		t.Fatal("s1 应在暂停中")
	}
	if g.active(Request{APIKeyID: 1, EndUser: "u", Session: "s2", SessionSource: store.SessionClaudeCode}, now) != nil {
		t.Fatal("同一用户的其它对话不受影响")
	}
	if g.active(Request{APIKeyID: 1, EndUser: "other", Session: "s1", SessionSource: store.SessionClaudeCode}, now) != nil {
		t.Fatal("别的用户的同名会话不受影响")
	}
}

// 暂停时长自动递增：暂停结束后 24 小时内再触发升一级（30 分钟、2 小时、8 小时、24 小时，之后一直 24 小时）；
// 手动解除后再触发也算再次；结束超过 24 小时没再触发，从第一级算。
func TestRefusalGuardStrikes(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(2, 100, 0)
	now := time.Unix(1_800_000_000, 0)
	req := Request{APIKeyID: 1, EndUser: "u"}
	trigger := func() RefusalPause {
		t.Helper()
		g.note(req, 1, "m", true, p, now)
		out := g.note(req, 1, "m", true, p, now)
		if len(out.paused) != 1 {
			t.Fatalf("应暂停：%+v", out)
		}
		return out.paused[0]
	}
	first := trigger()
	if first.Strikes != 1 || first.Until.Sub(now) != 30*time.Minute {
		t.Fatalf("第一次：%+v", first)
	}
	if !g.resume(first.ID, now) || g.active(req, now) != nil {
		t.Fatal("手动解除后不应在暂停中")
	}
	if g.resume(first.ID, now) {
		t.Fatal("已经解除的不应再解除一次")
	}
	second := trigger()
	if second.Strikes != 2 || second.Until.Sub(now) != 2*time.Hour || second.ID != first.ID {
		t.Fatalf("第二次应升一级：%+v", second)
	}
	prev := second
	for i, want := range []time.Duration{8 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		now = prev.Until
		next := trigger()
		if next.Strikes != i+3 || next.Until.Sub(now) != want {
			t.Fatalf("第 %d 次应暂停 %v：%+v", i+3, want, next)
		}
		prev = next
	}
	now = prev.Until.Add(refusalStrikeReset)
	if again := trigger(); again.Strikes != 1 || again.Until.Sub(now) != 30*time.Minute {
		t.Fatalf("上次暂停结束超过 24 小时，从第一级算：%+v", again)
	}
}

// 账号：30 分钟内拒答达到上限时报告一次并重新数；0 表示不按账号算。不再活跃的计数会被清掉。
func TestRefusalGuardAccountAndSweep(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(100, 100, 3)
	now := time.Unix(1_800_000_000, 0)
	for i := range 3 {
		out := g.note(Request{APIKeyID: 1, EndUser: string(rune('a' + i))}, 7, "m", true, p, now)
		if want := map[bool]int{true: 3, false: 0}[i == 2]; out.accountRefusals != want {
			t.Fatalf("第 %d 次：%+v", i+1, out)
		}
	}
	if out := g.note(Request{APIKeyID: 1, EndUser: "d"}, 7, "m", true, p, now); out.accountRefusals != 0 {
		t.Fatal("触发后应重新数")
	}
	if out := g.note(Request{APIKeyID: 1, EndUser: "e"}, 7, "m", true, guardPolicy(100, 100, 0), now); out.accountRefusals != 0 {
		t.Fatal("上限为 0 时不按账号算")
	}
	later := now.Add(refusalAccountWindow + refusalSweepInterval)
	g.note(Request{}, 0, "m", false, p, later) // 触发清理
	if len(g.users) != 0 || len(g.accounts) != 0 {
		t.Fatalf("不再活跃的计数应清掉：users %d accounts %d", len(g.users), len(g.accounts))
	}
}

// 端到端：同一对话拒答两次后被暂停，第三个请求在网关直接返回 403（带 Retry-After），记一条 refusal_guard 用量，
// 发一次告警；同一用户的另一个对话照常；管理端解除后恢复。账号层：拒答达到上限时冷却账号的全部模型。
func TestRefusalGuardGenerate(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1", "m2")
	p := e.relay.Policy()
	p.RefusalUserLimit, p.RefusalSessionLimit, p.RefusalAccountLimit = 100, 2, 3
	e.relay.SetPolicy(p)
	var mu sync.Mutex
	var events []Event
	e.relay.SetEventHandler(func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
	})
	e.up.Script("a", mockupstream.Refusal, mockupstream.Refusal, mockupstream.Refusal)
	n := 0
	req := func(session string) Request { // 每次内容不同，不算原样重发
		n++
		return Request{Messages: textMessages("m1", "hi "+strconv.Itoa(n)), APIKeyID: 1, EndUser: "u1", ClientIP: "10.0.0.1",
			Session: session, SessionSource: store.SessionHeader}
	}
	ctx := context.Background()
	for i := range 2 {
		resp, err := e.relay.Generate(ctx, req("s1"))
		if err != nil {
			t.Fatalf("第 %d 次：%v", i+1, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Close()
	}
	_, err := e.relay.Generate(logx.WithRequestID(ctx, "r-guard"), req("s1"))
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusForbidden || re.RetryAfter <= 0 {
		t.Fatalf("第三次应被暂停：%v", err)
	}
	pauses := e.relay.RefusalPauses()
	if len(pauses) != 1 || pauses[0].Scope != RefusalScopeSession || pauses[0].EndUser != "u1" {
		t.Fatalf("暂停列表：%+v", pauses)
	}
	// 同一用户的另一个对话照常（第三个脚本里的拒答），拒答累计到 3 次，账号 a 的全部模型冷却。
	resp, err := e.relay.Generate(ctx, req("s2"))
	if err != nil {
		t.Fatalf("s2 应照常：%v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	cds := e.relay.Cooldowns()[e.ids["a"]]
	if len(cds) != 2 || cds[0].Reason != KindRefusalGuard || cds[1].Reason != KindRefusalGuard {
		t.Fatalf("a 的全部模型应冷却：%+v", cds)
	}
	if !e.relay.ResumeRefusal(ctx, pauses[0].ID) || len(e.relay.RefusalPauses()) != 0 {
		t.Fatal("解除后不应还在暂停中")
	}
	mu.Lock()
	if len(events) != 2 || events[0].Type != EventRefusalGuard || events[0].Refusal == nil || events[0].Refusal.Scope != RefusalScopeSession ||
		events[1].Type != EventRefusalGuard || events[1].Refusal != nil || events[1].AccountID != e.ids["a"] || events[1].Refusals != 3 {
		t.Fatalf("告警：%+v", events)
	}
	mu.Unlock()
	rec, d := e.usageByRequest("r-guard")
	if rec.StatusCode != http.StatusForbidden || rec.EndUser != "u1" || d.Error == nil || d.Error.Kind != KindRefusalGuard {
		t.Fatalf("用量：status %d %+v", rec.StatusCode, d.Error)
	}
}

func textMessages(model, text string) *kiro.MessagesRequest {
	m := messages(model)
	m.Messages[0].Content[0].Text = text
	return m
}

// 原样重发：被拒答的内容 10 分钟内同一 Key、同一模型原样再发时拒绝；内容、模型、Key 不同的照常；没被拒答的不记。
func TestRefusalGuardResend(t *testing.T) {
	g := newRefusalGuard()
	p := guardPolicy(100, 100, 0)
	now := time.Unix(1_800_000_000, 0)
	req := func(key int64, model, text string) Request {
		return Request{Messages: textMessages(model, text), APIKeyID: key, EndUser: "u"}
	}
	g.note(req(1, "m1", "ok"), 1, "m1", false, p, now)
	if len(g.refused) != 0 {
		t.Fatal("没被拒答的不应记")
	}
	g.note(req(1, "m1", "bad"), 1, "m1", true, p, now)
	if until := g.resentUntil(req(1, "m1", "bad"), now.Add(time.Minute)); !until.Equal(now.Add(refusalResendWindow)) {
		t.Fatalf("原样重发应拒绝到 10 分钟后：%v", until)
	}
	other := req(1, "m1", "bad")
	other.EndUser = "v"
	if g.resentUntil(other, now).IsZero() {
		t.Fatal("同一 Key 下别的用户原样发也拒绝")
	}
	for _, r := range []Request{req(1, "m1", "bad!"), req(1, "m2", "bad"), req(2, "m1", "bad")} {
		if !g.resentUntil(r, now).IsZero() {
			t.Fatalf("内容、模型或 Key 不同时照常：%+v", r)
		}
	}
	if !g.resentUntil(req(1, "m1", "bad"), now.Add(refusalResendWindow)).IsZero() {
		t.Fatal("10 分钟后不再拒绝")
	}
	g.note(Request{}, 0, "m", false, p, now.Add(refusalResendWindow+refusalSweepInterval)) // 触发清理
	if len(g.refused) != 0 {
		t.Fatalf("过期的应清掉：%d", len(g.refused))
	}
}

// 端到端：被拒答的请求原样重发时在网关直接返回 403，不发往上游，记一条 refusal_guard 用量，不暂停调用方；换了内容照常。
func TestRefusalGuardResendGenerate(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1")
	e.up.Script("a", mockupstream.Refusal)
	req := func(text string) Request {
		return Request{Messages: textMessages("m1", text), APIKeyID: 1, EndUser: "u1", ClientIP: "10.0.0.1"}
	}
	ctx := context.Background()
	resp, err := e.relay.Generate(ctx, req("bad"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	_, err = e.relay.Generate(logx.WithRequestID(ctx, "r-resend"), req("bad"))
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusForbidden || !re.NoRetry || re.RetryAfter <= 0 || re.RetryAfter > refusalResendWindow ||
		re.Message != "This request was already refused by the model. Change the content before retrying." {
		t.Fatalf("原样重发应拒绝：%v", err)
	}
	if e.gen("a") != 1 {
		t.Fatalf("原样重发不应发往上游：%d", e.gen("a"))
	}
	if code, _, _, err := e.generateReq(ctx, req("good")); err != nil || code != http.StatusOK || e.gen("a") != 2 {
		t.Fatalf("换了内容应照常：%d %v", code, err)
	}
	if len(e.relay.RefusalPauses()) != 0 {
		t.Fatal("原样重发不暂停调用方")
	}
	rec, d := e.usageByRequest("r-resend")
	if rec.StatusCode != http.StatusForbidden || d.Error == nil || d.Error.Kind != KindRefusalGuard {
		t.Fatalf("用量：status %d %+v", rec.StatusCode, d.Error)
	}
}

// 关闭拒答保护时不计数、不拦，已有的暂停清掉；模型访问受限、内部请求（Key ID ≤ 0）不算拒答。
func TestRefusalGuardOff(t *testing.T) {
	e := newEnv(t, "a")
	p := e.relay.Policy()
	p.RefusalSessionLimit = 1
	e.relay.SetPolicy(p)
	cfg := e.relay.config()
	acct := e.relay.Accounts()[0]
	refusal := &kiro.Usage{StopReason: "refusal"}
	r := Request{APIKeyID: 1, EndUser: "u", Session: "s", SessionSource: store.SessionHeader}
	e.relay.noteRefusal(context.Background(), cfg, Request{APIKeyID: 0, EndUser: "u", Session: "s"}, acct, "m1", refusal)
	e.relay.noteRefusal(context.Background(), cfg, r, acct, "m1", &kiro.Usage{StopReason: "refusal",
		RefusalExplanation: "Your access to this model is restricted."})
	if len(e.relay.RefusalPauses()) != 0 {
		t.Fatal("内部请求、模型访问受限不应算拒答")
	}
	e.relay.noteRefusal(context.Background(), cfg, r, acct, "m1", refusal)
	if len(e.relay.RefusalPauses()) != 1 {
		t.Fatal("应暂停")
	}
	p.RefusalGuard = false
	e.relay.SetPolicy(p)
	if len(e.relay.RefusalPauses()) != 0 || e.relay.rejectIfRefusing(context.Background(), e.relay.config(), r, time.Now()) != nil {
		t.Fatal("关闭后不应再拦")
	}
}

// 存盘读回：暂停中、暂停结束不到 24 小时的调用方连同第几次读回，接着升级；没过期的被拒内容读回后照样拦；
// 结束超过 24 小时的不存；读回后删掉文件；拒答保护关着时不读；文件不存在不算错。
func TestRefusalGuardSaveLoad(t *testing.T) {
	now := time.Now()
	e := newEnv(t, "a")
	g := e.relay.guard
	user := Request{APIKeyID: 1, EndUser: "u", Messages: textMessages("m1", "bad")}
	g.note(user, 1, "m1", true, guardPolicy(2, 100, 0), now)
	g.note(user, 1, "m1", true, guardPolicy(2, 100, 0), now)
	sess := Request{APIKeyID: 1, EndUser: "v", Session: "s1", SessionSource: store.SessionHeader}
	g.note(sess, 1, "m1", true, guardPolicy(100, 2, 0), now)
	g.note(sess, 1, "m1", true, guardPolicy(100, 2, 0), now)
	old := Request{APIKeyID: 1, EndUser: "old"}
	g.note(old, 1, "m1", true, guardPolicy(2, 100, 0), now.Add(-50*time.Hour))
	g.note(old, 1, "m1", true, guardPolicy(2, 100, 0), now.Add(-50*time.Hour))

	path := filepath.Join(t.TempDir(), "guard.json")
	if n, err := e.relay.SaveRefusalGuard(path); err != nil || n != 2 {
		t.Fatalf("存盘：%d %v", n, err)
	}
	e2 := newEnv(t, "a")
	if n, err := e2.relay.LoadRefusalGuard(path); err != nil || n != 2 {
		t.Fatalf("读回：%d %v", n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("读回后应删掉文件：%v", err)
	}
	g2 := e2.relay.guard
	if p := g2.active(user, now); p == nil || p.Scope != RefusalScopeUser || p.Strikes != 1 {
		t.Fatalf("用户暂停应读回：%+v", p)
	}
	if p := g2.active(sess, now); p == nil || p.Scope != RefusalScopeSession || p.Session != "s1" {
		t.Fatalf("对话暂停应读回：%+v", p)
	}
	if len(g2.users) != 1 {
		t.Fatalf("结束超过 24 小时的不应存：%d", len(g2.users))
	}
	if g2.resentUntil(user, now).IsZero() {
		t.Fatal("在拦的被拒内容应读回")
	}
	// 读回后接着升级：解除后再触发是第 2 次。
	if !g2.resume(g2.active(user, now).ID, now) {
		t.Fatal("应能解除")
	}
	g2.note(user, 1, "m1", true, guardPolicy(2, 100, 0), now)
	if out := g2.note(user, 1, "m1", true, guardPolicy(2, 100, 0), now); len(out.paused) != 1 || out.paused[0].Strikes != 2 ||
		out.paused[0].Until.Sub(now) != refusalPauseSteps[1] {
		t.Fatalf("读回后应接着升级：%+v", out.paused)
	}

	// 拒答保护关着时不读（文件照样删掉）；文件不存在不算错。
	if _, err := e2.relay.SaveRefusalGuard(path); err != nil {
		t.Fatal(err)
	}
	e3 := newEnv(t, "a")
	p := e3.relay.Policy()
	p.RefusalGuard = false
	e3.relay.SetPolicy(p)
	if n, err := e3.relay.LoadRefusalGuard(path); err != nil || n != 0 || len(e3.relay.RefusalPauses()) != 0 {
		t.Fatalf("关着时不应读回：%d %v", n, err)
	}
	if n, err := e3.relay.LoadRefusalGuard(path); err != nil || n != 0 {
		t.Fatalf("文件不存在：%d %v", n, err)
	}
}

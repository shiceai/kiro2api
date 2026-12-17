package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/pool"
	"github.com/shiceai/kiro2api/internal/store"
)

// 拒答保护（Policy.RefusalGuard，默认开）：上游在一个账号上的拒答多了，会限制这个账号的模型（见 kiro.KindModelRestricted），
// 一个调用方反复发会被拒答的内容，就能把号池里的账号挨个连累。按三层数拒答（拿到上游回复、停止原因是 refusal 的请求；
// 模型访问受限不算，那是限制的结果）：
//
//   - 下游用户：同一 API Key 下按 Request.EndUser 认，没带时按客户端 IP。10 分钟内拒答达到 Policy.RefusalUserLimit、
//     且占它同期请求的三分之一以上时，暂停它（时长见 refusalPauseSteps）。
//   - 会话：同一下游用户的同一对话（Request.Session，没有时按发给上游的会话 ID）。10 分钟内拒答达到
//     Policy.RefusalSessionLimit 时暂停这个对话，同一用户的其他对话不受影响。
//   - 账号：30 分钟内一个账号的拒答达到 Policy.RefusalAccountLimit 时，这个账号的全部模型冷却 refusalAccountCooldown。
//     拒答分散在很多调用方时前两层拦不住，靠这层兜底。
//
// 另外，被拒答的请求 refusalResendWindow 内原样重发（同一 API Key、同一模型，系统提示和全部消息都相同，见 refusalContentKey）
// 直接拒绝，不发往上游：2026-12 线上 85% 的拒答是客户端把被拒的内容在 1 分钟内原样重发，重发九成以上再被拒答。
// 只拦原样重发，换了说法、换了模型照常；不算进调用方的拒答，不暂停、不告警。
//
// 暂停时长自动递增（refusalPauseSteps）：暂停结束后 refusalStrikeReset 内同一调用方再被暂停升一级，没再触发就从第一级算。
// 被暂停的调用方的请求在网关直接拒绝：
// 403（到期前重试也不会成功，按无权限处理，客户端不会自动重试），Retry-After 到暂停结束，用量记一条（分类 KindRefusalGuard）。
// 暂停（含第几次）和在拦的被拒内容关停时存盘、启动时读回（见 refusalguard_state.go），计数只在内存里；管理端可以提前解除。

// KindRefusalGuard 是被拒答保护拦下的请求在用量里的失败分类，也是账号因拒答过多冷却时的冷却原因。
const KindRefusalGuard = "refusal_guard"

const (
	refusalCallerWindow    = 10 * time.Minute // 下游用户、会话数拒答的时间窗
	refusalAccountWindow   = 30 * time.Minute // 账号数拒答的时间窗
	refusalAccountCooldown = time.Hour
	refusalStrikeReset     = 24 * time.Hour // 上次暂停结束后多久内再触发算"再次"，升一级
	// refusalResendWindow 是被拒答的内容多久内原样重发直接拒绝。线上原样重发 99% 在 10 分钟内、几乎都再被拒答；
	// 10 分钟以后的重发约一半能通过，不再拦。
	refusalResendWindow = 10 * time.Minute
	// refusalGuardLimit 是下游用户、会话、被拒答的内容各自最多跟踪的个数：满了以后新出现的不再计数（已经在跟踪的照常）。
	refusalGuardLimit = 100_000
	// refusalSweepInterval 是清理不再活跃的计数的间隔。
	refusalSweepInterval = time.Minute
)

// refusalPauseSteps 是同一调用方第 1、2、3、4 次（及以后）被暂停的时长。第一次短：偶尔被拒答一阵的调用方（2026-12 线上
// 见过全天正常、只在 10 分钟里被拒 10 次的）很快恢复；屡次触发的每次乘 4，第 4 次到 24 小时，比从 30 分钟翻倍少挨三轮拒答。
var refusalPauseSteps = [...]time.Duration{30 * time.Minute, 2 * time.Hour, 8 * time.Hour, 24 * time.Hour}

// 拒答保护暂停的对象（RefusalPause.Scope）。
const (
	RefusalScopeUser    = "user"    // 下游用户（没带下游用户时是客户端 IP）
	RefusalScopeSession = "session" // 下游用户的一个对话
)

// RefusalPause 是被拒答保护暂停的一个调用方。
type RefusalPause struct {
	// ID 是这个调用方的标识（管理端解除暂停用），同一调用方每次暂停相同。
	ID       string
	Scope    string // RefusalScope*
	APIKeyID int64
	// EndUser 是下游用户，没带时为空、按 ClientIP 认。
	EndUser  string
	ClientIP string
	// Session、SessionSource 是暂停的对话（Scope 是会话时）：会话标识（过长时截短）和它的来源。
	Session       string
	SessionSource string
	Model         string // 触发暂停的那次拒答请求的模型
	Refusals      int    // 触发时 10 分钟内的拒答数
	Requests      int    // 触发时 10 分钟内的请求数（拿到上游回复的）
	Strikes       int    // 第几次暂停（暂停结束后 refusalStrikeReset 内再触发才累计）
	Since, Until  time.Time
}

// refusalBucket 是一分钟里的请求数和拒答数。
type refusalBucket struct {
	minute          int64 // Unix 分钟
	refusals, total int
}

// refusalCounter 是按分钟分桶的滑动窗口计数，窗口是桶数分钟。
type refusalCounter struct {
	buckets []refusalBucket
}

func newRefusalCounter(window time.Duration) refusalCounter {
	return refusalCounter{buckets: make([]refusalBucket, int(window/time.Minute))}
}

func (c *refusalCounter) add(now time.Time, refusal bool) {
	m := now.Unix() / 60
	b := &c.buckets[m%int64(len(c.buckets))]
	if b.minute != m {
		*b = refusalBucket{minute: m}
	}
	b.total++
	if refusal {
		b.refusals++
	}
}

// sum 返回窗口内的拒答数和请求数。
func (c *refusalCounter) sum(now time.Time) (refusals, total int) {
	m := now.Unix() / 60
	for _, b := range c.buckets {
		if m-b.minute < int64(len(c.buckets)) {
			refusals += b.refusals
			total += b.total
		}
	}
	return refusals, total
}

func (c *refusalCounter) reset() {
	clear(c.buckets)
}

// idle 报告窗口内是否没有计数。
func (c *refusalCounter) idle(now time.Time) bool {
	_, total := c.sum(now)
	return total == 0
}

// refusalCaller 是一个下游用户或会话的计数和暂停状态。
type refusalCaller struct {
	counter refusalCounter
	pause   RefusalPause // Until 为零值或已过去表示没在暂停
}

func (c *refusalCaller) paused(now time.Time) bool {
	return now.Before(c.pause.Until)
}

// refusalGuard 是拒答保护的计数和暂停状态，可并发使用。
type refusalGuard struct {
	mu       sync.Mutex
	users    map[string]*refusalCaller
	sessions map[string]*refusalCaller
	accounts map[int64]*refusalCounter
	// refused 是被拒答的内容（refusalContentKey）→ 原样重发拒绝到什么时候。
	refused map[[sha256.Size]byte]time.Time
	swept   time.Time
}

func newRefusalGuard() *refusalGuard {
	return &refusalGuard{users: map[string]*refusalCaller{}, sessions: map[string]*refusalCaller{}, accounts: map[int64]*refusalCounter{},
		refused: map[[sha256.Size]byte]time.Time{}}
}

// refusalKeys 返回请求所属的下游用户和会话的键；认不出时为空（如没有 IP 的内部请求、没有会话标识）。
// 会话的键包含下游用户：不同用户恰好发了同样的第一条消息（派生出同一个会话 ID）不会算成同一个对话。
func refusalKeys(req Request) (user, session, sessionID, sessionSource string) {
	switch {
	case req.EndUser != "":
		user = fmt.Sprintf("%d\x00u\x00%s", req.APIKeyID, req.EndUser)
	case req.ClientIP != "":
		user = fmt.Sprintf("%d\x00ip\x00%s", req.APIKeyID, req.ClientIP)
	default:
		return "", "", "", ""
	}
	sessionID, sessionSource = req.Session, req.SessionSource
	if sessionID == "" && req.built != nil {
		sessionID, sessionSource = req.built.ConversationID, store.SessionFirstMessage
	}
	if sessionID != "" {
		session = user + "\x00" + sessionSource + "\x00" + sessionID
	}
	return user, session, sessionID, sessionSource
}

// refusalContentKey 是请求内容的指纹：同一 API Key、同一模型，系统提示和全部消息都相同时相同。用转换后的请求算
// （build 之后，思考块已还原），查重发和记拒答时一致。没有请求内容时 ok 为 false。
func refusalContentKey(req Request) (key [sha256.Size]byte, ok bool) {
	if req.Messages == nil {
		return key, false
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%s\x00", req.APIKeyID, req.model())
	enc := json.NewEncoder(h)
	if enc.Encode(req.Messages.System) != nil || enc.Encode(req.Messages.Messages) != nil {
		return key, false
	}
	h.Sum(key[:0])
	return key, true
}

// refusalID 是调用方在管理端的标识：键的摘要，不暴露键里的内容。
func refusalID(scope, key string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + key))
	return hex.EncodeToString(sum[:8])
}

// sessionLabelLimit 是暂停记录里会话标识的最大长度。
const sessionLabelLimit = 64

// active 返回请求所属的、暂停中的调用方（下游用户优先），没有时为 nil。
func (g *refusalGuard) active(req Request, now time.Time) *RefusalPause {
	user, session, _, _ := refusalKeys(req)
	if user == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.users[user]; c != nil && c.paused(now) {
		p := c.pause
		return &p
	}
	if c := g.sessions[session]; session != "" && c != nil && c.paused(now) {
		p := c.pause
		return &p
	}
	return nil
}

// resentUntil 返回请求内容被拒答后原样重发拒绝到什么时候，不拒绝时为零值。没有被拒答的内容时不算指纹。
func (g *refusalGuard) resentUntil(req Request, now time.Time) time.Time {
	g.mu.Lock()
	empty := len(g.refused) == 0
	g.mu.Unlock()
	if empty {
		return time.Time{}
	}
	key, ok := refusalContentKey(req)
	if !ok {
		return time.Time{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := g.refused[key]; now.Before(until) {
		return until
	}
	return time.Time{}
}

// refusalOutcome 是记一次请求后要做的事：新开始的暂停，和要冷却的账号（accountRefusals > 0 时）。
type refusalOutcome struct {
	paused          []RefusalPause
	accountRefusals int
}

// note 记一次拿到上游回复的请求（refusal 表示被拒答），达到阈值时开始暂停、重置这一层的计数。
func (g *refusalGuard) note(req Request, accountID int64, model string, refusal bool, p Policy, now time.Time) refusalOutcome {
	var out refusalOutcome
	user, session, sessionID, sessionSource := refusalKeys(req)
	var content [sha256.Size]byte
	contentOK := false
	if refusal {
		content, contentOK = refusalContentKey(req)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked(now)
	if contentOK && (len(g.refused) < refusalGuardLimit || !g.refused[content].IsZero()) {
		g.refused[content] = now.Add(refusalResendWindow)
	}
	base := RefusalPause{APIKeyID: req.APIKeyID, EndUser: req.EndUser, Model: model}
	if req.EndUser == "" {
		base.ClientIP = req.ClientIP
	}
	if user != "" {
		c := g.callerLocked(g.users, user)
		if c != nil {
			c.counter.add(now, refusal)
			n, total := c.counter.sum(now)
			if refusal && p.RefusalUserLimit > 0 && n >= p.RefusalUserLimit && n*3 >= total {
				pause := base
				pause.Scope, pause.ID = RefusalScopeUser, refusalID(RefusalScopeUser, user)
				out.paused = append(out.paused, c.start(pause, n, total, now))
			}
		}
	}
	// 会话只数拒答：没被拒答过的对话不占内存。
	if session != "" && refusal {
		if c := g.callerLocked(g.sessions, session); c != nil {
			c.counter.add(now, true)
			n, total := c.counter.sum(now)
			if p.RefusalSessionLimit > 0 && n >= p.RefusalSessionLimit {
				pause := base
				pause.Scope, pause.ID = RefusalScopeSession, refusalID(RefusalScopeSession, session)
				pause.Session, pause.SessionSource = truncate(sessionID, sessionLabelLimit), sessionSource
				out.paused = append(out.paused, c.start(pause, n, total, now))
			}
		}
	}
	if refusal && accountID > 0 && p.RefusalAccountLimit > 0 {
		c := g.accounts[accountID]
		if c == nil {
			cc := newRefusalCounter(refusalAccountWindow)
			c = &cc
			g.accounts[accountID] = c
		}
		c.add(now, true)
		if n, _ := c.sum(now); n >= p.RefusalAccountLimit {
			out.accountRefusals = n
			c.reset()
		}
	}
	return out
}

// callerLocked 返回键对应的计数，没有时新建；跟踪的个数已满时不新建，返回 nil。需持 g.mu。
func (g *refusalGuard) callerLocked(m map[string]*refusalCaller, key string) *refusalCaller {
	c := m[key]
	if c == nil && len(m) < refusalGuardLimit {
		c = &refusalCaller{counter: newRefusalCounter(refusalCallerWindow)}
		m[key] = c
	}
	return c
}

// start 开始一次暂停：上次暂停结束后 refusalStrikeReset 内再触发时升一级，时长按 refusalPauseSteps。
// 计数清零，暂停结束后重新数。
func (c *refusalCaller) start(pause RefusalPause, refusals, total int, now time.Time) RefusalPause {
	strikes := 1
	if prev := c.pause; !prev.Until.IsZero() && now.Sub(prev.Until) < refusalStrikeReset {
		strikes = prev.Strikes + 1
	}
	d := refusalPauseSteps[min(strikes, len(refusalPauseSteps))-1]
	pause.Refusals, pause.Requests, pause.Strikes = refusals, total, strikes
	pause.Since, pause.Until = now, now.Add(d)
	c.pause = pause
	c.counter.reset()
	return pause
}

// sweepLocked 每隔 refusalSweepInterval 清掉不再活跃的计数：窗口内没有计数、没在暂停，且上次暂停已经结束超过
// refusalStrikeReset（不再影响翻倍）。需持 g.mu。
func (g *refusalGuard) sweepLocked(now time.Time) {
	if now.Sub(g.swept) < refusalSweepInterval {
		return
	}
	g.swept = now
	for _, m := range []map[string]*refusalCaller{g.users, g.sessions} {
		for k, c := range m {
			if c.counter.idle(now) && !c.paused(now) && (c.pause.Until.IsZero() || now.Sub(c.pause.Until) >= refusalStrikeReset) {
				delete(m, k)
			}
		}
	}
	for id, c := range g.accounts {
		if c.idle(now) {
			delete(g.accounts, id)
		}
	}
	for k, until := range g.refused {
		if !now.Before(until) {
			delete(g.refused, k)
		}
	}
}

// list 返回暂停中的调用方，最近开始的在前。
func (g *refusalGuard) list(now time.Time) []RefusalPause {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []RefusalPause
	for _, m := range []map[string]*refusalCaller{g.users, g.sessions} {
		for _, c := range m {
			if c.paused(now) {
				out = append(out, c.pause)
			}
		}
	}
	slices.SortFunc(out, func(a, b RefusalPause) int { return b.Since.Compare(a.Since) })
	return out
}

// resume 提前结束标识为 id 的暂停，没找到（或已经结束）时返回 false。结束时间记成现在：之后再触发仍算"再次"，时长翻倍。
func (g *refusalGuard) resume(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range []map[string]*refusalCaller{g.users, g.sessions} {
		for _, c := range m {
			if c.pause.ID == id && c.paused(now) {
				c.pause.Until = now
				return true
			}
		}
	}
	return false
}

// clearAll 清掉全部计数和暂停（关闭拒答保护时）。
func (g *refusalGuard) clearAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.users)
	clear(g.sessions)
	clear(g.accounts)
	clear(g.refused)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// RefusalPauses 返回被拒答保护暂停中的调用方（管理端看），最近开始的在前。
func (r *Relay) RefusalPauses() []RefusalPause {
	return r.guard.list(time.Now())
}

// ResumeRefusal 提前解除一个调用方的暂停（管理端操作），没在暂停时返回 false。
func (r *Relay) ResumeRefusal(ctx context.Context, id string) bool {
	if !r.guard.resume(id, time.Now()) {
		return false
	}
	slog.InfoContext(ctx, "已手动解除拒答保护的暂停", "id", id)
	return true
}

// rejectIfRefusing 在请求的调用方被拒答保护暂停中时记一条用量并返回 403，否则返回 nil。
// 给客户端的说明只说被拒答太多和怎么办，避开网关（如 new-api）自动禁用渠道的关键词（Permission denied、not authorized 等）；
// 用量里记暂停的对象和原因（管理端看）。
func (r *Relay) rejectIfRefusing(ctx context.Context, cfg *runtimeConfig, req Request, start time.Time) *Error {
	if !cfg.policy.RefusalGuard || req.APIKeyID <= 0 {
		return nil
	}
	p := r.guard.active(req, start)
	if p == nil {
		return nil
	}
	// 说明写给下游用户自己看：暂停期间改内容也没用，只说是暂时的；对话暂停时开新对话可以继续。
	msg := "Your requests are temporarily paused because too many of your recent requests were refused by the model. " +
		"Please try again later."
	if p.Scope == RefusalScopeSession {
		msg = "This conversation is temporarily paused because too many of its requests were refused by the model. " +
			"Start a new conversation to continue."
	}
	reason := fmt.Sprintf("paused by the refusal guard until %s: %d refusals in 10 minutes (%s %s)",
		p.Until.Format(time.RFC3339), p.Refusals, p.Scope, p.ID)
	r.RecordRejected(ctx, req, start, http.StatusForbidden, KindRefusalGuard, reason)
	return &Error{
		Status:     http.StatusForbidden,
		Code:       "PERMISSION_DENIED",
		Message:    msg,
		RetryAfter: retryAfter(time.Until(p.Until)),
		NoRetry:    true,
		Err:        errors.New(reason),
	}
}

// rejectIfResent 在请求和 refusalResendWindow 内被拒答过的请求内容完全相同时记一条用量并返回 403，否则返回 nil。
// 要在 build 之后调用（指纹用转换后的请求）。联网搜索不经过模型，不查。
func (r *Relay) rejectIfResent(ctx context.Context, cfg *runtimeConfig, req Request, start time.Time) *Error {
	if !cfg.policy.RefusalGuard || req.APIKeyID <= 0 || req.built == nil || req.built.WebSearch != nil {
		return nil
	}
	until := r.guard.resentUntil(req, start)
	if until.IsZero() {
		return nil
	}
	reason := "resend of a request refused by the model, blocked until " + until.Format(time.RFC3339)
	r.RecordRejected(ctx, req, start, http.StatusForbidden, KindRefusalGuard, reason)
	return &Error{
		Status:     http.StatusForbidden,
		Code:       "PERMISSION_DENIED",
		Message:    "This request was already refused by the model. Change the content before retrying.",
		RetryAfter: retryAfter(time.Until(until)),
		NoRetry:    true,
		Err:        errors.New(reason),
	}
}

// noteRefusal 把一次拿到上游回复的请求记进拒答保护：调用方达到阈值时暂停并告警；账号达到阈值时冷却它的全部模型并告警。
// 内部请求（账号检测、测量系统提示）不算。
func (r *Relay) noteRefusal(ctx context.Context, cfg *runtimeConfig, req Request, account *pool.Account, model string, u *kiro.Usage) {
	if !cfg.policy.RefusalGuard || req.APIKeyID <= 0 || u == nil {
		return
	}
	refusal := u.StopReason == "refusal" && !kiro.ModelRestricted(u.RefusalExplanation)
	now := time.Now()
	out := r.guard.note(req, account.ID, req.requestModel(), refusal, cfg.policy, now)
	for _, p := range out.paused {
		slog.WarnContext(ctx, "拒答过多，暂停调用方", "scope", p.Scope, "id", p.ID, "api_key_id", p.APIKeyID,
			"end_user", p.EndUser, "client_ip", p.ClientIP, "refusals", p.Refusals, "requests", p.Requests,
			"strikes", p.Strikes, "until", p.Until.Format(time.RFC3339))
		pause := p
		r.emit(Event{Type: EventRefusalGuard, Model: p.Model, Until: p.Until, Refusal: &pause})
	}
	if out.accountRefusals > 0 {
		until := now.Add(refusalAccountCooldown)
		r.pool.Cooldown(ctx, account.ID, until, KindRefusalGuard, account.ModelIDs()...)
		slog.WarnContext(ctx, "账号拒答过多，冷却全部模型", "account_id", account.ID, "refusals", out.accountRefusals,
			"until", until.Format(time.RFC3339))
		r.emit(Event{Type: EventRefusalGuard, AccountID: account.ID, Model: model, Until: until, Refusals: out.accountRefusals})
	}
}

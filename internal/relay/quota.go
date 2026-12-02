package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/ops"
	"github.com/shiceai/kiro2api/internal/pool"
	"github.com/shiceai/kiro2api/internal/store"
)

// 后台额度刷新：按 Policy.QuotaRefresh 的间隔给每个启用账号拉一次模型目录（含单模型剩余额度），
// 每 subscriptionInterval 查一次订阅档位。默认只调官方客户端实抓里出现过的 fetchAvailableModels、loadCodeAssist；
// 开了每周额度的账号拉目录时另调 retrieveUserQuotaSummary（见 WeeklyQuotaOn）。
// 刷新后重新加载号池，选号按新额度避让，并解除已经恢复的额度耗尽冷却。
const (
	quotaTick            = time.Minute
	subscriptionInterval = 6 * time.Hour
	quotaCallTimeout     = 30 * time.Second
	// quotaAccountGap 是同一轮里两个账号之间的间隔，避免一起打到上游。
	quotaAccountGap = 2 * time.Second
	// downgradeRecheck 是查到付费档位从付费档降到 Starter 后复查的间隔，复查还是 Starter 才保存。上游偶尔返回一次
	// Starter：2026-11-30 线上 3 号 12:51 查到 Starter，13:13 手动同步又是 Google AI Pro，期间请求都正常。
	downgradeRecheck = 10 * time.Minute
)

// quotaRefresher 是后台刷新协程的状态，只在协程里访问。
type quotaRefresher struct {
	cancel context.CancelFunc
	done   chan struct{}
	// task 记每轮刷新的结果（运维页的后台任务），可为 nil。
	task *ops.Task
	// models、subs 记每个账号上次尝试的时间（失败也算）：失败后等满一个间隔再试，不每分钟重试。
	models map[int64]time.Time
	subs   map[int64]time.Time
	// recheck 记查到降档、等复查的账号和复查时间（见 downgradeRecheck）。只在内存里：重启后没保存过的检查早已到期，照常再查。
	recheck map[int64]time.Time
}

func newQuotaRefresher() *quotaRefresher {
	return &quotaRefresher{models: map[int64]time.Time{}, subs: map[int64]time.Time{}, recheck: map[int64]time.Time{}}
}

// StartQuotaRefresh 启动后台额度刷新，Close 时停止。只调用一次，在 Reload 之后。task 记每轮刷新的结果，可为 nil。
func (r *Relay) StartQuotaRefresh(task *ops.Task) {
	ctx, cancel := context.WithCancel(context.Background())
	q := newQuotaRefresher()
	q.cancel, q.done, q.task = cancel, make(chan struct{}), task
	syncQuotaTask(task, r.Policy().QuotaRefresh)
	task.SetNext(time.Now().Add(quotaTick))
	r.quota = q
	go func() {
		defer close(q.done)
		t := time.NewTicker(quotaTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.refreshQuotas(ctx, q)
				q.task.SetNext(time.Now().Add(quotaTick))
			}
		}
	}()
}

// stopQuotaRefresh 停止后台刷新并等它退出，ctx 到期则不再等。
func (r *Relay) stopQuotaRefresh(ctx context.Context) {
	q := r.quota
	if q == nil {
		return
	}
	q.cancel()
	select {
	case <-q.done:
	case <-ctx.Done():
	}
}

// refreshQuotas 刷新到期的账号。间隔为 0 时不刷新。这一轮刷新了账号时记进 q.task：有账号失败记为失败。
func (r *Relay) refreshQuotas(ctx context.Context, q *quotaRefresher) {
	interval := r.Policy().QuotaRefresh
	syncQuotaTask(q.task, interval)
	if interval <= 0 {
		return
	}
	// 封禁后全池暂停期间不碰上游。
	if r.PoolPause() != nil {
		return
	}
	var (
		changed     bool
		done        func(string, error)
		total, fail int
		lastErr     error
	)
	finish := func() {
		if done == nil {
			return
		}
		note := fmt.Sprintf("刷新 %d 个账号", total)
		var err error
		if fail > 0 {
			err = fmt.Errorf("%d 个账号失败，最近一个：%w", fail, lastErr)
		}
		done(note, err)
	}
	defer finish()
	for _, a := range r.pool.Accounts() {
		if a.ProjectID == "" {
			continue
		}
		now := time.Now()
		models := due(now, a.ModelsRefreshedAt, q.models[a.ID], stagger(interval, a.ID))
		sub := due(now, a.SubscriptionCheckedAt, q.subs[a.ID], stagger(subscriptionInterval, a.ID))
		recheckAt, confirming := q.recheck[a.ID]
		if confirming && !now.Before(recheckAt) {
			sub = true
		}
		if !models && !sub {
			continue
		}
		if done == nil {
			done = q.task.Begin()
		} else {
			select {
			case <-ctx.Done():
				return
			case <-time.After(quotaAccountGap):
			}
		}
		if models {
			q.models[a.ID] = now
		}
		if sub {
			q.subs[a.ID] = now
		}
		ok, recheck, err := r.refreshAccountQuota(ctx, a, models, sub, confirming)
		if ok {
			changed = true
		}
		if sub {
			if recheck {
				q.recheck[a.ID] = now.Add(downgradeRecheck)
			} else {
				delete(q.recheck, a.ID)
			}
		}
		total++
		if err != nil {
			fail++
			lastErr = fmt.Errorf("账号 #%d %w", a.ID, err)
		}
		if ctx.Err() != nil {
			return
		}
	}
	if changed {
		r.reloadAndReconcile(ctx)
	}
}

// syncQuotaTask 按刷新间隔更新运维页后台任务的间隔和停用状态（间隔为 0 是关了后台刷新）。
func syncQuotaTask(task *ops.Task, interval time.Duration) {
	task.SetInterval(interval)
	if interval <= 0 {
		task.SetDisabled("已关闭后台刷新额度（设置 → 账号调度）")
	} else {
		task.SetDisabled("")
	}
}

// refreshAccountQuota 刷新一个账号的模型目录和（或）订阅信息，返回是否有写库；err 是第一个失败的原因（已记日志）。
// 订阅从付费档降到 Starter 时先不保存，返回 recheck 让调用方过 downgradeRecheck 再查；confirming 表示这次就是复查，
// 结果照常保存，复查没查成时也返回 recheck。
func (r *Relay) refreshAccountQuota(ctx context.Context, a *pool.Account, models, sub, confirming bool) (changed, recheck bool, failure error) {
	ctx, cancel := context.WithTimeout(ctx, quotaCallTimeout)
	defer cancel()
	log := slog.With("account_id", a.ID)
	fail := func(what string, err error) {
		if failure == nil {
			failure = fmt.Errorf("%s：%w", what, err)
		}
	}
	token, err := r.accessToken(ctx, a)
	if err != nil {
		log.WarnContext(ctx, "后台刷新额度失败：取令牌出错", "err", err)
		fail("取令牌出错", err)
		return false, sub && confirming, failure
	}
	cred := controlCredential(a, token)
	if models && r.WeeklyQuotaOn(a.Account) && r.refreshQuotaSummary(ctx, a.ID, cred) {
		changed = true
	}
	if models {
		list, err := r.client.FetchAvailableModels(ctx, cred)
		switch {
		case err != nil:
			log.WarnContext(ctx, "后台刷新额度失败", "err", err)
			fail("取模型目录失败", err)
			if antigravity.IsUnauthorized(err) {
				r.tokens.Invalidate(a.ID)
			}
		case len(list) == 0:
			// 空目录会让账号变成"放行任何模型"，不覆盖
		default:
			if err := r.store.UpdateAccountModels(ctx, a.ID, antigravity.MarshalModels(list)); err != nil {
				log.ErrorContext(ctx, "保存模型目录失败", "err", err)
				fail("保存模型目录失败", err)
			} else {
				log.DebugContext(ctx, "已刷新额度", "models", len(list))
				changed = true
			}
		}
	}
	if sub {
		s, err := r.client.FetchSubscription(ctx, cred)
		if err != nil {
			log.WarnContext(ctx, "检查订阅失败", "err", err)
			fail("检查订阅失败", err)
			return changed, confirming, failure
		}
		old := antigravity.UnmarshalSubscription(a.SubscriptionJSON)
		s = antigravity.CarrySubscription(old, s)
		downgraded := s.Downgraded() && !old.Downgraded()
		if downgraded && !confirming {
			log.InfoContext(ctx, "查到付费档位是 Starter，稍后复查确认", "paid_tier", s.PaidTier, "previous", old.PaidTier, "recheck_in", downgradeRecheck)
			return changed, true, failure
		}
		if err := r.store.SetAccountSubscription(ctx, a.ID, antigravity.MarshalSubscription(s)); err != nil {
			log.ErrorContext(ctx, "保存订阅信息失败", "err", err)
			fail("保存订阅信息失败", err)
			return changed, confirming, failure
		}
		changed = true
		log.DebugContext(ctx, "已检查订阅", "paid_tier", s.PaidTier)
		switch {
		case downgraded:
			log.WarnContext(ctx, "账号付费档位降到 Starter，订阅可能已失效", "paid_tier", s.PaidTier, "previous", old.PaidTier)
		case confirming:
			log.InfoContext(ctx, "复查时付费档位正常，上次查到的 Starter 不作数", "paid_tier", s.PaidTier)
		case s.PaidTier != old.PaidTier:
			log.InfoContext(ctx, "账号付费档位变化", "paid_tier", s.PaidTier, "previous", old.PaidTier)
		}
	}
	return changed, false, failure
}

// WeeklyQuotaOn 报告账号要不要拉每周额度：账号自己设了开、关就按它，否则跟随全局设置（见 pool.Pool.WeeklyOn，
// 选号用的是同一个判断）。
func (r *Relay) WeeklyQuotaOn(a *store.Account) bool {
	return r.pool.WeeklyOn(a)
}

// refreshQuotaSummary 拉一个账号的分组额度（每周额度）并落库，返回是否写入。失败只记日志，不影响账号状态。
func (r *Relay) refreshQuotaSummary(ctx context.Context, id int64, cred *antigravity.Credential) bool {
	log := slog.With("account_id", id)
	summary, err := r.client.RetrieveQuotaSummary(ctx, cred)
	if err != nil {
		log.WarnContext(ctx, "拉取每周额度失败", "err", err)
		return false
	}
	if err := r.store.SetAccountQuotaSummary(ctx, id, antigravity.MarshalQuotaSummary(summary)); err != nil {
		log.ErrorContext(ctx, "保存每周额度失败", "err", err)
		return false
	}
	log.DebugContext(ctx, "已拉取每周额度", "groups", len(summary.Groups))
	return true
}

// SyncQuotaSummary 在手动同步账号后拉一次分组额度（账号没开每周额度时不拉），返回是否写入。
func (r *Relay) SyncQuotaSummary(ctx context.Context, a *store.Account) bool {
	if !r.WeeklyQuotaOn(a) {
		return false
	}
	pa := pool.NewAccount(a)
	token, err := r.accessToken(ctx, pa)
	if err != nil {
		slog.WarnContext(ctx, "拉取每周额度失败：取令牌出错", "account_id", a.ID, "err", err)
		return false
	}
	return r.refreshQuotaSummary(ctx, a.ID, controlCredential(pa, token))
}

// reloadAndReconcile 在模型目录（额度）落库后重新加载号池，并解除已经恢复的额度耗尽冷却。
func (r *Relay) reloadAndReconcile(ctx context.Context) {
	if err := r.pool.Reload(ctx); err != nil {
		slog.ErrorContext(ctx, "刷新号池失败", "err", err)
		return
	}
	r.pool.ReconcileCooldowns(ctx)
}

// due 判断距上次（库里记的时间和本进程上次尝试的时间取较晚者）是否已过 every。
func due(now time.Time, lastMs int64, attempted time.Time, every time.Duration) bool {
	last := time.UnixMilli(lastMs)
	if attempted.After(last) {
		last = attempted
	}
	return now.Sub(last) >= every
}

// stagger 按账号 ID 把间隔固定地错开 ±10%，同时导入的账号不会每次都挤在同一分钟刷新。
func stagger(interval time.Duration, accountID int64) time.Duration {
	h := uint64(accountID) * 0x9E3779B97F4A7C15
	frac := float64(h>>11) / float64(1<<53) // [0, 1)
	return time.Duration(float64(interval) * (0.9 + 0.2*frac))
}

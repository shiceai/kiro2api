package relay

import (
	"context"
	"log/slog"
	"time"

	"github.com/shiceai/kiro2api/internal/pool"
)

// 账号的模型访问受限（kiro.KindModelRestricted）：上游限制了这个账号用 Claude 模型，对它的请求一律拒答。这次请求换号
// 重试（还没有输出），出错的模型冷却 restrictedCooldown；同时马上刷新这个账号的模型目录（受限后目录里的 Claude 模型
// 会一起消失，刷新后号池不再把它们派给这个账号，上游恢复后后台刷新会把它们加回来），并发告警。
const (
	restrictedCooldown = time.Hour
	// restrictedRefreshInterval 内同一账号只刷新一次目录、发一次告警：受限后一批请求会接连撞上。
	restrictedRefreshInterval = 5 * time.Minute
)

// modelRestricted 在一次请求撞上账号的模型访问受限后调用：限频后发告警、在后台刷新这个账号的模型目录。不阻塞请求。
func (r *Relay) modelRestricted(ctx context.Context, a *pool.Account, model string) {
	now := time.Now()
	r.restrictMu.Lock()
	if last, ok := r.restrictedAt[a.ID]; ok && now.Sub(last) < restrictedRefreshInterval {
		r.restrictMu.Unlock()
		return
	}
	if r.restrictedAt == nil {
		r.restrictedAt = map[int64]time.Time{}
	}
	r.restrictedAt[a.ID] = now
	r.restrictMu.Unlock()

	slog.WarnContext(ctx, "账号的模型访问受限，刷新它的模型目录", "account_id", a.ID, "model", model)
	r.emit(Event{Type: EventModelRestricted, AccountID: a.ID, Model: model, At: now})
	r.bg.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogRefreshTimeout)
		defer cancel()
		if !r.refreshAccountCatalog(ctx, a) {
			return
		}
		if err := r.pool.Reload(ctx); err != nil {
			slog.ErrorContext(ctx, "刷新号池失败", "err", err)
		}
	})
}

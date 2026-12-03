package relay

import (
	"math"
	"time"

	"github.com/shiceai/kiro2api/internal/kiro"
	"github.com/shiceai/kiro2api/internal/pricing"
)

// 缓存读写按 credit 对齐（设置 → 价格 → 用量口径，默认关）：开着时，上游没报 token 用量的请求在拿到 credit 后，
// 调整缓存读写的分配（总输入、输出不变；起点是提示缓存的模拟值，没模拟时是全部普通输入），让按官方价算的费用
// = credit × 对齐比例（credit 单价 ÷ 下游倍率）。下游按倍率计费时，每条请求的下游计费正好等于 credit 折算。
// 调整后的数回给客户端、记进用量；对齐前的模拟值、是否调到了极限记进用量详情。只调整下游 Key 的请求，
// 没有这个模型的价格、上游没给 credit 的不调整。

// SetCreditAlign 设置对齐比例：每个 credit 对应多少美元的官方价费用，0 表示不对齐。立即生效。
func (r *Relay) SetCreditAlign(usdPerCredit float64) {
	r.alignRatio.Store(math.Float64bits(max(usdPerCredit, 0)))
}

func (r *Relay) creditAlign() float64 {
	return math.Float64frombits(r.alignRatio.Load())
}

// alignState 是一次请求的对齐结果，在拼出最终用量时填（和记用量在同一个协程里先后发生）。
type alignState struct {
	done              bool
	simRead, simWrite int64 // 对齐前的缓存读取、写入
	full              bool  // 对齐到了目标；为假时只调到了极限
}

// alignFor 给请求设上按 credit 对齐的调整，返回记结果用的状态；不对齐时返回 nil。model 是发给上游的模型 ID。
func (r *Relay) alignFor(req Request, model string) *alignState {
	ratio := r.creditAlign()
	if ratio <= 0 || r.prices == nil || req.APIKeyID <= 0 || req.built == nil {
		return nil
	}
	st := &alignState{}
	req.built.SetUsageAdjust(func(u *kiro.Usage) {
		if u.Credits <= 0 {
			return
		}
		total := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
		in := pricing.Usage{Prompt: total, Cached: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens,
			CacheWrite1h: u.CacheWrite1hTokens, Output: u.OutputTokens}
		out, full, ok := r.prices.Align(model, time.Now(), in, int64(math.Round(u.Credits*ratio*1e9)))
		if !ok {
			return
		}
		*st = alignState{done: true, simRead: u.CacheReadTokens, simWrite: u.CacheWriteTokens, full: full}
		u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = out.Cached, out.CacheWrite, out.CacheWrite1h
		u.InputTokens = total - out.Cached - out.CacheWrite
		u.CacheSimulated = true
	})
	return st
}

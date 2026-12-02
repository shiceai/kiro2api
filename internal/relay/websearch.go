package relay

import (
	"context"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/pool"
)

// 联网搜索（见 Request.WebSearchQuery）：入站协议识别出单独的搜索请求后，用 antigravity.WebSearchRequest 构造请求体
// 交给 Generate；选号、换号、冷却、用量记录都和普通请求一样，模型是目录里的搜索模型。

// WebSearchModel 返回 scope 里账号目录中的搜索模型（ModelInfo.WebSearch，有多个时取 ID 最小的）。目录里还没有时
// （升级前存下、还没刷新的目录）先刷新目录（限频）再找一次。
func (r *Relay) WebSearchModel(ctx context.Context, scope pool.Scope) (string, bool) {
	if m, ok := webSearchModel(r.pool.Models(scope)); ok {
		return m, true
	}
	if r.refreshCatalogs(ctx, "", "目录里没有搜索模型") {
		return webSearchModel(r.pool.Models(scope))
	}
	return "", false
}

// webSearchModel 从按 ID 排好序的目录里取第一个搜索模型。
func webSearchModel(models []antigravity.ModelInfo) (string, bool) {
	for _, m := range models {
		if m.WebSearch {
			return m.ID, true
		}
	}
	return "", false
}

// ResolveGroundingRedirects 经这次请求所用账号绑定的代理，把搜索来源的跳转链接换成真实地址
// （见 antigravity.Client.ResolveGroundingRedirects）。要在 Close 之前调用。
func (resp *Response) ResolveGroundingRedirects(ctx context.Context, links []string) map[string]string {
	return resp.relay.client.ResolveGroundingRedirects(ctx, resp.call.lease.Account.ProxyURL, links)
}

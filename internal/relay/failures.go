package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/logx"
	"github.com/shiceai/kiro2api/internal/store"
)

// 没拿到上游响应就失败的请求也记一条用量，用量页能看到客户端为什么失败。拿到了上游响应的失败由 recordFailure 记。

// 这类失败在用量详情里的原因分类（上游错误的分类见 antigravity.ErrorKind）。
const (
	KindNoAccount       = "no_account"        // 没有可用账号（都在冷却、并发满了等不到名额）
	KindModelNotFound   = "model_not_found"   // 没有账号的目录能解析出请求的模型
	KindCanceled        = "canceled"          // 客户端在拿到结果前取消
	KindTransport       = "transport"         // 尝试过的账号都连不上上游（或取不到令牌）
	KindProxy           = "proxy"             // 最后尝试的账号连不上它绑定的代理（请求没到上游）
	KindKeyQuota        = "key_quota"         // API Key 的 Token 额度用完
	KindModelNotAllowed = "model_not_allowed" // API Key 不允许请求这个模型
	KindClientFiltered  = "client_filtered"   // system 提示词命中客户端名称过滤的拦截规则
	KindRemoteImage     = "remote_image"      // 远程图片 URL 下载/内联失败
	// KindResponseTooLarge：上游非流式响应超过大小上限（antigravity.ErrResponseTooLarge），生成完成了但结果给不了客户端。
	KindResponseTooLarge = "response_too_large"
	// KindRequestRejected：rejectedAccounts 个账号都对同一请求回了不带原因码、不带恢复时间的 429（账号额度快照没显示已用完），
	// 按请求本身被上游拒绝处理（同时段别的请求在这些账号上照常成功）。也用作这时缩短后的冷却原因。
	KindRequestRejected = "request_rejected"
)

// 失败来源：用量页给失败记录标出错误是谁给的，并按它筛选（上游错误、本地错误）。
const (
	SourceUpstream = "upstream" // 上游返回了错误
	SourceGateway  = "gateway"  // 网关自己拦下或中止，没有发往上游（或不再等上游）
	SourceNetwork  = "network"  // 连不上上游或代理
	SourceClient   = "client"   // 客户端在拿到结果前断开
)

// failureSources 是各失败分类（用量详情的 error.kind）的来源。请求被拒算上游：是上游对多个账号都回了 429，
// 网关只是据此不再换号；没有可用账号、流式空闲超时算网关：起因常在上游，但不再发、断开是网关按设置做的决定。
var failureSources = map[string]string{
	string(antigravity.KindUnauthorized):        SourceUpstream,
	string(antigravity.KindTOSViolation):        SourceUpstream,
	string(antigravity.KindValidationRequired):  SourceUpstream,
	string(antigravity.KindModelForbidden):      SourceUpstream,
	string(antigravity.KindForbidden):           SourceUpstream,
	string(antigravity.KindLocationUnsupported): SourceUpstream,
	string(antigravity.KindQuotaExhausted):      SourceUpstream,
	string(antigravity.KindRateLimit):           SourceUpstream,
	string(antigravity.KindModelCapacity):       SourceUpstream,
	string(antigravity.KindServerError):         SourceUpstream,
	string(antigravity.KindNotFound):            SourceUpstream,
	string(antigravity.KindClientError):         SourceUpstream,
	KindRequestRejected:                         SourceUpstream,
	KindKeyQuota:                                SourceGateway,
	KindModelNotAllowed:                         SourceGateway,
	KindClientFiltered:                          SourceGateway,
	KindContextRejected:                         SourceGateway,
	KindPoolPaused:                              SourceGateway,
	KindRemoteImage:                             SourceGateway,
	KindModelNotFound:                           SourceGateway,
	KindNoAccount:                               SourceGateway,
	KindResponseTooLarge:                        SourceGateway,
	KindStreamIdle:                              SourceGateway,
	KindTransport:                               SourceNetwork,
	KindProxy:                                   SourceNetwork,
	KindCanceled:                                SourceClient,
}

// FailureSource 返回失败分类的来源（Source*），不认识的分类（老记录没有分类）返回空。
func FailureSource(kind string) string {
	return failureSources[kind]
}

// callerKinds 是调用方自己造成的失败：请求本身有错（上游回 4xx）、上游找不到模型（多半是模型已下线，调用方该换模型）、
// 客户端断开、被 Key 的额度或允许的模型、客户端过滤、被拒上下文拦下、远程图片下载失败、模型不存在、非流式响应太大
// （该用流式）。概览的请求健康不把它们算进可用率。
var callerKinds = map[string]bool{
	string(antigravity.KindClientError): true,
	string(antigravity.KindNotFound):    true,
	KindCanceled:                        true,
	KindKeyQuota:                        true,
	KindModelNotAllowed:                 true,
	KindClientFiltered:                  true,
	KindContextRejected:                 true,
	KindRemoteImage:                     true,
	KindModelNotFound:                   true,
	KindResponseTooLarge:                true,
}

// CallerFailure 报告失败分类是不是调用方自己造成的（见 callerKinds）。
func CallerFailure(kind string) bool {
	return callerKinds[kind]
}

// FailureKinds 返回来源是 sources 之一的失败分类，按字母排序。
func FailureKinds(sources ...string) []string {
	var out []string
	for kind, src := range failureSources {
		if slices.Contains(sources, src) {
			out = append(out, kind)
		}
	}
	slices.Sort(out)
	return out
}

// 请求被拒的判定：同一请求在 rejectedAccounts 个不同账号上都遇到不带原因码、不带恢复时间的 429（见 rejectedCandidate），就不再换号，
// 这些账号因这次请求进入的冷却缩短到 rejectedCooldown、也不计入连续限流（不让之后的冷却翻倍）。一条上游不接受的
// 请求不应让这个模型在所有账号上停一两分钟、误伤别人；真的是所有账号同时被限流时，短冷却仍能挡住连打。
const (
	rejectedAccounts = 2
	rejectedCooldown = 10 * time.Second
)

// proxyPause 是账号的代理连不上时暂停调度的时长：代理恢复后很快能重新用上，也不至于每个请求都先撞一次。
const proxyPause = time.Minute

// StatusClientClosed 是客户端取消请求时记的状态码（nginx 的约定），客户端实际上收不到它。
const StatusClientClosed = 499

// clientUA 把调用方的 User-Agent 截到能记进用量的长度。
func clientUA(ua string) string {
	if len(ua) > userAgentLimit {
		return ua[:userAgentLimit]
	}
	return ua
}

// noResponseKind 判断没拿到上游响应的失败属于哪一类。最后一次尝试是连不上（含流式第一帧之前断开、空闲超时）时
// 按那次尝试的分类记。
func noResponseKind(err *Error, tr *trace) string {
	switch {
	case errors.Is(err.Err, ErrModelNotFound):
		return KindModelNotFound
	case errors.Is(err.Err, context.Canceled), errors.Is(err.Err, context.DeadlineExceeded):
		return KindCanceled
	case errors.Is(err.Err, antigravity.ErrResponseTooLarge):
		return KindResponseTooLarge
	}
	if n := len(tr.attempts); n > 0 && connectFailure(tr.attempts[n-1].Result) {
		return tr.attempts[n-1].Result
	}
	return KindNoAccount
}

// connectFailure 报告尝试结果是不是没拿到可用的上游响应：连不上上游、连不上代理、流式第一帧之前空闲超时。
func connectFailure(result string) bool {
	return result == KindTransport || result == KindProxy || result == KindStreamIdle
}

// recordNoResponse 为没拿到任何上游响应就失败的请求记一条用量：状态码是返回给客户端的（客户端取消记 499），
// 账号是最后尝试的那个（没尝试过为 0），详情里带尝试列表和失败原因。
func (r *Relay) recordNoResponse(ctx context.Context, req Request, tr *trace, err *Error) {
	kind := noResponseKind(err, tr)
	status := err.Status
	// 失败说明记真正的原因：取消、连不上时回给客户端的是通用说明（upstream is temporarily unavailable），
	// 记进用量没有信息量，还会让人以为是上游出了问题。
	msg := err.Message
	var accountID int64
	if n := len(tr.attempts); n > 0 {
		last := tr.attempts[n-1]
		accountID = last.AccountID
		if connectFailure(kind) && last.Error != "" {
			msg = last.Error
		}
	}
	if kind == KindCanceled {
		status, msg = StatusClientClosed, "客户端在拿到结果前断开"
	}
	var timings *store.UsageTimings
	if wait := tr.cooldownWaitMs(); wait != nil {
		timings = &store.UsageTimings{CooldownWaitMs: wait}
	}
	r.enqueueUsage(r.rejectedRecord(ctx, req, tr.start, accountID, status, store.UsageDetail{
		Timings:    timings,
		Attempts:   tr.attempts,
		Error:      &store.UsageError{Kind: kind, Message: msg},
		FakeStream: req.FakeStream,
	}))
}

// RecordRejected 记一条在网关这一层就被拒绝、没有经过上游的请求（API Key 的额度用完、不允许该模型）。
// start 是收到请求的时间，status 是返回给客户端的状态码。
func (r *Relay) RecordRejected(ctx context.Context, req Request, start time.Time, status int, kind, message string) {
	r.enqueueUsage(r.rejectedRecord(ctx, req, start, 0, status, store.UsageDetail{
		Error:      &store.UsageError{Kind: kind, Message: message},
		FakeStream: req.FakeStream,
	}))
}

func (r *Relay) rejectedRecord(ctx context.Context, req Request, start time.Time, accountID int64, status int, detail store.UsageDetail) *store.UsageRecord {
	now := time.Now()
	detail.WebSearch = req.webSearchDetail()
	raw, err := json.Marshal(detail)
	if err != nil {
		slog.ErrorContext(ctx, "用量详情序列化失败", "err", err)
	}
	return &store.UsageRecord{
		RequestID:    logx.RequestID(ctx),
		APIKeyID:     req.APIKeyID,
		AccountID:    accountID,
		RequestModel: req.requestModel(),
		Protocol:     req.Protocol,
		StatusCode:   status,
		Stream:       req.Stream,
		LatencyMs:    now.Sub(start).Milliseconds(),
		CreatedAt:    now.UnixMilli(),
		ClientIP:     req.ClientIP,
		UserAgent:    clientUA(req.UserAgent),
		Detail:       raw,
	}
}

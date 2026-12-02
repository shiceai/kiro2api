package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/pool"
	"github.com/shiceai/kiro2api/internal/relay"
	"github.com/shiceai/kiro2api/internal/store"
)

// --- 账号 ---

type accountView struct {
	ID             int64  `json:"id"`
	Email          string `json:"email"`
	Name           string `json:"name"`
	ProjectID      string `json:"project_id"`
	UserProjectID  string `json:"user_project_id"`
	UserAgent      string `json:"user_agent"` // 实际发给上游的 UA（设备画像或统一 UA）
	Status         string `json:"status"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	// State 是账号此刻在号池里的状态（ok、cooling、paused、pending，见 classifyAccount），账号页按它筛选，和概览的号池状态一致。
	State string `json:"state"`
	// MaxConcurrency 是单独设置的并发上限，0 表示跟随全局默认值（见列表接口的 default_concurrency）。
	MaxConcurrency int `json:"max_concurrency"`
	// InFlight 是该账号此刻进行中的生成请求数（实时并发占用），取视图时的快照；/live 接口可轮询刷新。
	InFlight int `json:"in_flight"`
	// Warmup 是新号预热的情况（进度、压低后的并发上限、请求间隔），只在预热开启且还没预热完时有；/live 接口可轮询刷新。
	Warmup     *warmupStateView        `json:"warmup,omitempty"`
	Cooldowns  []cooldownView          `json:"cooldowns"`
	ModelCount int                     `json:"model_count"`
	Models     []antigravity.ModelInfo `json:"models"`
	// ModelsRefreshedAt 是模型目录（含额度）上次刷新的 Unix 毫秒。
	ModelsRefreshedAt int64 `json:"models_refreshed_at"`
	// Subscription 是订阅档位，升级前导入、还没检查过的账号为 null。
	Subscription *subscriptionView `json:"subscription"`
	SyncedAt     int64             `json:"synced_at"`
	CreatedAt    int64             `json:"created_at"`
	// Proxy 是绑定的代理（不含地址和密码），直连为 null；ProxyPausedUntil 是代理连不上后暂停调度的截止
	// （Unix 毫秒），0 表示没有暂停。
	Proxy            *accountProxyView `json:"proxy"`
	ProxyPausedUntil int64             `json:"proxy_paused_until"`
	// WeeklyQuota 是账号自己的每周额度开关（空串跟随全局，on、off），WeeklyQuotaOn 是实际是否拉取。
	// QuotaSummary 是上次拉到的分组额度（含每周额度），没拉过为 null；QuotaSummaryAt 是拉到的 Unix 毫秒。
	WeeklyQuota    string                    `json:"weekly_quota"`
	WeeklyQuotaOn  bool                      `json:"weekly_quota_on"`
	QuotaSummary   *antigravity.QuotaSummary `json:"quota_summary"`
	QuotaSummaryAt int64                     `json:"quota_summary_at"`
	// GroupID 是所在的分组，0 表示未分组；分组名称从分组列表接口取。
	GroupID int64 `json:"group_id"`
	// Tags 是账号的标签，按添加先后排。
	Tags []string `json:"tags"`
}

// accountProxyView 是账号绑定的代理。
type accountProxyView struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	EgressIP      string `json:"egress_ip"`
	EgressCountry string `json:"egress_country"`
	CheckError    string `json:"check_error,omitempty"`
	// Status 是代理的启停：停用时这个账号暂停调度。
	Status string `json:"status"`
}

// accountSnapshot 是构造账号视图用的运行状态和代理，列表接口只取一次。
type accountSnapshot struct {
	cooldowns map[int64][]pool.CooldownInfo
	paused    map[int64]time.Time
	inflight  map[int64]int
	warmup    map[int64]pool.WarmupState
	proxies   map[int64]*store.Proxy
}

func (s *Service) accountSnapshot(ctx context.Context) accountSnapshot {
	snap := accountSnapshot{cooldowns: s.relay.Cooldowns(), paused: s.relay.Paused(), inflight: s.relay.InFlight(),
		warmup: s.relay.WarmupStatus(), proxies: map[int64]*store.Proxy{}}
	proxies, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		slog.ErrorContext(ctx, "读取代理失败，账号视图里不显示代理", "err", err)
	}
	for _, p := range proxies {
		snap.proxies[p.ID] = p
	}
	return snap
}

// subscriptionView 是账号的订阅档位和检查时间。
type subscriptionView struct {
	antigravity.Subscription
	// Downgraded 表示从付费档位降到了 Starter（订阅可能已失效），一直是 Starter 的免费账号不算；Tier 是套餐档次
	// （free、pro、ultra，认不出时为空）。
	Downgraded bool   `json:"downgraded"`
	Tier       string `json:"tier"`
	CheckedAt  int64  `json:"checked_at"`
}

// cooldownView 是账号某个模型生效中的冷却。
type cooldownView struct {
	Model  string `json:"model"`
	Until  int64  `json:"until"` // Unix 毫秒
	Reason string `json:"reason"`
}

func (s *Service) toAccountView(ctx context.Context, a *store.Account) accountView {
	return s.toAccountViewWith(a, s.accountSnapshot(ctx))
}

// toAccountViewWith 用给定的快照构造视图，列表接口只取一次快照。
func (s *Service) toAccountViewWith(a *store.Account, snap accountSnapshot) accountView {
	cooldowns := snap.cooldowns
	models := antigravity.UnmarshalModels(a.ModelsJSON)
	var sub *subscriptionView
	if a.SubscriptionJSON != "" {
		parsed := antigravity.UnmarshalSubscription(a.SubscriptionJSON)
		sub = &subscriptionView{Subscription: parsed, Downgraded: parsed.Downgraded(), Tier: parsed.Tier(), CheckedAt: a.SubscriptionCheckedAt}
	}
	cds := make([]cooldownView, 0, len(cooldowns[a.ID]))
	for _, c := range cooldowns[a.ID] {
		cds = append(cds, cooldownView{Model: c.Model, Until: c.Until.UnixMilli(), Reason: c.Reason})
	}
	var warm *warmupStateView
	if w, ok := snap.warmup[a.ID]; ok {
		warm = toWarmupStateView(w)
	}
	return accountView{
		ID:                a.ID,
		Email:             a.Email,
		Name:              a.Name,
		ProjectID:         a.ProjectID,
		UserProjectID:     a.UserProjectID,
		UserAgent:         s.client.UserAgentFor(a.UserAgent, a.Email),
		Status:            a.Status,
		DisabledReason:    a.DisabledReason,
		State:             classifyAccount(a, snap, s.relay.Policy().RequireProxy).state(),
		MaxConcurrency:    a.MaxConcurrency,
		InFlight:          snap.inflight[a.ID],
		Warmup:            warm,
		Cooldowns:         cds,
		ModelCount:        len(models),
		Models:            models,
		ModelsRefreshedAt: a.ModelsRefreshedAt,
		Subscription:      sub,
		SyncedAt:          a.SyncedAt,
		CreatedAt:         a.CreatedAt,
		Proxy:             accountProxy(snap.proxies[a.ProxyID]),
		ProxyPausedUntil:  unixMilli(snap.paused[a.ID]),
		WeeklyQuota:       a.WeeklyQuota,
		WeeklyQuotaOn:     s.relay.WeeklyQuotaOn(a),
		QuotaSummary:      antigravity.UnmarshalQuotaSummary(a.QuotaSummaryJSON),
		QuotaSummaryAt:    a.QuotaSummaryAt,
		GroupID:           a.GroupID,
		Tags:              a.Tags,
	}
}

// unixMilli 把时间换成 Unix 毫秒，零值为 0。
func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func accountProxy(p *store.Proxy) *accountProxyView {
	if p == nil {
		return nil
	}
	return &accountProxyView{ID: p.ID, Name: p.Name, EgressIP: p.EgressIP, EgressCountry: p.EgressCountry,
		CheckError: p.CheckError, Status: p.Status}
}

func (s *Service) adminListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListAccounts(r.Context(), s.enc)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	snap := s.accountSnapshot(r.Context())
	views := make([]accountView, 0, len(accounts))
	for _, a := range accounts {
		views = append(views, s.toAccountViewWith(a, snap))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": views,
		// concurrency_defaults 是按套餐档次的默认并发上限（free、pro、ultra），账号没单独设置时按它的档次取，认不出档次按 pro。
		"concurrency_defaults": s.relay.Policy().Concurrency,
		// low_quota 是避让阈值（百分比），剩余额度低于它的模型在管理端标出。
		"low_quota": schedulingFromPolicy(s.relay.Policy()).LowQuota,
		// quota_refresh 是后台刷新额度的间隔（秒，0 为不刷新），管理端据此提示额度可能已过期；
		// weekly_quota 是每周额度的全局开关，账号跟随全局时显示它。
		"quota_refresh": schedulingFromPolicy(s.relay.Policy()).QuotaRefresh,
		"weekly_quota":  s.relay.Policy().WeeklyQuota,
	})
}

// accountSettingsRequest 是账号单独设置的修改，只改给了的字段。
type accountSettingsRequest struct {
	// MaxConcurrency 是并发上限，0 表示跟随全局默认值。
	MaxConcurrency *int `json:"max_concurrency"`
	// WeeklyQuota 是每周额度开关：空串跟随全局，on、off。
	WeeklyQuota *string `json:"weekly_quota"`
	// GroupID 是所在的分组，0 表示移出分组。
	GroupID *int64 `json:"group_id"`
	// Tags 是账号的全部标签（整体替换），空数组表示清空。
	Tags *[]string `json:"tags"`
}

func (s *Service) adminUpdateAccountSettings(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req accountSettingsRequest
	if !decodeAdminJSON(w, r, 1<<12, &req) {
		return
	}
	if req.MaxConcurrency != nil && (*req.MaxConcurrency < 0 || *req.MaxConcurrency > 64) {
		adminError(w, http.StatusBadRequest, "max_concurrency must be between 0 and 64 (0 follows the global default)")
		return
	}
	if req.WeeklyQuota != nil && *req.WeeklyQuota != "" && *req.WeeklyQuota != store.WeeklyQuotaOn && *req.WeeklyQuota != store.WeeklyQuotaOff {
		adminError(w, http.StatusBadRequest, "weekly_quota must be empty (follow the global setting), on or off")
		return
	}
	if req.MaxConcurrency == nil && req.WeeklyQuota == nil && req.GroupID == nil && req.Tags == nil {
		adminError(w, http.StatusBadRequest, "nothing to change")
		return
	}
	var tags []string
	if req.Tags != nil {
		var err error
		if tags, err = normalizeTags(*req.Tags); err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.GroupID != nil {
		if *req.GroupID < 0 {
			adminError(w, http.StatusBadRequest, "group_id must not be negative (0 removes the account from its group)")
			return
		}
		if err := s.checkGroups(r.Context(), []int64{*req.GroupID}); err != nil {
			writeGroupError(w, err)
			return
		}
	}
	var err error
	if req.MaxConcurrency != nil {
		err = s.store.SetAccountMaxConcurrency(r.Context(), id, *req.MaxConcurrency)
	}
	if err == nil && req.WeeklyQuota != nil {
		err = s.store.SetAccountWeeklyQuota(r.Context(), id, *req.WeeklyQuota)
	}
	if err == nil && req.GroupID != nil {
		var n int64
		if n, err = s.store.SetAccountsGroup(r.Context(), []int64{id}, *req.GroupID); err == nil && n == 0 {
			err = store.ErrNotFound
		}
	}
	if err == nil && req.Tags != nil {
		err = s.store.SetAccountTags(r.Context(), id, tags)
	}
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "account not found")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	attrs := []any{"account_id", id}
	if req.MaxConcurrency != nil {
		attrs = append(attrs, "max_concurrency", *req.MaxConcurrency)
	}
	if req.WeeklyQuota != nil {
		attrs = append(attrs, "weekly_quota", *req.WeeklyQuota)
	}
	if req.GroupID != nil {
		attrs = append(attrs, "group_id", *req.GroupID)
	}
	if req.Tags != nil {
		attrs = append(attrs, "tags", tags)
	}
	slog.InfoContext(r.Context(), "已修改账号设置", attrs...)
	s.reloadAccounts(r.Context())
	a, err := s.store.GetAccount(r.Context(), s.enc, id)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 刚开启每周额度的启用账号立即拉一次，不用等下次后台刷新。
	if req.WeeklyQuota != nil && a.Enabled() && s.relay.WeeklyQuotaOn(a) {
		ctx, cancel := context.WithTimeout(r.Context(), quotaSummaryTimeout)
		if s.relay.SyncQuotaSummary(ctx, a) {
			s.reloadAccounts(r.Context()) // 选号马上用上新拉到的每周额度
			if fresh, err := s.store.GetAccount(r.Context(), s.enc, id); err == nil {
				a = fresh
			}
		}
		cancel()
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": s.toAccountView(r.Context(), a)})
}

// adminSyncAccount 手动同步账号：刷新令牌、重新取项目和模型目录（含额度）。
// refresh token 已失效（invalid_grant）时和请求链路一样停用账号，原因写法一致，重新授权后自动启用。
func (s *Service) adminSyncAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := s.store.GetAccount(r.Context(), s.enc, id)
	if err != nil {
		adminError(w, http.StatusNotFound, "account not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
	defer cancel()
	warning, err := s.syncAccount(ctx, a)
	if err != nil {
		slog.WarnContext(ctx, "同步账号失败", "account_id", id, "err", err)
		if antigravity.IsInvalidGrant(err) {
			s.disableInvalidGrant(r.Context(), id)
		}
		syncError(w, err)
		return
	}
	slog.InfoContext(ctx, "已同步账号", "account_id", id, "email", a.Email, "warning", warning)
	writeJSON(w, http.StatusOK, map[string]any{"account": s.toAccountView(ctx, a), "warning": warning})
}

// syncTimeout 是一次手动同步（刷新令牌加三个控制面调用）的总时限。
const syncTimeout = 60 * time.Second

// quotaSummaryTimeout 是开启每周额度后立即拉一次的时限，超时就等后台刷新。
const quotaSummaryTimeout = 20 * time.Second

// syncError 把同步失败写成管理端直接显示的中文原因（管理端标题里已经有"同步失败"）。
// refresh token 已失效时带 code=invalid_grant，管理端据此提示重新授权。
func syncError(w http.ResponseWriter, err error) {
	switch {
	case antigravity.IsInvalidGrant(err):
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": relay.ReasonInvalidGrant + "，账号已停用",
			"code":  "invalid_grant",
		})
	case errors.Is(err, context.DeadlineExceeded):
		adminError(w, http.StatusGatewayTimeout, "上游 "+strconv.Itoa(int(syncTimeout.Seconds()))+" 秒内没有完成同步，稍后再试")
	case antigravity.IsProxyError(err):
		adminError(w, http.StatusBadGateway, proxyFailure(err))
	default:
		adminError(w, http.StatusBadGateway, "请求上游出错："+err.Error())
	}
}

// disableInvalidGrant 停用 refresh token 已失效的账号（手动停用的也把原因改成失效，重新授权后会自动启用）。
func (s *Service) disableInvalidGrant(ctx context.Context, id int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.SetAccountStatus(ctx, id, store.StatusDisabled, relay.ReasonInvalidGrant); err != nil {
		slog.ErrorContext(ctx, "停用失效账号失败", "account_id", id, "err", err)
		return
	}
	slog.WarnContext(ctx, "已自动停用账号", "account_id", id, "reason", relay.ReasonInvalidGrant)
	s.reloadAccounts(ctx)
}

func (s *Service) adminSetAccountStatus(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		if err := s.store.SetAccountStatus(r.Context(), id, status, ""); err != nil {
			adminError(w, http.StatusInternalServerError, err.Error())
			return
		}
		slog.InfoContext(r.Context(), "已修改账号状态", "account_id", id, "status", status)
		s.reloadAccounts(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Service) adminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteAccount(r.Context(), id); err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已删除账号", "account_id", id)
	s.reloadAccounts(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminBatchAccounts 批量启用、停用、删除账号，设置分组（set_group，group_id 为 0 表示移出分组），加、去标签
// （add_tags、remove_tags）：一个事务落库，号池只重新加载一次。批量同步要请求上游，由管理端逐个调同步接口，不在这里做。
func (s *Service) adminBatchAccounts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action  string   `json:"action"`
		IDs     []int64  `json:"ids"`
		GroupID int64    `json:"group_id"`
		Tags    []string `json:"tags"`
	}
	if !decodeAdminJSON(w, r, 1<<16, &req) {
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 1000 {
		adminError(w, http.StatusBadRequest, "ids must have 1-1000 items")
		return
	}
	var n int64
	var err error
	switch req.Action {
	case "enable":
		n, err = s.store.SetAccountsStatus(r.Context(), req.IDs, store.StatusEnabled)
	case "disable":
		n, err = s.store.SetAccountsStatus(r.Context(), req.IDs, store.StatusDisabled)
	case "delete":
		n, err = s.store.DeleteAccounts(r.Context(), req.IDs)
	case "set_group":
		if req.GroupID < 0 {
			adminError(w, http.StatusBadRequest, "group_id must not be negative (0 removes the accounts from their group)")
			return
		}
		if err := s.checkGroups(r.Context(), []int64{req.GroupID}); err != nil {
			writeGroupError(w, err)
			return
		}
		n, err = s.store.SetAccountsGroup(r.Context(), req.IDs, req.GroupID)
	case "add_tags", "remove_tags":
		tags, terr := normalizeTags(req.Tags)
		if terr == nil && len(tags) == 0 {
			terr = errors.New("请填写标签")
		}
		if terr != nil {
			adminError(w, http.StatusBadRequest, terr.Error())
			return
		}
		req.Tags = tags
		if req.Action == "add_tags" {
			err = s.store.AddAccountsTags(r.Context(), req.IDs, tags)
		} else {
			err = s.store.RemoveAccountsTags(r.Context(), req.IDs, tags)
		}
		n = int64(len(req.IDs))
	default:
		adminError(w, http.StatusBadRequest, "action must be enable, disable, delete, set_group, add_tags or remove_tags")
		return
	}
	if errors.Is(err, store.ErrTooManyTags) {
		adminError(w, http.StatusBadRequest, "有账号加上这些标签后超过 "+strconv.Itoa(store.AccountTagsMax)+" 个，没有加")
		return
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "已批量处理账号", "action", req.Action, "ids", req.IDs, "group_id", req.GroupID, "tags", req.Tags, "affected", n)
	s.reloadAccounts(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"affected": n})
}

// adminTestAccount 用指定账号发一条测试消息（见 relay.Probe），返回结果；检测失败也是 200，结果里说明原因。
// 拿到上游响应的检测记进用量，API Key 为 relay.ProbeKeyID（0），调用方是管理端。
func (s *Service) adminTestAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if !decodeAdminJSON(w, r, 1<<12, &req) {
		return
	}
	res, err := s.relay.Probe(r.Context(), id, relay.Request{Model: strings.TrimSpace(req.Model), ClientIP: clientIP(r), UserAgent: r.UserAgent()})
	switch {
	case errors.Is(err, store.ErrNotFound):
		adminError(w, http.StatusNotFound, "account not found")
		return
	case errors.Is(err, relay.ErrProbeModel):
		adminError(w, http.StatusBadRequest, "账号的模型目录里没有这个模型")
		return
	case err != nil:
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// accountErrorLimit 是账号详情里"最近错误"的条数。
const accountErrorLimit = 10

// adminAccountStats 返回账号详情的统计：since（Unix 毫秒，默认近 24 小时）以来各模型的尝试次数、成功次数、
// 成功尝试的平均耗时，以及最近的失败尝试，按每次上游尝试统计，见 store.AccountModelStats；
// 费用按最终用这个账号的请求合计（见 store.AccountCostSince）。
func (s *Service) adminAccountStats(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	since := time.Now().Add(-24 * time.Hour).UnixMilli()
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			adminError(w, http.StatusBadRequest, "since must be a Unix millisecond timestamp")
			return
		}
		since = n
	}
	models, err := s.store.AccountModelStats(r.Context(), id, since)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	errs, err := s.store.AccountRecentErrors(r.Context(), id, since, accountErrorLimit)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cost, err := s.store.AccountCostSince(r.Context(), id, since)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "recent_errors": errs, "cost_nanos": cost})
}

// --- 概览 ---

// overviewSince 解析概览的统计起点。管理端传浏览器本地的今天零点（概览按当日统计；时区以浏览器为准，服务器
// 可能是 UTC）；必须是最近 48 小时内、不晚于现在的 Unix 毫秒（零点最多在 24 小时前，夏令时等留出余量）。
// 不传时按近 24 小时：当前整点小时往前 23 个小时。
func overviewSince(raw string, now time.Time) (int64, error) {
	if raw == "" {
		return now.Truncate(time.Hour).Add(-23 * time.Hour).UnixMilli(), nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v > now.UnixMilli() || v < now.Add(-48*time.Hour).UnixMilli() {
		return 0, errors.New("since 应是最近 48 小时内的 Unix 毫秒")
	}
	return v, nil
}

// adminLive 返回实时并发：各账号当前进行中的生成请求数（账号 ID → 占用）和总数，供账号页和概览页轮询刷新；
// warmup 是还在新号预热的账号（账号 ID → 进度、压低后的并发上限、请求间隔），预热关闭时为空。
// 只读号池内存，不读库；now 是服务器时间（Unix 毫秒），前端据此对齐"已更新"的时间。
func (s *Service) adminLive(w http.ResponseWriter, r *http.Request) {
	inflight := s.relay.InFlight()
	total := 0
	for _, n := range inflight {
		total += n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"in_flight":  inflight,
		"total":      total,
		"warmup":     warmupStateViews(s.relay.WarmupStatus()),
		"pool_pause": s.currentPoolPause(r.Context()),
		"now":        time.Now().UnixMilli(),
	})
}

// fillHours 把只含有记录小时的聚合结果补成从 since 起连续 n 个小时，没有记录的小时计 0。
func fillHours(since int64, n int, rows []*store.HourlyUsage) []*store.HourlyUsage {
	out := make([]*store.HourlyUsage, n)
	for i := range out {
		out[i] = &store.HourlyUsage{Start: since + int64(i)*time.Hour.Milliseconds()}
	}
	for _, r := range rows {
		if i := (r.Start - since) / time.Hour.Milliseconds(); i >= 0 && i < int64(n) {
			out[i] = r
		}
	}
	return out
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		adminError(w, http.StatusBadRequest, "invalid id")
		return 0, false
	}
	return id, true
}

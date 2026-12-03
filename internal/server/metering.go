package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"

	"github.com/shiceai/kiro2api/internal/relay"
)

// 用量口径（设置 → 价格）：扣除 Kiro 系统提示（默认开，见 relay/overhead.go）、模拟提示缓存（默认开，见
// internal/promptcache；缓存表关停时存进数据目录，启动时读回）、下游计费倍率（默认不设）和 credit 单价（默认 0.02 美元，
// Kiro 付费套餐里 credit 的价格）。下游计费 = 官方价费用 × 倍率，credit 折合美元 = credit × 单价，都只在管理端显示、
// 按当前设置算（改了以后历史记录也按新值显示）。按 credit 对齐（默认关，见 relay/creditalign.go）用下游倍率和 credit
// 单价之比当目标，改的是报给下游、记进用量的缓存读写分配。

// meteringSettings 是用量口径的设置。
type meteringSettings struct {
	// DeductSystemPrompt 为真时，按上下文占用折算的输入扣掉 Kiro 自带的系统提示。
	DeductSystemPrompt bool `json:"deduct_system_prompt"`
	// SimulateCache 为真时，Claude 模型的请求按官方规则模拟提示缓存，报缓存读写。
	SimulateCache bool `json:"simulate_cache"`
	// DownstreamRate 是下游计费倍率，0 表示不设（管理端不显示下游计费）。
	DownstreamRate float64 `json:"downstream_rate"`
	// CreditPrice 是每个 credit 折合多少美元，0 表示不折合（管理端不显示折合金额）。
	CreditPrice float64 `json:"credit_price"`
	// AlignToCredit 为真时，缓存读写的分配按 credit 调整，让下游计费（官方价费用 × 倍率）等于 credit 折算；
	// 要先设下游倍率和 credit 单价。
	AlignToCredit bool `json:"align_to_credit"`
}

// alignRatio 是按 credit 对齐的比例：每个 credit 对应多少美元的官方价费用（credit 单价 ÷ 下游倍率），不对齐时为 0。
func (v meteringSettings) alignRatio() float64 {
	if !v.AlignToCredit || v.DownstreamRate <= 0 || v.CreditPrice <= 0 {
		return 0
	}
	return v.CreditPrice / v.DownstreamRate
}

// maxDownstreamRate 是下游计费倍率的上限，maxCreditPrice 是 credit 单价的上限（美元）。
const (
	maxDownstreamRate = 100
	maxCreditPrice    = 100
)

// meteringSetting 存在 settings 的 metering 键。
var meteringSetting = jsonSetting[meteringSettings]{
	key:   "metering",
	name:  "用量口径设置",
	limit: 1 << 10,
	defaults: func() meteringSettings {
		return meteringSettings{DeductSystemPrompt: true, SimulateCache: true, CreditPrice: 0.02}
	},
	validate: func(v meteringSettings) error {
		if math.IsNaN(v.DownstreamRate) || v.DownstreamRate < 0 || v.DownstreamRate > maxDownstreamRate {
			return errors.New("下游计费倍率应在 0～100，0 表示不设")
		}
		if math.IsNaN(v.CreditPrice) || v.CreditPrice < 0 || v.CreditPrice > maxCreditPrice {
			return errors.New("credit 单价应在 0～100 美元，0 表示不折合")
		}
		if v.AlignToCredit && (v.DownstreamRate <= 0 || v.CreditPrice <= 0) {
			return errors.New("按 credit 对齐要先设下游倍率和 credit 单价")
		}
		return nil
	},
}

// meteringView 是设置页的用量口径卡片：设置和各模型测出的 Kiro 系统提示。
type meteringView struct {
	Settings  meteringSettings       `json:"settings"`
	Overheads []relay.SystemOverhead `json:"overheads"`
}

// promptCacheFile 是提示缓存模拟的缓存表在数据目录里的文件名。
const promptCacheFile = "prompt-cache.bin"

// loadMetering 启动时从库加载设置和测量结果并生效，读回上次关停时存下的缓存表（读不了只记警告）。
func (s *Service) loadMetering(ctx context.Context) error {
	v, err := meteringSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	s.relay.SetDeductSystemPrompt(v.DeductSystemPrompt)
	s.relay.SetSimulateCache(v.SimulateCache)
	s.relay.SetCreditAlign(v.alignRatio())
	if s.cfg.DataDir != "" {
		path := filepath.Join(s.cfg.DataDir, promptCacheFile)
		if n, err := s.relay.PromptCache().Load(path); err != nil {
			slog.WarnContext(ctx, "读回提示缓存的缓存表失败，从空表开始", "err", err)
		} else if n > 0 {
			slog.InfoContext(ctx, "读回提示缓存的缓存表", "entries", n)
		}
	}
	return s.relay.LoadSystemOverheads(ctx)
}

// savePromptCache 关停时把没过期的缓存表存进数据目录，重启、在线升级后接着用。
func (s *Service) savePromptCache(ctx context.Context) {
	if s.cfg.DataDir == "" {
		return
	}
	n, err := s.relay.PromptCache().Save(filepath.Join(s.cfg.DataDir, promptCacheFile))
	if err != nil {
		slog.ErrorContext(ctx, "保存提示缓存的缓存表失败", "err", err)
		return
	}
	slog.InfoContext(ctx, "已保存提示缓存的缓存表", "entries", n)
}

func (s *Service) writeMetering(w http.ResponseWriter, r *http.Request, v meteringSettings) {
	writeJSON(w, http.StatusOK, meteringView{Settings: v, Overheads: s.relay.SystemOverheads()})
}

func (s *Service) adminGetMetering(w http.ResponseWriter, r *http.Request) {
	v, err := meteringSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeMetering(w, r, v)
}

func (s *Service) adminUpdateMetering(w http.ResponseWriter, r *http.Request) {
	base, err := meteringSetting.load(r.Context(), s.store)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	v, ok := meteringSetting.update(w, r, s.store, base)
	if !ok {
		return
	}
	s.relay.SetDeductSystemPrompt(v.DeductSystemPrompt)
	s.relay.SetSimulateCache(v.SimulateCache)
	s.relay.SetCreditAlign(v.alignRatio())
	slog.InfoContext(r.Context(), "已修改用量口径设置", "deduct_system_prompt", v.DeductSystemPrompt,
		"simulate_cache", v.SimulateCache, "downstream_rate", v.DownstreamRate, "credit_price", v.CreditPrice,
		"align_to_credit", v.AlignToCredit)
	s.writeMetering(w, r, v)
}

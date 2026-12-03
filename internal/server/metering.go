package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"

	"github.com/shiceai/kiro2api/internal/relay"
)

// 用量口径（设置 → 价格）：扣除 Kiro 系统提示（默认开，见 relay/overhead.go）和下游计费倍率（默认不设）。
// 下游计费 = 官方价费用 × 倍率，只在管理端显示，按当前倍率算（改倍率后历史记录也按新倍率显示）。

// meteringSettings 是用量口径的设置。
type meteringSettings struct {
	// DeductSystemPrompt 为真时，按上下文占用折算的输入扣掉 Kiro 自带的系统提示。
	DeductSystemPrompt bool `json:"deduct_system_prompt"`
	// DownstreamRate 是下游计费倍率，0 表示不设（管理端不显示下游计费）。
	DownstreamRate float64 `json:"downstream_rate"`
}

// maxDownstreamRate 是下游计费倍率的上限。
const maxDownstreamRate = 100

// meteringSetting 存在 settings 的 metering 键。
var meteringSetting = jsonSetting[meteringSettings]{
	key:      "metering",
	name:     "用量口径设置",
	limit:    1 << 10,
	defaults: func() meteringSettings { return meteringSettings{DeductSystemPrompt: true} },
	validate: func(v meteringSettings) error {
		if math.IsNaN(v.DownstreamRate) || v.DownstreamRate < 0 || v.DownstreamRate > maxDownstreamRate {
			return errors.New("下游计费倍率应在 0～100，0 表示不设")
		}
		return nil
	},
}

// meteringView 是设置页的用量口径卡片：设置和各模型测出的 Kiro 系统提示。
type meteringView struct {
	Settings  meteringSettings       `json:"settings"`
	Overheads []relay.SystemOverhead `json:"overheads"`
}

// loadMetering 启动时从库加载设置和测量结果并生效。
func (s *Service) loadMetering(ctx context.Context) error {
	v, err := meteringSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	s.relay.SetDeductSystemPrompt(v.DeductSystemPrompt)
	return s.relay.LoadSystemOverheads(ctx)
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
	slog.InfoContext(r.Context(), "已修改用量口径设置", "deduct_system_prompt", v.DeductSystemPrompt, "downstream_rate", v.DownstreamRate)
	s.writeMetering(w, r, v)
}

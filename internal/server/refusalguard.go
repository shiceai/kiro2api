package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/kiro2api/internal/notify"
	"github.com/shiceai/kiro2api/internal/relay"
)

// 拒答保护（见 relay/refusalguard.go）的管理接口：列出暂停中的调用方、提前解除；以及它的告警通知。

// refusalPauseView 是暂停中的一个调用方。时间是 Unix 毫秒。
type refusalPauseView struct {
	ID            string `json:"id"`
	Scope         string `json:"scope"` // user、session
	APIKeyID      int64  `json:"api_key_id"`
	APIKeyName    string `json:"api_key_name"`
	EndUser       string `json:"end_user"`
	ClientIP      string `json:"client_ip"`
	Session       string `json:"session"`
	SessionSource string `json:"session_source"`
	Model         string `json:"model"`
	Refusals      int    `json:"refusals"`
	Requests      int    `json:"requests"`
	Strikes       int    `json:"strikes"`
	Since         int64  `json:"since"`
	Until         int64  `json:"until"`
}

// keyNames 返回 API Key 的 ID 到名称；读库失败时为空表。
func (s *Service) keyNames(ctx context.Context) map[int64]string {
	keys, _ := s.store.ListAPIKeys(ctx)
	names := make(map[int64]string, len(keys))
	for _, k := range keys {
		names[k.ID] = k.Name
	}
	return names
}

func (s *Service) adminListRefusalPauses(w http.ResponseWriter, r *http.Request) {
	pauses := s.relay.RefusalPauses()
	out := make([]refusalPauseView, 0, len(pauses))
	var names map[int64]string
	if len(pauses) > 0 {
		names = s.keyNames(r.Context())
	}
	for _, p := range pauses {
		out = append(out, refusalPauseView{
			ID: p.ID, Scope: p.Scope, APIKeyID: p.APIKeyID, APIKeyName: names[p.APIKeyID],
			EndUser: p.EndUser, ClientIP: p.ClientIP, Session: p.Session, SessionSource: p.SessionSource, Model: p.Model,
			Refusals: p.Refusals, Requests: p.Requests, Strikes: p.Strikes, Since: p.Since.UnixMilli(), Until: p.Until.UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": s.relay.Policy().RefusalGuard, "paused": out})
}

// refusalGuardFile 是拒答保护的状态（暂停、第几次、在拦的被拒内容）在数据目录里的文件名，关停时存、启动时读回。
const refusalGuardFile = "refusal-guard.json"

// loadRefusalGuard 启动时读回上次关停时存下的拒答保护状态，读不了只记警告。
func (s *Service) loadRefusalGuard(ctx context.Context) {
	if s.cfg.DataDir == "" {
		return
	}
	n, err := s.relay.LoadRefusalGuard(filepath.Join(s.cfg.DataDir, refusalGuardFile))
	if err != nil {
		slog.WarnContext(ctx, "读回拒答保护的状态失败，从头开始", "err", err)
		return
	}
	if n > 0 {
		slog.InfoContext(ctx, "读回拒答保护的状态", "callers", n)
	}
}

// saveRefusalGuard 关停时把拒答保护的状态存进数据目录，重启、在线升级后暂停和第几次接着算。
func (s *Service) saveRefusalGuard(ctx context.Context) {
	if s.cfg.DataDir == "" {
		return
	}
	n, err := s.relay.SaveRefusalGuard(filepath.Join(s.cfg.DataDir, refusalGuardFile))
	if err != nil {
		slog.ErrorContext(ctx, "保存拒答保护的状态失败", "err", err)
		return
	}
	slog.InfoContext(ctx, "已保存拒答保护的状态", "callers", n)
}

// adminResumeRefusal 提前解除一个调用方的暂停；已经结束或不存在时 resumed 为 false。
func (s *Service) adminResumeRefusal(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"resumed": s.relay.ResumeRefusal(r.Context(), chi.URLParam(r, "id"))})
}

// refusalCallerLabel 是通知里调用方的写法，如"下游用户 42（Key 名称）"。下游用户像邮箱时打码：通知会经过第三方服务器。
func refusalCallerLabel(p *relay.RefusalPause, keyName string) string {
	who := "IP " + p.ClientIP
	if p.EndUser != "" {
		user := p.EndUser
		if strings.Contains(user, "@") {
			user = notify.MaskEmail(user)
		}
		who = "下游用户 " + user
	}
	if p.Scope == relay.RefusalScopeSession {
		who += " 的一个对话"
	}
	if keyName == "" {
		keyName = fmt.Sprintf("#%d", p.APIKeyID)
	}
	return who + "（Key " + keyName + "）"
}

// refusalGuardMessage 是拒答保护的告警：调用方被暂停（同一调用方的会话和用户合在一起限频），或账号冷却；同一对象每小时最多一次。
func (s *Service) refusalGuardMessage(ctx context.Context, e relay.Event) notify.Message {
	if p := e.Refusal; p != nil {
		impact := "暂停期间它的请求返回 403，可在管理端提前解除"
		if p.Scope == relay.RefusalScopeSession {
			impact = "暂停期间这个对话的请求返回 403，同一用户的其它对话不受影响"
		}
		count := fmt.Sprintf("10 分钟内 %d 次，共 %d 个请求", p.Refusals, p.Requests)
		if p.Strikes > 1 {
			count += fmt.Sprintf("；第 %d 次暂停，时长翻倍", p.Strikes)
		}
		return notify.Message{
			Event: notify.EventRefusalGuard, Title: "调用方拒答过多，已暂停", At: e.At,
			Fields: []notify.Field{
				{Label: "调用方", Value: refusalCallerLabel(p, s.keyNames(ctx)[p.APIKeyID])},
				{Label: "模型", Value: p.Model},
				{Label: "拒答", Value: count},
				{Label: "恢复时间", Time: p.Until},
				{Label: "影响", Value: impact},
			},
			Key:      fmt.Sprintf("%s:caller:%d:%s:%s", e.Type, p.APIKeyID, p.EndUser, p.ClientIP),
			Throttle: time.Hour,
		}
	}
	account, egress := s.notifyAccount(ctx, e.AccountID)
	return notify.Message{
		Event: notify.EventRefusalGuard, Title: "账号拒答过多，已冷却", At: e.At,
		Fields: []notify.Field{
			{Label: "账号", Value: account},
			{Label: "代理出口", Value: egress},
			{Label: "拒答", Value: fmt.Sprintf("30 分钟内 %d 次", e.Refusals)},
			{Label: "恢复时间", Time: e.Until},
			{Label: "处理", Value: "账号的全部模型冷却，避免上游限制这个账号的模型"},
		},
		Key:      fmt.Sprintf("%s:account:%d", e.Type, e.AccountID),
		Throttle: time.Hour,
	}
}

package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/kiro2api/internal/store"
)

// Router 构造完整的 HTTP 路由。
func (s *Service) Router() http.Handler {
	r := chi.NewRouter()
	// 客户端 IP 只认可信反代的转发头，见 clientip.go。
	r.Use(realIP(s.trusted))
	r.Use(requestLog)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	// 入站 Gemini、Anthropic 和 OpenAI（Chat Completions、Responses）：API Key 鉴权。/v1 是 /v1beta 的别名。模型名里可以带 /（如 假流式/gemini-2.5-flash），
	// 所以模型部分用通配，见 modelPath。
	r.Group(func(r chi.Router) {
		r.Use(s.apiKeyAuth)
		for _, prefix := range []string{"/v1beta", "/v1"} {
			r.Get(prefix+"/models", s.listModels)
			r.Get(prefix+"/models/*", s.getModel)
			r.Post(prefix+"/models/*", s.handleModelAction)
		}
		// 入站 Anthropic Messages（Claude Code 等），见 anthropic.go；入站 OpenAI Chat Completions，见 openai.go；
		// 入站 OpenAI Responses（Codex 等），见 openai_responses.go。
		// 模型列表三种接口共用 /v1/models，按请求头区分格式（见 inboundProtocol）。
		r.Post("/v1/messages", s.handleMessages)
		r.Post("/v1/messages/count_tokens", s.handleMessagesCountTokens)
		r.Post("/v1/chat/completions", s.handleChatCompletions)
		r.Post("/v1/responses", s.handleResponses)
	})

	// 管理端：先按 IP 白名单（KIRO2API_ADMIN_ALLOW），再校验静态口令。
	r.Route("/api/admin", func(r chi.Router) {
		r.Use(s.adminAllowlist, s.adminAuth)

		r.Get("/session", s.adminSession)
		r.Get("/system", s.adminSystem)
		r.Post("/system/check", s.adminCheckUpdate)
		r.Post("/system/upgrade", s.adminUpgrade)
		r.Post("/system/revert", s.adminRevertUpgrade)
		r.Get("/overview", s.adminOverview)
		r.Get("/live", s.adminLive)
		r.Post("/pool-pause/resume", s.adminResumePool)
		r.Get("/ops/status", s.adminOpsStatus)
		r.Get("/ops/checks", s.adminOpsChecks)
		r.Get("/ops/tasks", s.adminOpsTasks)
		r.Post("/ops/tasks/{name}/run", s.adminRunOpsTask)

		r.Get("/accounts", s.adminListAccounts)
		r.Post("/accounts/import", s.adminImportAccount)
		r.Post("/accounts/oauth/start", s.adminOAuthStart)
		r.Post("/accounts/oauth/complete", s.adminOAuthComplete)
		r.Post("/accounts/batch", s.adminBatchAccounts)
		r.Post("/accounts/{id}/sync", s.adminSyncAccount)
		r.Get("/accounts/{id}/stats", s.adminAccountStats)
		r.Post("/accounts/{id}/test", s.adminTestAccount)
		r.Post("/accounts/{id}/enable", s.adminSetAccountStatus(store.StatusEnabled))
		r.Post("/accounts/{id}/disable", s.adminSetAccountStatus(store.StatusDisabled))
		r.Put("/accounts/{id}/settings", s.adminUpdateAccountSettings)
		r.Delete("/accounts/{id}", s.adminDeleteAccount)
		r.Put("/accounts/{id}/proxy", s.adminSetAccountProxy)
		r.Post("/accounts/assign-proxy", s.adminAssignProxies)
		r.Get("/account-groups", s.adminListGroups)
		r.Post("/account-groups", s.adminCreateGroup)
		r.Put("/account-groups/{id}", s.adminRenameGroup)
		r.Delete("/account-groups/{id}", s.adminDeleteGroup)
		// 标签可能含空格、斜杠，放在请求体里，不放路径。
		r.Post("/account-tags/rename", s.adminRenameTag)
		r.Post("/account-tags/delete", s.adminDeleteTag)

		r.Get("/proxies", s.adminListProxies)
		r.Post("/proxies", s.adminAddProxies)
		r.Post("/proxies/check", s.adminCheckProxies)
		r.Post("/proxies/enable", s.adminSetProxiesStatus(store.StatusEnabled))
		r.Post("/proxies/disable", s.adminSetProxiesStatus(store.StatusDisabled))
		r.Put("/proxies/{id}", s.adminUpdateProxy)
		r.Delete("/proxies/{id}", s.adminDeleteProxy)

		r.Get("/keys", s.adminListKeys)
		r.Post("/keys", s.adminCreateKey)
		r.Put("/keys/{id}", s.adminUpdateKey)
		r.Get("/keys/{id}/stats", s.adminKeyStats)
		r.Get("/models", s.adminModelNames)
		r.Post("/keys/{id}/enable", s.adminSetKeyStatus(store.StatusEnabled))
		r.Post("/keys/{id}/disable", s.adminSetKeyStatus(store.StatusDisabled))
		r.Delete("/keys/{id}", s.adminDeleteKey)

		r.Get("/settings", s.adminGetSettings)
		r.Put("/settings", s.adminUpdateSettings)
		r.Get("/settings/scheduling", s.adminGetScheduling)
		r.Put("/settings/scheduling", s.adminUpdateScheduling)
		r.Get("/settings/client-filter", s.adminGetClientFilter)
		r.Put("/settings/client-filter", s.adminUpdateClientFilter)
		r.Get("/settings/system-prompt", s.adminGetSystemPrompt)
		r.Put("/settings/system-prompt", s.adminUpdateSystemPrompt)
		r.Get("/settings/model-aliases", s.adminGetModelAliases)
		r.Put("/settings/model-aliases", s.adminUpdateModelAliases)
		r.Post("/settings/model-aliases/test", s.adminTestModelAlias)
		r.Get("/settings/model-list", s.adminGetModelList)
		r.Put("/settings/model-list", s.adminUpdateModelList)
		r.Get("/settings/anthropic-compat", s.adminGetAnthropicCompat)
		r.Put("/settings/anthropic-compat", s.adminUpdateAnthropicCompat)
		r.Get("/settings/request-handling", s.adminGetRequestHandling)
		r.Put("/settings/request-handling", s.adminUpdateRequestHandling)
		r.Get("/settings/warmup", s.adminGetWarmup)
		r.Put("/settings/warmup", s.adminUpdateWarmup)
		r.Get("/settings/notify", s.adminGetNotify)
		r.Put("/settings/notify", s.adminUpdateNotify)
		r.Get("/notify/channels", s.adminListNotifyChannels)
		r.Post("/notify/channels", s.adminCreateNotifyChannel)
		r.Put("/notify/channels/{id}", s.adminUpdateNotifyChannel)
		r.Delete("/notify/channels/{id}", s.adminDeleteNotifyChannel)
		r.Post("/notify/channels/{id}/test", s.adminTestNotifyChannel)
		r.Get("/prices", s.adminGetPrices)
		r.Post("/prices/sync", s.adminSyncPrices)
		r.Put("/prices/{model}", s.adminSetPrice)
		r.Delete("/prices/{model}", s.adminDeletePrice)

		r.Get("/usage/logs", s.adminUsageLogs)
		r.Get("/usage/models", s.adminUsageModels)
		r.Get("/usage/logs/{id}", s.adminUsageLog)
		r.Get("/usage/logs/{id}/request-body", s.adminUsageRequestBody)
		r.Get("/usage/request-bodies", s.adminGetRequestCapture)
		r.Put("/usage/request-bodies", s.adminUpdateRequestCapture)
		r.Delete("/usage/request-bodies", s.adminClearRequestBodies)
		r.Get("/rejected-contexts", s.adminGetRejectedContexts)
		r.Put("/rejected-contexts", s.adminUpdateContextBlock)
		r.Delete("/rejected-contexts", s.adminClearRejectedContexts)
		r.Delete("/rejected-contexts/{fingerprint}", s.adminDeleteRejectedContext)
		r.Get("/usage/retention", s.adminGetRetention)
		r.Put("/usage/retention", s.adminUpdateRetention)
		r.Post("/usage/retention/run", s.adminRunPurge)
	})

	// 前端静态资源（SPA 回退），和管理接口一样受 IP 白名单限制。
	r.With(s.adminAllowlist).Handle("/*", spaHandler())

	return r
}

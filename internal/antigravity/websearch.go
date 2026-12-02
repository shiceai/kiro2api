package antigravity

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 联网搜索：官方客户端的搜索走单独的生成请求，信封 requestType 为 web_search，模型用目录 webSearchModelIds 里的
// （见 ModelInfo.WebSearch），请求里只有搜索词、固定的搜索 system 提示词和 googleSearch 工具，上游搜索后回答，
// 来源和逐句引用在 candidates[0].groundingMetadata 里。依据：2.36.0 language_server 里的提示词原文、googleSearch
// 的字段（enhancedContent.imageSearch.maxResultCount、includedDomains）和 web_search 常量；没有搜索请求的实抓，
// 信封用最简形态，2026-11-29 用真实账号实测返回 200。

// webSearchPrompt 是搜索请求的 system 提示词（官方程序里的原文）。
const webSearchPrompt = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

// webSearchImageResults 是 googleSearch.enhancedContent.imageSearch.maxResultCount，取参考项目的默认值。
const webSearchImageResults = 5

// WebSearchRequest 构造搜索请求的 request 对象（执行层的请求体）：搜索词、搜索 system 提示词、googleSearch 工具。
// domains 非空时只在这些网站里搜（googleSearch.includedDomains）。
func WebSearchRequest(query string, domains []string) map[string]any {
	search := map[string]any{"enhancedContent": map[string]any{"imageSearch": map[string]any{"maxResultCount": webSearchImageResults}}}
	if len(domains) > 0 {
		list := make([]any, len(domains))
		for i, d := range domains {
			list[i] = d
		}
		search["includedDomains"] = list
	}
	return map[string]any{
		"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": query}}}},
		"systemInstruction": map[string]any{"role": "user", "parts": []any{map[string]any{"text": webSearchPrompt}}},
		"tools":             []any{map[string]any{"googleSearch": search}},
		"generationConfig":  map[string]any{"candidateCount": 1},
	}
}

// BuildWebSearchEnvelope 把 WebSearchRequest 构造的请求（p.GeminiRequest）包成搜索请求的 v1internal 信封，
// 非流式调用。只用 p 的 ProjectID、WireModel（目录里的搜索模型）和 Email；不带会话字段（sessionId、labels、requestId）。
func BuildWebSearchEnvelope(p BuildParams) ([]byte, error) {
	inner := maps.Clone(p.GeminiRequest) // 换号重试时请求体还要再用，只改副本
	userAgent := bodyUserAgent
	if !isGmail(p.Email) {
		userAgent = bodyUserAgentJetski
		inner["metadata"] = map[string]any{"ideType": "JETSKI"}
	}
	return json.Marshal(map[string]any{
		"project":     p.ProjectID,
		"model":       p.WireModel,
		"userAgent":   userAgent,
		"requestType": "web_search",
		"request":     inner,
	})
}

// groundingRedirectPrefix 是搜索来源的跳转链接前缀：上游给的来源都是它，标题只有域名；不带认证，
// 请求一次就 302 到真实地址（2026-11-29 实测）。官方的 v1internal:rewriteUri 对它返回空，用不上。
// 变量是为了测试时换成本地地址。
var groundingRedirectPrefix = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/"

// redirectResolveTimeout 是解析跳转链接的总时限，超时的保留跳转链接。
const redirectResolveTimeout = 3 * time.Second

// IsGroundingRedirect 报告链接是不是搜索来源的跳转链接。
func IsGroundingRedirect(link string) bool {
	return strings.HasPrefix(link, groundingRedirectPrefix)
}

// ResolveGroundingRedirects 把搜索来源的跳转链接换成真实地址：经账号绑定的代理（proxy，空为直连）并发发 HEAD，
// 不跟随跳转，取 Location。返回解析成功的 跳转链接 → 真实地址；失败、超时或不是跳转链接的不在结果里，
// 调用方保留原链接。
func (c *Client) ResolveGroundingRedirects(ctx context.Context, proxy string, links []string) map[string]string {
	out := map[string]string{}
	rt, err := c.route(proxy)
	if err != nil {
		return out
	}
	client := &http.Client{
		Transport:     rt.control.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, redirectResolveTimeout)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[string]bool{}
	for _, link := range links {
		if seen[link] || !IsGroundingRedirect(link) {
			continue
		}
		seen[link] = true
		wg.Go(func() {
			if target := resolveRedirect(ctx, client, link); target != "" {
				mu.Lock()
				out[link] = target
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

// resolveRedirect 发一次 HEAD，返回 3xx 的 Location（只认 http、https 的绝对地址），失败时返回空串。
func resolveRedirect(ctx context.Context, client *http.Client, link string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, link, nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return ""
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

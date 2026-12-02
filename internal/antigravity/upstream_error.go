package antigravity

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// ErrorKind 是上游非 2xx 响应的分类。账号怎么处理、请求要不要换号由 relay 按分类决定。
type ErrorKind string

const (
	KindUnauthorized       ErrorKind = "unauthorized"        // 401：access token 失效
	KindTOSViolation       ErrorKind = "tos_violation"       // 403：条款封禁，账号被永久停用
	KindValidationRequired ErrorKind = "validation_required" // 403：账号需要额外验证，临时性的
	KindModelForbidden     ErrorKind = "model_forbidden"     // 403：账号无权使用该模型
	KindForbidden          ErrorKind = "forbidden"           // 403：原因不明（订阅校验等）
	// KindLocationUnsupported：上游认为请求来自不支持的地区（按出口 IP 判断），换号也许能走别的出口。
	// 2026-11-30 线上实际是 400 FAILED_PRECONDITION "User location is not supported for the API use."，按原文识别。
	KindLocationUnsupported ErrorKind = "location_unsupported"
	KindQuotaExhausted      ErrorKind = "quota_exhausted" // 429：额度窗口耗尽
	KindRateLimit           ErrorKind = "rate_limit"      // 429：瞬时限流
	KindModelCapacity       ErrorKind = "model_capacity"  // 429/503：模型全局容量不足
	KindServerError         ErrorKind = "server_error"    // 5xx、408
	// KindNotFound：404 "Requested entity was not found."，上游找不到请求指向的东西，生成请求里就是模型。
	// 2026-12-01 线上见过两种：模型刚被上游下线（目录还没刷新），和模型还在时的偶发（同一请求前后都成功）。
	KindNotFound    ErrorKind = "not_found"
	KindClientError ErrorKind = "client_error" // 其它 4xx：请求本身的问题
)

// UpstreamError 是对一个上游非 2xx 响应的分类结果。
type UpstreamError struct {
	Status int
	Kind   ErrorKind
	// Reason 是 ErrorInfo.reason（如 TOS_VIOLATION、QUOTA_EXHAUSTED），没有时为空。
	Reason string
	// Code 是 error.status（如 INVALID_ARGUMENT、RESOURCE_EXHAUSTED）。
	Code string
	// Message 是 error.message，截断到 messageLimit 个字符。
	Message string
	// ResetAt 是上游给出的恢复时间：正文（quotaResetTimeStamp、quotaResetDelay、retryDelay）和
	// Retry-After 头取较晚者；零值表示上游没给，或给的时间已过。
	ResetAt time.Time
	// Raw 是上游错误响应的原文，截到 rawLimit 字节，记进失败请求的用量详情供排查，不发给客户端。
	Raw string
	// Link 是上游给的处理链接：条款封禁的申诉地址（ErrorInfo.metadata.appeal_url）或需要验证的验证地址
	// （metadata.validation_url），只认 https；没有时为空。告警通知里附上，方便去处理。
	Link string
}

// StreamError 是上游在流式响应中途推来的错误帧：HTTP 状态已经是 200，错误以 {"error":{...}} 一帧给出。
// 分类同非 2xx 响应（见 inBandError）。读流式响应体时作为 error 返回，之后的读取都返回它。
type StreamError struct {
	UpstreamError
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("antigravity: upstream error frame in stream: HTTP %d %s %s: %s", e.Status, e.Kind, e.Reason, e.Message)
}

// inBandError 识别上游放在 2xx 响应里的错误（{"error":{...}}：流式是其中一帧，非流式是整个正文），
// 按 error.code 当状态码分类，code 不是 4xx、5xx 时按 502 算。上游有时先回 200，
// 再把 429 等错误写进正文。
func inBandError(raw []byte, header http.Header, now time.Time) (UpstreamError, bool) {
	e := gjson.GetBytes(raw, "error")
	if !e.IsObject() {
		return UpstreamError{}, false
	}
	status := int(e.Get("code").Int())
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	return ClassifyError(status, header, raw, now), true
}

const (
	messageLimit = 1000
	// rawLimit 是 UpstreamError.Raw 保留的字节数：上游错误体一般一两 KB，留够看全 details。
	rawLimit = 4 << 10
	// linkLimit 是 UpstreamError.Link 的最大长度，超过的不要（不像正常的申诉、验证地址）。
	linkLimit = 2048
	// RATE_LIMIT_EXCEEDED 的重置时间超过这个长度时，实际是额度窗口耗尽而不是瞬时限流。
	quotaExhaustedThreshold = 5 * time.Minute
)

// 403 的判定文本，匹配前把响应体转小写并合并空白。
// 只有明确的条款封禁才会让账号停用，其余 403 不能当成账号已死。
var (
	tosMarkers = []string{
		"violation of terms of service",
		"tos_violation",
		"service has been disabled in this account",
		"submit an appeal",
	}
	validationMarkers = []string{
		"validation_required",
		"verify your account",
		"validation_url",
		"requires verification",
	}
	modelForbiddenMarkers = []string{
		"model is not available",
		"model is not permitted",
		"model access",
		"does not have access to model",
		"not allowed to use model",
	}
	// locationMarkers 是出口地区不受支持的判定文本，只收有真实响应的写法（见 KindLocationUnsupported）。
	locationMarkers = []string{
		"user location is not supported",
	}
)

// ClassifyError 分类一个上游非 2xx 响应。header 可为 nil；now 用来把相对时长换成绝对时间。
func ClassifyError(status int, header http.Header, body []byte, now time.Time) UpstreamError {
	e := UpstreamError{
		Status:  status,
		Code:    strings.ToUpper(strings.TrimSpace(gjson.GetBytes(body, "error.status").String())),
		Message: truncateRunes(strings.TrimSpace(gjson.GetBytes(body, "error.message").String()), messageLimit),
		Raw:     truncateBytes(body, rawLimit),
	}
	bodyReset, hasDelay := parseErrorDetails(body, now, &e)
	e.ResetAt = laterFuture(now, bodyReset, parseRetryAfter(header, now))
	text := strings.Join(strings.Fields(strings.ToLower(string(body))), " ")

	switch {
	case status == http.StatusUnauthorized:
		e.Kind = KindUnauthorized
	case status >= 400 && status < 500 && containsAny(text, locationMarkers):
		e.Kind = KindLocationUnsupported
	case status == http.StatusForbidden:
		e.Kind = classify403(e.Reason, text)
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		e.Kind = classifyQuota(status, e, text, hasDelay, now)
	case status == http.StatusRequestTimeout || status >= 500:
		e.Kind = KindServerError
	case status == http.StatusNotFound:
		e.Kind = KindNotFound
	default:
		e.Kind = KindClientError
	}
	return e
}

func classify403(reason, text string) ErrorKind {
	switch {
	case reason == "TOS_VIOLATION" || containsAny(text, tosMarkers):
		return KindTOSViolation
	case reason == "VALIDATION_REQUIRED" || containsAny(text, validationMarkers):
		return KindValidationRequired
	case containsAny(text, modelForbiddenMarkers) ||
		(strings.Contains(text, "model ") && (strings.Contains(text, "not available") || strings.Contains(text, "not permitted"))):
		return KindModelForbidden
	default:
		return KindForbidden
	}
}

// classifyQuota 分类 429 和 503。识别不出额度信号的 429 按瞬时限流算，503 按服务端错误算。
func classifyQuota(status int, e UpstreamError, text string, hasDelay bool, now time.Time) ErrorKind {
	switch e.Reason {
	case "MODEL_CAPACITY_EXHAUSTED":
		return KindModelCapacity
	case "QUOTA_EXHAUSTED":
		return KindQuotaExhausted
	case "RATE_LIMIT_EXCEEDED":
		if hasDelay && e.ResetAt.Sub(now) >= quotaExhaustedThreshold {
			return KindQuotaExhausted
		}
		return KindRateLimit
	}
	switch {
	case strings.Contains(text, "model_capacity_exhausted"):
		return KindModelCapacity
	case strings.Contains(text, "quota_exhausted") || strings.Contains(text, "quota exhausted"):
		return KindQuotaExhausted
	case status == http.StatusTooManyRequests:
		return KindRateLimit
	default:
		return KindServerError
	}
}

// parseErrorDetails 读取 error.details 里的 ErrorInfo（reason、恢复时间）和 RetryInfo。
// 恢复时间的优先级：quotaResetTimeStamp（绝对时间）> quotaResetDelay > retryDelay。
func parseErrorDetails(body []byte, now time.Time, e *UpstreamError) (reset time.Time, hasDelay bool) {
	var stamp, delay, retry time.Time
	for _, d := range gjson.GetBytes(body, "error.details").Array() {
		typeName := d.Get("@type").String()
		switch {
		case strings.HasSuffix(typeName, "google.rpc.ErrorInfo"):
			if r := strings.ToUpper(strings.TrimSpace(d.Get("reason").String())); r != "" && e.Reason == "" {
				e.Reason = r
			}
			if s := d.Get("metadata.quotaResetTimeStamp").String(); s != "" && stamp.IsZero() {
				if t, err := time.Parse(time.RFC3339, s); err == nil {
					stamp = t
				}
			}
			if v, ok := parseRetryDelay(d.Get("metadata.quotaResetDelay")); ok && delay.IsZero() {
				delay = now.Add(v)
			}
			if e.Link == "" {
				for _, key := range []string{"metadata.appeal_url", "metadata.validation_url"} {
					if u := strings.TrimSpace(d.Get(key).String()); strings.HasPrefix(u, "https://") && len(u) <= linkLimit {
						e.Link = u
						break
					}
				}
			}
		case strings.HasSuffix(typeName, "google.rpc.RetryInfo"):
			if v, ok := parseRetryDelay(d.Get("retryDelay")); ok && retry.IsZero() {
				retry = now.Add(v)
			}
		}
	}
	for _, t := range []time.Time{stamp, delay, retry} {
		if !t.IsZero() {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseRetryAfter 解析 Retry-After 头：非负整数秒，或 HTTP 日期。
func parseRetryAfter(h http.Header, now time.Time) time.Time {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return time.Time{}
	}
	if d, err := time.ParseDuration(v + "s"); err == nil && d >= 0 {
		return now.Add(d)
	}
	if t, err := http.ParseTime(v); err == nil {
		return t
	}
	return time.Time{}
}

func parseRetryDelay(v gjson.Result) (time.Duration, bool) {
	if !v.Exists() {
		return 0, false
	}
	switch v.Type {
	case gjson.String:
		s := strings.TrimSpace(v.String())
		if s == "" {
			return 0, false
		}
		if d, err := time.ParseDuration(s); err == nil && d >= 0 {
			return d, true
		}
	case gjson.Number:
		if sec := v.Float(); sec >= 0 {
			return time.Duration(sec * float64(time.Second)), true
		}
	case gjson.JSON:
		sec := v.Get("seconds")
		nanos := v.Get("nanos")
		if !sec.Exists() && !nanos.Exists() {
			return 0, false
		}
		d := time.Duration(sec.Float()*float64(time.Second)) + time.Duration(nanos.Int())
		if d >= 0 {
			return d, true
		}
	}
	return 0, false
}

// laterFuture 返回 a、b 中较晚且晚于 now 的时间，都不满足时返回零值。
func laterFuture(now, a, b time.Time) time.Time {
	if b.After(a) {
		a = b
	}
	if a.After(now) {
		return a
	}
	return time.Time{}
}

func containsAny(text string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// truncateBytes 把 b 截到最多 n 字节转成字符串，截断处不留半个 UTF-8 字符，截过时末尾加省略号。
func truncateBytes(b []byte, n int) string {
	if len(b) <= n {
		return strings.ToValidUTF8(string(b), "")
	}
	return strings.ToValidUTF8(string(b[:n]), "") + "…"
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

package anthropic

import "testing"

// 错误类型照官方的定义：504 是 timeout_error，529 和 503 是 overloaded_error，其它 5xx 是 api_error。
func TestErrorType(t *testing.T) {
	cases := map[int]string{
		400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 404: "not_found_error",
		413: "request_too_large", 422: "invalid_request_error", 429: "rate_limit_error",
		500: "api_error", 502: "api_error", 503: "overloaded_error", 504: "timeout_error", 529: "overloaded_error",
	}
	for status, want := range cases {
		if got := ErrorType(status); got != want {
			t.Errorf("%d → %s，期望 %s", status, got, want)
		}
	}
}

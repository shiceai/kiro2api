package server

import (
	"net/http"
	"strings"

	"github.com/shiceai/kiro2api/internal/store"
)

// clientSession 从请求头取客户端给的会话标识，会话粘性优先按它认对话（见 relay.Request.Session）。只认有依据的写法：
//   - Claude Code 每个请求都带 X-Claude-Code-Session-Id（会话的 UUID），子代理另带 X-Claude-Code-Agent-Id
//     （2.1.332 实抓）。子代理单独认对话：并行的子代理挤满并发换号时，不会把主会话记下的账号一起改掉。
//   - X-Session-Id：通用写法，多人共用一个 Key、前面还有一层网关时，可以按人或按会话设置。
//
// 都没有时返回空，由执行层按发给上游的会话 ID（Claude Code 的 metadata 或首条用户消息派生）认。
func clientSession(r *http.Request) (id, source string) {
	if s := strings.TrimSpace(r.Header.Get("X-Claude-Code-Session-Id")); s != "" {
		if agent := strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Id")); agent != "" {
			return s + "/" + agent, store.SessionClaudeCodeAgent
		}
		return s, store.SessionClaudeCode
	}
	if s := strings.TrimSpace(r.Header.Get("X-Session-Id")); s != "" {
		return s, store.SessionHeader
	}
	return "", ""
}

// endUserLimit 是下游用户标识的最大长度（字节），超出的截断。
const endUserLimit = 128

// endUser 从 X-End-User 请求头取下游用户：前面还有一层网关、多人共用一个 Key 时，那层网关按它自己的用户填
// （new-api 的渠道请求头覆盖写 {"X-End-User": "{user_id}"}）。没带、或是没替换掉的占位符（整个值是 {...}，
// 那层网关不认这个变量时会原样发来）时返回空：按一个固定值认人会把所有人当成同一个调用方。
func endUser(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get("X-End-User"))
	if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
		return ""
	}
	v = strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, v)
	if len(v) > endUserLimit {
		v = strings.ToValidUTF8(v[:endUserLimit], "")
	}
	return v
}

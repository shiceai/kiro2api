package relay

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/kiro2api/internal/antigravity"
	"github.com/shiceai/kiro2api/internal/pool"
)

// 给客户端的错误信息不透露号池的内部情况（账号、号池、封禁），这些只进日志和用量（见 Error）。
func TestClientMessagesHideAccounts(t *testing.T) {
	r := &Relay{}
	r.pause.Store(&PoolPause{Since: time.Now(), Until: time.Now().Add(time.Hour), AccountID: 1})
	cause := errors.New("cause")
	cases := map[string]*Error{
		"request rejected": errRequestRejected(2, 10*time.Second, cause),
		"pool paused":      r.pausedError(),
		"rate limited":     errRateLimited(time.Second, cause),
		"busy":             exhaustedError(&pool.UnavailableError{Busy: true}, nil, 0),
		"no web search":    errNoWebSearchModel(),
		"model not found":  errModelNotFound("m"),
		"unavailable":      errUnavailable(cause),
		"too large":        errResponseTooLarge(cause),
		"mid-stream 429":   errMidStream(antigravity.UpstreamError{Status: http.StatusTooManyRequests, Kind: antigravity.KindRateLimit}),
		"upstream 403":     errFromUpstream(antigravity.UpstreamError{Status: http.StatusForbidden, Message: "account suspended"}),
	}
	for name, e := range cases {
		msg := strings.ToLower(e.Message)
		for _, word := range []string{"account", "pool", "suspend", "terms of service"} {
			if strings.Contains(msg, word) {
				t.Errorf("%s: client message %q mentions %q", name, e.Message, word)
			}
		}
	}
	// 试了几个账号仍留在内部原因里（日志用）。
	if e := errRequestRejected(2, time.Second, cause); !strings.Contains(e.Err.Error(), "2 accounts") || !errors.Is(e, cause) {
		t.Fatalf("internal cause = %v", e.Err)
	}
}

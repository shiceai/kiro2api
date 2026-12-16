package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shiceai/kiro2api/internal/store"
)

// 请求正文的保存（"设置 → 数据"，两个开关，默认都关）：上游返回了错误的请求、被拒答的请求，把实际发给上游的
// 请求体（含信封）gzip 压缩后存进 request_bodies，管理端在用量详情里下载，排查上游为什么拒绝。含用户的对话内容。
//
// 只在失败、拒答时做，正常的请求不受影响；压缩和写库在后台协程里，不拖慢给客户端的响应。上游大面积出错时每个请求都失败，
// 所以失败的每分钟最多存 CapturePerMinute 条；拒答的每分钟最多存 RefusalCapturePerMinute 条，同一下游用户（见
// refusalKeys）每小时最多 RefusalCapturePerUserHour 条：反复发同类内容的调用方不会把名额占满。排队最多 captureQueueSize 条，
// 超出的跳过（用量详情里标"未保存"）。两种存在一起：只留最近 CaptureMaxCount 条、总占用不超过 CaptureMaxBytes，
// 超过用量保留期的随用量记录一起删。
const (
	CapturePerMinute          = 10
	RefusalCapturePerMinute   = 5
	RefusalCapturePerUserHour = 20
	captureQueueSize          = 4
	CaptureMaxCount           = 200
	CaptureMaxBytes           = 500 << 20
	captureWindow             = time.Minute
	captureUserWindow         = time.Hour
	// captureUserLimit 是记着拒答保存次数的下游用户上限，满了先清掉一小时内没存过的。
	captureUserLimit = 10_000
)

type captureJob struct {
	requestID string
	body      []byte
	at        time.Time
}

// capturer 是请求正文的后台保存。enabled（失败的）和 refusals（拒答的）由 SetRequestCapture 切换。
type capturer struct {
	store    *store.Store
	enabled  atomic.Bool
	refusals atomic.Bool

	mu     sync.Mutex
	recent []time.Time // 最近 captureWindow 内接受的失败请求的时间，限速用
	// recentRefusals 是最近 captureWindow 内接受的拒答请求的时间，users 是各下游用户最近 captureUserWindow 内接受的时间。
	recentRefusals []time.Time
	users          map[string][]time.Time
	closed         bool
	queue          chan captureJob
	done           chan struct{}
}

func newCapturer(st *store.Store) *capturer {
	c := &capturer{store: st, queue: make(chan captureJob, captureQueueSize), done: make(chan struct{})}
	go c.run()
	return c
}

// offer 在请求失败时调用：没开时返回空；开着时按限速和队列决定存不存，返回 store.RequestBodySaved 或
// store.RequestBodySkipped。body 交给后台后不能再改（调用方之后不再用它）。不阻塞。
func (c *capturer) offer(requestID string, body []byte, now time.Time) string {
	if !c.enabled.Load() || requestID == "" || len(body) == 0 {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return store.RequestBodySkipped
	}
	c.recent = within(c.recent, captureWindow, now)
	if len(c.recent) >= CapturePerMinute || !c.enqueueLocked(requestID, body, now) {
		return store.RequestBodySkipped
	}
	c.recent = append(c.recent, now)
	return store.RequestBodySaved
}

// offerRefusal 在请求被拒答时调用，同 offer，另按下游用户 user（为空时只按每分钟的上限）每小时限量。
func (c *capturer) offerRefusal(requestID, user string, body []byte, now time.Time) string {
	if !c.refusals.Load() || requestID == "" || len(body) == 0 {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return store.RequestBodySkipped
	}
	c.recentRefusals = within(c.recentRefusals, captureWindow, now)
	if len(c.recentRefusals) >= RefusalCapturePerMinute {
		return store.RequestBodySkipped
	}
	var times []time.Time
	if user != "" {
		if c.users == nil {
			c.users = map[string][]time.Time{}
		}
		prev, known := c.users[user]
		times = within(prev, captureUserWindow, now)
		if len(times) >= RefusalCapturePerUserHour {
			c.users[user] = times
			return store.RequestBodySkipped
		}
		if !known && len(c.users) >= captureUserLimit {
			for k, ts := range c.users {
				if len(within(ts, captureUserWindow, now)) == 0 {
					delete(c.users, k)
				}
			}
		}
	}
	if !c.enqueueLocked(requestID, body, now) {
		return store.RequestBodySkipped
	}
	c.recentRefusals = append(c.recentRefusals, now)
	if user != "" {
		c.users[user] = append(times, now)
	}
	return store.RequestBodySaved
}

// enqueueLocked 把正文交给后台，队列满时返回 false。需持 c.mu。
func (c *capturer) enqueueLocked(requestID string, body []byte, now time.Time) bool {
	select {
	case c.queue <- captureJob{requestID: requestID, body: body, at: now}:
		return true
	default:
		return false
	}
}

// within 原地去掉 ts 里早于 now-window 的时间。
func within(ts []time.Time, window time.Duration, now time.Time) []time.Time {
	keep := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < window {
			keep = append(keep, t)
		}
	}
	return keep
}

// close 停止接收，等队列里的写完；ctx 到期则不再等待。可重复调用。
func (c *capturer) close(ctx context.Context) error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.mu.Unlock()
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *capturer) run() {
	defer close(c.done)
	for job := range c.queue {
		c.save(job)
	}
}

// save 压缩、写库，再按条数和总占用修剪。失败只记日志。
func (c *capturer) save(job captureJob) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if _, err := zw.Write(job.body); err != nil || zw.Close() != nil {
		slog.Error("压缩请求正文失败", "request_id", job.requestID, "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.store.SaveRequestBody(ctx, job.requestID, buf.Bytes(), int64(len(job.body)), job.at.UnixMilli()); err != nil {
		slog.Error("保存请求正文失败", "request_id", job.requestID, "err", err)
		return
	}
	if n, err := c.store.PruneRequestBodies(ctx, CaptureMaxCount, CaptureMaxBytes); err != nil {
		slog.Error("修剪保存的请求正文失败", "err", err)
	} else if n > 0 {
		slog.Debug("修剪保存的请求正文", "deleted", n)
	}
}

// SetRequestCapture 开关失败请求、拒答请求正文的保存，立即生效。
func (r *Relay) SetRequestCapture(failures, refusals bool) {
	r.capture.enabled.Store(failures)
	r.capture.refusals.Store(refusals)
}

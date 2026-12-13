package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// Response 是一次生成调用的结果。
// 对 2xx：Body 已转成 Anthropic Messages（流式为 SSE 事件，非流式为完整 JSON）。
// 对非 2xx：Body 是上游原始错误，调用方用 ClassifyError 分类。非流式时流里的错误帧也按非 2xx 返回
// （Status 按错误类型定，Header 带 X-Amzn-Errortype）。
type Response struct {
	Status int
	Proto  string
	Header http.Header
	Body   io.ReadCloser
	// HeaderAt 是收到上游响应头的时间。
	HeaderAt time.Time
	// Conn 是这次请求用的连接：是否复用、取得连接的用时、请求发完的时间。
	Conn ConnInfo
	// Usage 只在非流式成功时直接可用；流式用量在流读完后由 StreamUsage 提供。联网搜索（见 Client.WebSearch）流式也直接给。
	Usage *Usage
	// SearchResults 是联网搜索回给客户端的结果条数，不是搜索时为 0。
	SearchResults int
	// firstAt 是联网搜索的流式响应写好的时间：整段一次发给客户端，算作首字时间。
	firstAt time.Time
	stream  *eventReader
}

// FirstTokenAt 返回流式响应第一个内容事件被读到的时间；联网搜索的流式响应整段一次发出，返回响应写好的时间。
// 非流式或还没有内容时为零值。
func (r *Response) FirstTokenAt() time.Time {
	if r.stream == nil {
		return r.firstAt
	}
	return r.stream.asm.firstAt
}

// LastRead 返回流式响应最近一次从上游读到数据的时间，非流式返回零值。
func (r *Response) LastRead() time.Time {
	if r.stream == nil {
		return time.Time{}
	}
	return time.Unix(0, r.stream.lastRead.Load())
}

// MaxGap 返回流式响应两次从上游读到数据之间的最长间隔（从收到响应头算起，含最后一帧到流结束或断开），非流式返回 0。
// Kiro 把工具调用里很长的参数值生成完才一起发，写大文件时上游几分钟没有数据，这个间隔用来定空闲超时。
func (r *Response) MaxGap() time.Duration {
	if r.stream == nil {
		return 0
	}
	return time.Duration(r.stream.maxGap.Load())
}

// StreamError 返回流式响应中途上游推来的错误，没有时（或非流式）为 nil。要在读取结束后、和读取同一个协程里调用。
func (r *Response) StreamError() *StreamError {
	if r.stream == nil {
		return nil
	}
	return r.stream.asm.err
}

// StreamReadError 返回流式响应读上游时遇到的错误（连接断开、请求被取消等），正常结束、上游推来错误帧（见 StreamError）、
// 还没读到错误或非流式时为 nil。要在读取结束后、和读取同一个协程里调用。
func (r *Response) StreamReadError() error {
	if r.stream == nil || r.stream.asm.err != nil || errors.Is(r.stream.err, io.EOF) {
		return nil
	}
	return r.stream.err
}

// StreamUsage 在流式响应正常读完后返回用量；非流式、没读完或出错时为 nil。
func (r *Response) StreamUsage() *Usage {
	if r.stream == nil {
		return nil
	}
	return r.stream.usage
}

// NotSentError 表示请求没发到上游就失败了：连不上代理或上游、TLS 握手失败或超时、发送中途断开。上游没收到完整的请求，
// 不会生成也不会扣 credit，重发是安全的。Error 和原错误相同，errors.As 能取到里面的原错误（如 ProxyError）。
type NotSentError struct {
	Err error
}

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

// IsNotSent 报告错误是不是请求没发到上游就失败了（见 NotSentError）。
func IsNotSent(err error) bool {
	var ne *NotSentError
	return errors.As(err, &ne)
}

// StalledError 表示上游很久没有数据之后断开了这个响应。Kiro 把工具调用里很长的参数值（如写大文件）生成完才一起发，
// 上游连续约 240 秒没有数据就重置这个流（2026-12 线上：静默 237、238.9 秒的成功，239.8～247 秒的都被重置，
// 同一连接上的其它请求不受影响）。重发多半同样超时，调用方不换号。Silence 是断开前没有数据的时长。
type StalledError struct {
	Silence time.Duration
	Err     error
}

func (e *StalledError) Error() string {
	return fmt.Sprintf("upstream reset the response after %s without data: %v", e.Silence.Round(time.Second), e.Err)
}
func (e *StalledError) Unwrap() error { return e.Err }

// DefaultStallSilence 是判为 StalledError 的最短静默：比上游的约 240 秒略短（见 Options.StallSilence）。
const DefaultStallSilence = 230 * time.Second

// stalled 在读上游出错时，按出错前没有数据的时长 silence 判断是不是 StalledError（至少 min），不是时原样返回。
// 网关自己取消、超时的不算。
func stalled(err error, silence, min time.Duration) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		silence < min {
		return err
	}
	return &StalledError{Silence: silence, Err: err}
}

// Generate 向 Kiro 发送生成请求（上游总是返回 event-stream），按 stream 转成流式或非流式的 Messages 响应。
// proxy 是账号绑定的代理（空为直连）。拿到上游响应（含非 2xx）就返回，交给调用方分类；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError。body 是 req 序列化好的请求体（调用方已经序列化过时传入，大请求省一次序列化），
// nil 时在这里序列化。
func (c *Client) Generate(ctx context.Context, proxy string, cred Credential, req *Request, body []byte, stream bool) (*Response, error) {
	rt, err := c.route(proxy)
	if err != nil {
		return nil, err
	}
	if body == nil {
		if body, err = req.MarshalBody(); err != nil {
			return nil, err
		}
	}
	resp, conn, err := sendData(ctx, rt.data, c.runtimeURL(cred.region())+"/", body, func(h http.Header) { c.setDataHeaders(h, cred) })
	if err != nil {
		return nil, err
	}
	out := &Response{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Body: resp.Body, HeaderAt: time.Now(), Conn: conn}
	if resp.StatusCode/100 != 2 {
		return out, nil
	}
	if stream {
		out.stream = newEventReader(resp.Body, req, c.stallSilence)
		out.Body = out.stream
		return out, nil
	}
	defer resp.Body.Close()
	asm := newAssembler(req, nil)
	fr := newFrameReader(resp.Body)
	last := out.HeaderAt // 上一次读到上游数据的时间
	for {
		f, err := fr.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, stalled(err, time.Since(last), c.stallSilence)
		}
		last = time.Now()
		if !asm.handle(f) {
			// 流里的错误：按非 2xx 交给调用方分类。
			h := http.Header{}
			h.Set("Content-Type", "application/json")
			h.Set("X-Amzn-Errortype", asm.err.Type)
			raw := []byte(asm.err.Raw)
			return &Response{Status: asm.err.Status, Proto: resp.Proto, Header: h, Body: io.NopCloser(bytes.NewReader(raw)),
				HeaderAt: out.HeaderAt, Conn: conn}, nil
		}
	}
	usage := asm.finish()
	raw, err := json.Marshal(asm.message(usage))
	if err != nil {
		return nil, err
	}
	out.Body = io.NopCloser(bytes.NewReader(raw))
	out.Usage = &usage
	out.Header = resp.Header.Clone()
	out.Header.Set("Content-Type", "application/json")
	return out, nil
}

// sendData 向数据面 POST 一个请求，请求头由 setHeaders 设置。拿到响应（含非 2xx）就返回；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError：请求整个写完（HTTP/1 写完请求体、HTTP/2 发出结束标记）才算发到了上游，
// 之前失败的（包括写到一半）上游不会处理。同时记下用的连接（见 ConnInfo）。
func sendData(ctx context.Context, hc *http.Client, url string, body []byte, setHeaders func(http.Header)) (*http.Response, ConnInfo, error) {
	// 跟踪回调可能在 HTTP/2 的写协程里调用，用原子量。
	var sentAt, gotAt atomic.Int64
	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
			gotAt.Store(time.Now().UnixNano())
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sentAt.Store(time.Now().UnixNano())
			}
		},
	})
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, ConnInfo{}, err
	}
	setHeaders(hreq.Header)
	start := time.Now()
	resp, err := hc.Do(hreq)
	if err != nil && sentAt.Load() == 0 {
		return nil, ConnInfo{}, &NotSentError{Err: err}
	}
	conn := ConnInfo{Reused: reused.Load()}
	if t := gotAt.Load(); t != 0 {
		conn.Wait = time.Unix(0, t).Sub(start)
	}
	if t := sentAt.Load(); t != 0 {
		conn.SentAt = time.Unix(0, t)
	}
	return resp, conn, err
}

// ConnInfo 是一次数据面请求用的连接。Reused 表示复用了已有的连接；Wait 是取得连接的用时，新建时含连代理、
// TLS 握手（经代理时要多几个往返），复用时接近 0；SentAt 是请求整个发完的时间，从它到收到响应头是上游处理加一个往返。
type ConnInfo struct {
	Reused bool
	Wait   time.Duration
	SentAt time.Time
}

// eventReader 把上游的 event-stream 逐帧转成 Messages 的 SSE 事件。遇到错误帧时先交出已经转好的内容，
// 再返回 *StreamError；之后的读取都返回它。
type eventReader struct {
	src      io.ReadCloser
	frames   *frameReader
	asm      *assembler
	buf      bytes.Buffer
	err      error
	usage    *Usage
	lastRead atomic.Int64
	maxGap   atomic.Int64  // 两次读到上游数据之间的最长间隔（纳秒），见 Response.MaxGap
	stall    time.Duration // 判为 StalledError 的最短静默
}

func newEventReader(src io.ReadCloser, req *Request, stall time.Duration) *eventReader {
	r := &eventReader{src: src, frames: newFrameReader(src), stall: stall}
	r.asm = newAssembler(req, func(name string, data any) { sseEvent(&r.buf, name, data) })
	r.lastRead.Store(time.Now().UnixNano())
	return r
}

func (r *eventReader) Read(p []byte) (int, error) {
	for r.buf.Len() == 0 && r.err == nil {
		f, err := r.frames.next()
		now := time.Now().UnixNano()
		gap := now - r.lastRead.Swap(now)
		if gap > r.maxGap.Load() {
			r.maxGap.Store(gap)
		}
		switch {
		case errors.Is(err, io.EOF):
			u := r.asm.finish()
			r.usage = &u
			r.err = io.EOF
		case err != nil:
			r.err = stalled(err, time.Duration(gap), r.stall)
		case !r.asm.handle(f):
			r.err = r.asm.err
		}
	}
	if r.buf.Len() > 0 {
		return r.buf.Read(p)
	}
	return 0, r.err
}

func (r *eventReader) Close() error { return r.src.Close() }

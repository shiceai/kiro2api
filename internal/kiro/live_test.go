package kiro

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// 真实账号探测：设置 KIRO2API_LIVE_KEY_FILE（仓库外的文本文件，一行一个 Kiro API Key，取第一个）才运行，
// 会消耗少量 credit。日志里不输出 Key 和邮箱。
//
//	KIRO2API_LIVE_KEY_FILE=/path/to/keys.txt go test ./internal/kiro -run TestLive -v
//
// 可选：KIRO2API_LIVE_MODEL 指定模型（默认取目录里第一个 claude-sonnet），KIRO2API_LIVE_PROXY 指定代理。
func TestLive(t *testing.T) {
	path := os.Getenv("KIRO2API_LIVE_KEY_FILE")
	if path == "" {
		t.Skip("没有设置 KIRO2API_LIVE_KEY_FILE，跳过真实账号探测")
	}
	key := firstKey(t, path)
	proxy := os.Getenv("KIRO2API_LIVE_PROXY")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := NewClient(Options{})
	cred := Credential{APIKey: key}
	t.Logf("Key %s，machineId %s…", MaskKey(key), MachineID(key)[:12])

	if v, err := c.FetchLatestVersion(ctx, ""); err != nil {
		t.Logf("取 Kiro 最新版本号失败，用内置的 %s：%v", c.Version(), err)
	} else {
		c.SetVersion(v)
		t.Logf("Kiro 最新版本号 %s", v)
	}

	u, err := c.UsageLimits(ctx, proxy, cred)
	if err != nil {
		t.Fatalf("额度：%v", err)
	}
	cr, ok := u.Credits(time.Now())
	t.Logf("订阅 %q，邮箱%s，credit %.2f / %.2f（ok=%v），重置 %s", u.Subscription(), map[bool]string{true: "有", false: "无"}[u.Email() != ""],
		cr.Used, cr.Limit, ok, cr.ResetAt.Format(time.RFC3339))

	models, err := c.ListModels(ctx, proxy, cred)
	if err != nil {
		t.Fatalf("模型目录：%v", err)
	}
	model := os.Getenv("KIRO2API_LIVE_MODEL")
	window := 0
	for _, m := range models {
		t.Logf("模型 %s（%s）输入 %d 输出 %d", m.ID, m.Name, m.MaxInputTokens, m.MaxOutputTokens)
		if model == "" && strings.HasPrefix(m.ID, "claude-sonnet") {
			model = m.ID
		}
		if m.ID == model {
			window = m.MaxInputTokens
		}
	}
	if model == "" {
		t.Fatal("目录里没有 claude-sonnet，用 KIRO2API_LIVE_MODEL 指定模型")
	}
	t.Logf("用模型 %s 测生成", model)

	gen := func(name, body string, stream bool) string {
		t.Helper()
		time.Sleep(2 * time.Second)
		mr, err := ParseMessagesRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		req, err := BuildRequest(mr)
		if err != nil {
			t.Fatal(err)
		}
		req.SetContextWindow(window)
		start := time.Now()
		resp, err := c.Generate(ctx, proxy, cred, req, stream)
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.Status/100 != 2 {
			ue := ClassifyError(resp.Status, resp.Header, raw, time.Now())
			t.Fatalf("%s：HTTP %d %s %s %s：%s", name, resp.Status, ue.Kind, ue.Type, ue.Reason, ue.Message)
		}
		if err != nil {
			t.Fatalf("%s：读流出错 %v（已读 %d 字节）", name, err, len(raw))
		}
		usage := resp.Usage
		if stream {
			usage = resp.StreamUsage()
		}
		t.Logf("%s：%v，用量 %+v", name, time.Since(start).Round(time.Millisecond), usage)
		return string(raw)
	}

	msg := gen("非流式", `{"model":"`+model+`","max_tokens":256,"messages":[{"role":"user","content":"Reply with just OK."}]}`, false)
	t.Logf("非流式回复：%s", gjson.Get(msg, "content").Raw)

	sse := gen("流式", `{"model":"`+model+`","max_tokens":256,"stream":true,"messages":[{"role":"user","content":"Count from 1 to 5."}]}`, true)
	t.Logf("流式事件 %d 个，结束 %s", strings.Count(sse, "event: "), lastStopReason(sse))

	tools := `"tools":[{"name":"get_weather","description":"Get current weather for a city","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]`
	ask := `{"role":"user","content":"What is the weather in Paris? Use the get_weather tool."}`
	first := gen("工具调用第一轮", `{"model":"`+model+`","max_tokens":1024,`+tools+`,"messages":[`+ask+`]}`, false)
	if gjson.Get(first, "stop_reason").String() != "tool_use" {
		t.Fatalf("应调用工具：%s", first)
	}
	use := gjson.Get(first, `content.#(type=="tool_use")`)
	t.Logf("工具调用：%s", use.Raw)
	second := gen("工具调用第二轮", `{"model":"`+model+`","max_tokens":1024,"stream":true,`+tools+`,"messages":[`+ask+`,
		{"role":"assistant","content":`+gjson.Get(first, "content").Raw+`},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+use.Get("id").String()+`","content":"Sunny, 18°C"}]}]}`, true)
	t.Logf("第二轮结束 %s，正文 %d 字节", lastStopReason(second), len(second))

	if supportsNativeReasoning(model) {
		think := gen("思考", `{"model":"`+model+`","max_tokens":4096,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"Is 1001 prime? Think briefly."}]}`, false)
		var kinds []string
		for _, b := range gjson.Get(think, "content").Array() {
			kinds = append(kinds, b.Get("type").String())
		}
		t.Logf("思考回复的块：%v，签名长度 %d", kinds, len(gjson.Get(think, `content.#(type=="thinking").signature`).String()))
	}
}

func firstKey(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("读 Key 文件：%v", err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if line := strings.TrimSpace(s.Text()); line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	t.Fatal("Key 文件里没有 Key")
	return ""
}

func lastStopReason(sse string) string {
	i := strings.LastIndex(sse, `"stop_reason":"`)
	if i < 0 {
		return "?"
	}
	rest := sse[i+len(`"stop_reason":"`):]
	return rest[:strings.IndexByte(rest, '"')]
}

package kiro

import "encoding/json"

// Kiro 生成请求（generateAssistantResponse）的线上结构（未实抓核对）。
// API Key 凭据走 Kiro CLI 端点：origin 是 KIRO_CLI，不带 agentContinuationId，历史里的用户消息不带 modelId，
// 不带 profileArn。

// Request 是转换好的 Kiro 请求，由 BuildRequest 生成，可以多次发送（换号重试时复用）。
type Request struct {
	body wireRequest

	// Model 是发给上游的 Kiro 模型 ID。
	Model string
	// Thinking 表示客户端要了思考：上游的思考内容转成 thinking 块，否则当正文。
	Thinking bool
	// Effort 是发给上游的思考强度（low/medium/high/xhigh/max），没带时为空；记进用量。
	Effort string
	// InputEstimate 是本地估算的输入 token，上游没报用量时用它。
	InputEstimate int
	// ConversationID 是发给上游的会话 ID（同一个 Claude Code 会话不变）。
	ConversationID string
	// Dropped 是去掉的上游不支持的内容（服务端工具等），记日志用。
	Dropped []string
	// toolNames 是缩短过的工具名 → 客户端原名，响应里还原。
	toolNames map[string]string
	// clientModel 是客户端请求里写的模型名，响应里原样回给客户端。
	clientModel string
	// contextWindow 是模型的上下文窗口（token），把上游的上下文占用百分比换算成输入 token；0 时按 200K。
	contextWindow int
	// systemOverhead 是 Kiro 自带的系统提示（token），按上下文占用百分比折算输入时扣掉；0 表示不扣。
	systemOverhead int
}

// SetContextWindow 设置模型的上下文窗口（来自模型目录的 maxInputTokens）。
func (r *Request) SetContextWindow(tokens int) { r.contextWindow = tokens }

// SetSystemOverhead 设置要从输入里扣掉的 Kiro 系统提示（token），0 表示不扣。只对按上下文占用百分比折算的输入生效，
// 上游直接报了 token 用量时不扣。
func (r *Request) SetSystemOverhead(tokens int) { r.systemOverhead = tokens }

// MarshalBody 返回发给上游的请求体。
func (r *Request) MarshalBody() ([]byte, error) { return json.Marshal(r.body) }

type wireRequest struct {
	ConversationState            conversationState `json:"conversationState"`
	AdditionalModelRequestFields *additionalFields `json:"additionalModelRequestFields,omitempty"`
}

type additionalFields struct {
	OutputConfig *effortField `json:"output_config,omitempty"`
	Reasoning    *effortField `json:"reasoning,omitempty"`
}

type effortField struct {
	Effort string `json:"effort"`
}

type conversationState struct {
	AgentTaskType   string         `json:"agentTaskType"`
	ChatTriggerType string         `json:"chatTriggerType"`
	CurrentMessage  currentMessage `json:"currentMessage"`
	ConversationID  string         `json:"conversationId"`
	History         []historyEntry `json:"history,omitempty"`
}

type currentMessage struct {
	UserInputMessage userInputMessage `json:"userInputMessage"`
}

// userInputMessage 是用户消息：当前消息带 modelId 和完整的 context；历史里的不带 modelId，
// context 只在有工具结果时才有。
type userInputMessage struct {
	Content string        `json:"content"`
	ModelID string        `json:"modelId,omitempty"`
	Origin  string        `json:"origin"`
	Images  []kiroImage   `json:"images,omitempty"`
	Context *inputContext `json:"userInputMessageContext,omitempty"`
}

type inputContext struct {
	EnvState    envState     `json:"envState"`
	Tools       []kiroTool   `json:"tools,omitempty"`
	ToolResults []toolResult `json:"toolResults,omitempty"`
}

type envState struct {
	OperatingSystem         string `json:"operatingSystem"`
	CurrentWorkingDirectory string `json:"currentWorkingDirectory"`
}

type kiroImage struct {
	Format string `json:"format"`
	Source struct {
		Bytes string `json:"bytes"`
	} `json:"source"`
}

type kiroTool struct {
	ToolSpecification struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			JSON any `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpecification"`
}

type toolResult struct {
	ToolUseID string           `json:"toolUseId"`
	Content   []map[string]any `json:"content"`
	Status    string           `json:"status,omitempty"`
	IsError   bool             `json:"isError,omitempty"`
}

// historyEntry 是一条历史：用户消息或助手消息，只有一个字段非空。
type historyEntry struct {
	User      *userInputMessage `json:"userInputMessage,omitempty"`
	Assistant *assistantMessage `json:"assistantResponseMessage,omitempty"`
}

type assistantMessage struct {
	Content          string            `json:"content"`
	ToolUses         []toolUse         `json:"toolUses,omitempty"`
	ReasoningContent *reasoningContent `json:"reasoningContent,omitempty"`
}

type toolUse struct {
	ToolUseID string `json:"toolUseId"`
	Name      string `json:"name"`
	Input     any    `json:"input"`
}

// reasoningContent 是历史里的思考：带签名的文字，或 redacted 的内容（二选一）。
type reasoningContent struct {
	ReasoningText *struct {
		Text      string `json:"text"`
		Signature string `json:"signature,omitempty"`
	} `json:"reasoningText,omitempty"`
	RedactedContent string `json:"redactedContent,omitempty"`
}

// SetClientModel 设置响应里回给客户端的模型名（模型别名解析前客户端写的名字），默认是请求体里的 model。
func (r *Request) SetClientModel(name string) {
	if name != "" {
		r.clientModel = name
	}
}

// CountTokens 本地估算 Messages 请求的输入 token（count_tokens 用）：先按发上游的规则转换，再数文字。
// 请求本身有问题时返回 *InvalidRequestError。
func CountTokens(req *MessagesRequest) (int, error) {
	r, err := BuildRequest(req)
	if err != nil {
		return 0, err
	}
	return r.InputEstimate, nil
}

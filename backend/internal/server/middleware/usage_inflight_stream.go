package middleware

import (
	"bytes"
	"strings"

	"github.com/tidwall/gjson"
)

// 在途快照流式输出 token 估算的 SSE 增量解析器。
//
// 背景：快照的 OutputTokens 原本按整个响应字节流 bytes/4 估算（见
// usageInflightWriteState.snapshotLocked），SSE 事件外壳（data:/event: 前缀、
// JSON 字段名、usage/choices 结构）被一起计入 token，流式请求在途费用显著虚高。
//
// 本解析器挂在 note() 热路径上，按行增量组帧（状态机式，禁全量重扫、禁正则），
// 做两层识别：
//  1. 真实 usage（准值优先）：
//     - Anthropic message_start / message_delta 的 usage.output_tokens；
//     - OpenAI chat.completion.chunk 末块（stream_options.include_usage）的
//     usage.completion_tokens，兼容 usage.output_tokens；
//     - OpenAI Responses 终态（response.completed / response.incomplete）的
//     response.usage.output_tokens；
//     - Gemini 原生流式 usageMetadata.candidatesTokenCount。
//     以上值均为累计/终值语义，单调不减，取历史最大值合并。
//  2. 文本兜底（真实 usage 尚未到达时）：只累计模型输出文本字节，按 /4 折算
//     token，与现有 bytes/4 口径系数一致：
//     - Anthropic content_block_delta 的 delta.text / delta.thinking /
//     delta.partial_json（工具调用参数）；
//     - OpenAI chat choices[].delta.content / reasoning_content / reasoning /
//     tool_calls[].function.arguments；
//     - OpenAI Responses response.*.delta 事件的顶层 delta 字段；
//     - Gemini candidates[].content.parts[].text。
//
// 两组结果取较大者：message_start 先给出 1 token 左右的小值时不会把中段显示
// 压低；文本口径略高于真实 usage（如代码输出 ~3 字节/token）时误差 < 2%。
//
// 异常输入一律静默降级：非 SSE / 格式不认识 / 畸形 JSON 都不会产生信号；
// 单行超限只跳过该行，单事件 data 超限只丢该事件，均不中断整流；只有真正
// 无法继续的异常才置 overflow 永久放弃。estimate() 返回 0 表示无可用信号，
// 调用方按 sawEvent 决定是否回退 bytes/4 旧口径。所有解析只读字节，gjson 对
// 畸形 JSON 返回零值，因此无 panic 路径。
const (
	// usageInflightStreamBytesPerToken 与旧口径 bytes/4 保持同一折算系数，
	// 保证文本兜底口径与全字节口径可直接比较。
	usageInflightStreamBytesPerToken = 4
	// usageInflightStreamPendingLimit 单行组帧缓冲上限：超长行整行跳过
	// （尾部未完成时进入丢弃模式直到换行），不放弃整流。Responses 的
	// response.created / response.completed 事件可能远超该值，只有该行
	// 不参与解析。
	usageInflightStreamPendingLimit = 16 << 10
	// usageInflightStreamEventLimit 单个 SSE 事件 payload 上限（data 行累计）：
	// 超限只丢当前事件，后续事件继续解析。
	usageInflightStreamEventLimit = 64 << 10
)

var (
	sseDoneMarker          = []byte("[DONE]")
	sseUsageFieldHint      = []byte(`"usage`)
	sseDeltaFieldHint      = []byte(`"delta"`)
	sseCandidatesFieldHint = []byte(`"candidates"`)
	// Anthropic content_block_delta 中承载输出文本的字段（text_delta /
	// thinking_delta / input_json_delta 三种 delta.type 的文本载体）。
	anthropicDeltaTextPaths = []string{"delta.text", "delta.thinking", "delta.partial_json"}
)

// usageInflightStreamParser 只被请求 goroutine（note 持 state.mu 时）写入，
// 由 snapshotLocked（持 state.mu）读取，无需自带锁。
type usageInflightStreamParser struct {
	pending     []byte // 未凑齐整行的写入分片
	dataPayload []byte // 当前事件累计的 data 行内容
	eventName   []byte // 当前事件的 event: 行内容（兜底，多数上游不带）
	overflow    bool   // 永久放弃：仅用于真正的异常输入，之后所有 feed 静默丢弃
	// discarding 丢弃模式：尾部未完成行超限后置真，丢弃后续字节直到下一个
	// 换行再恢复正常解析（只丢这一行，不放弃整流）。
	discarding bool
	// sawEvent 是否已提交过至少一个完整非空 SSE 事件。未见到任何事件时
	// 外壳字节极少，调用方继续用 bytes/4；见到后即使解析值为 0 也以解析值为准。
	sawEvent bool
	// usageOutputTokens 上游真实 usage（累计语义），0 表示尚未观测到。
	usageOutputTokens int
	// textBytes 模型输出文本累计字节（不含 SSE 外壳）。
	textBytes int
}

func newUsageInflightStreamParser() *usageInflightStreamParser {
	return &usageInflightStreamParser{}
}

// usageInflightFirstWriteLooksSSE 判断首个写入内容是否以 SSE 帧开头。
// 跳过前导空白后检查 data:/event:/id:/retry: 字段行或注释行（冒号开头）；
// 只用于 noteWrite 的首写惰性检测，命中即挂解析器。非 SSE 的 JSON 正文
// 以 '{'/'[' 开头，不会误命中。
func usageInflightFirstWriteLooksSSE[T ~string | ~[]byte](data T) bool {
	start := 0
	for start < len(data) && usageInflightSSESpaceByte(data[start]) {
		start++
	}
	if start >= len(data) {
		return false
	}
	rest := data[start:]
	if rest[0] == ':' {
		return true
	}
	return usageInflightHasBytePrefix(rest, "data:") ||
		usageInflightHasBytePrefix(rest, "event:") ||
		usageInflightHasBytePrefix(rest, "id:") ||
		usageInflightHasBytePrefix(rest, "retry:")
}

// usageInflightHasNonSpaceByte 报告写入内容里是否存在非空白字节：
// 纯空白写入不足以对「是否流式」下结论，首写检测会推迟到下一个写入。
func usageInflightHasNonSpaceByte[T ~string | ~[]byte](data T) bool {
	for i := 0; i < len(data); i++ {
		if !usageInflightSSESpaceByte(data[i]) {
			return true
		}
	}
	return false
}

func usageInflightSSESpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}

func usageInflightHasBytePrefix[T ~string | ~[]byte](data T, prefix string) bool {
	if len(data) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if data[i] != prefix[i] {
			return false
		}
	}
	return true
}

// feedBytes 处理一次响应写入分片（任意切分、任意大小）。
// 分片可能跨越行边界，由 pending 缓冲组帧；事件以空行提交。
func (p *usageInflightStreamParser) feedBytes(chunk []byte) {
	if p == nil || p.overflow || len(chunk) == 0 {
		return
	}
	if p.discarding {
		idx := bytes.IndexByte(chunk, '\n')
		if idx < 0 {
			// 仍在超长行内：整块丢弃，不缓存、不解析。
			return
		}
		p.discarding = false
		chunk = chunk[idx+1:]
		if len(chunk) == 0 {
			return
		}
	}
	p.pending = append(p.pending, chunk...)
	p.drain()
}

// noteStreamBytes 是 note 的字节入口：所有响应写入分片统一从这里进解析器。
func (p *usageInflightStreamParser) noteStreamBytes(chunk []byte) {
	p.feedBytes(chunk)
}

// noteStreamString 是 noteString 的字符串入口，与 noteStreamBytes 等价，
// 避免 WriteString 热路径上的 []byte 转换分配。丢弃模式的语义与
// feedBytes 完全一致，保证任意切分下估算结果相同。
func (p *usageInflightStreamParser) noteStreamString(chunk string) {
	if p == nil || p.overflow || len(chunk) == 0 {
		return
	}
	if p.discarding {
		idx := strings.IndexByte(chunk, '\n')
		if idx < 0 {
			return
		}
		p.discarding = false
		chunk = chunk[idx+1:]
		if len(chunk) == 0 {
			return
		}
	}
	// append([]byte, string...) 直接拷贝进 pending 底层数组，稳态零额外分配。
	p.pending = append(p.pending, chunk...)
	p.drain()
}

// drain 逐行消费 pending，直到行不完整为止。稳态下每 chunk 只做若干次
// IndexByte 扫描；pending 尾部切片复用底层数组，零分配。
//
// 超长处理只作用于「超长的那一行」：完整行超过单行上限时整行跳过，尾部
// 未完成行超过上限时进入丢弃模式（见 feedBytes），绝不放弃整流。因此上游
// 一次吐 20KB 多行合法 SSE、或单行 20KB 分多次写入，都不会让后续事件失效。
func (p *usageInflightStreamParser) drain() {
	for {
		idx := bytes.IndexByte(p.pending, '\n')
		if idx < 0 {
			break
		}
		line := p.pending[:idx]
		p.pending = p.pending[idx+1:]
		if len(line) > usageInflightStreamPendingLimit {
			// 完整但超长的一行：整行跳过（不解析、不进入事件累计）。
			continue
		}
		p.handleLine(line)
		if p.overflow {
			return
		}
	}
	// 只剩尾部未完成的行：只有这一行自己超限才丢弃，且只丢到本行结束。
	if len(p.pending) > usageInflightStreamPendingLimit {
		p.pending = nil
		p.discarding = true
	}
}

func (p *usageInflightStreamParser) handleLine(line []byte) {
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	// 容忍帧前导空白（部分代理会加缩进）：字段名前的空白不参与匹配，
	// data 值本身的前导空格仍按 SSE 规范只剥一个。
	line = bytes.TrimLeft(line, " \t")
	if len(line) == 0 {
		// 空行 = 事件边界，提交当前累计的 data。
		p.commitEvent()
		return
	}
	if line[0] == ':' {
		// SSE 注释行（含上游心跳 ": ping"），忽略。
		return
	}
	field := line
	var value []byte
	if i := bytes.IndexByte(line, ':'); i >= 0 {
		field = line[:i]
		value = line[i+1:]
		// SSE 规范：冒号后最多剥一个前导空格。
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
	}
	switch string(field) {
	case "event":
		p.eventName = append(p.eventName[:0], value...)
	case "data":
		if len(p.dataPayload)+len(value)+1 > usageInflightStreamEventLimit {
			// 单事件 data 累计超限：只丢当前事件（含已累计部分），
			// 后续事件继续解析。
			p.eventName = p.eventName[:0]
			p.dataPayload = p.dataPayload[:0]
			return
		}
		// 多条 data 行按规范以 \n 拼接；尾部 \n 对 gjson 无害。
		p.dataPayload = append(p.dataPayload, value...)
		p.dataPayload = append(p.dataPayload, '\n')
	}
}

// commitEvent 解析一个完整事件：先尝试真实 usage，再累计输出文本。
func (p *usageInflightStreamParser) commitEvent() {
	eventName := string(p.eventName)
	p.eventName = p.eventName[:0]
	payload := p.dataPayload
	p.dataPayload = p.dataPayload[:0]
	if len(payload) == 0 {
		return
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return
	}
	// 见到首个完整非空事件后，调用方不再用 bytes/4 兜底（外壳字节已开始
	// 累积，旧口径会先虚高再骤降）。
	p.sawEvent = true
	if bytes.Equal(trimmed, sseDoneMarker) {
		return
	}
	typ := streamPayloadEventType(eventName, trimmed)
	// 快速筛：绝大多数 delta chunk 不含 usage；Gemini 的键是 usageMetadata，
	// 提示只匹配到 `"usage` 前缀才能覆盖它。
	if bytes.Contains(trimmed, sseUsageFieldHint) {
		if v, ok := streamUsageOutputTokens(typ, trimmed); ok && v > p.usageOutputTokens {
			p.usageOutputTokens = v
		}
	}
	// 文本提示：OpenAI/Anthropic 走 "delta"，Gemini 走 "candidates"。
	if bytes.Contains(trimmed, sseDeltaFieldHint) || bytes.Contains(trimmed, sseCandidatesFieldHint) {
		p.textBytes += streamDeltaTextBytes(typ, trimmed)
	}
}

func (p *usageInflightStreamParser) abandon() {
	p.overflow = true
	p.pending = nil
	p.dataPayload = nil
	p.eventName = nil
}

// estimate 返回当前流式输出 token 估算值；0 表示无可用信号或解析已放弃，
// 调用方（snapshotLocked）应回退 bytes/4 旧口径。
// 注意：解析器有信号时返回值直接替换 bytes/4（不是取 max）——bytes/4 含
// SSE 外壳字节，流式下必然高于真实输出，取 max 会让虚高口径重新获胜。
func (p *usageInflightStreamParser) estimate() int {
	if p == nil || p.overflow {
		return 0
	}
	est := p.usageOutputTokens
	if textEst := p.textBytes / usageInflightStreamBytesPerToken; textEst > est {
		est = textEst
	}
	return est
}

// streamPayloadEventType 事件类型：优先 payload 内的 "type" 字段（Anthropic /
// Responses 均内嵌），兜底 SSE event: 行（个别上游只用 event: 标注类型）。
func streamPayloadEventType(eventName string, payload []byte) string {
	if t := gjson.GetBytes(payload, "type").String(); t != "" {
		return t
	}
	return eventName
}

// streamUsageOutputTokens 从事件 payload 提取上游真实输出 token 数。
// 返回 false 表示该事件不携带可用 usage。
func streamUsageOutputTokens(typ string, payload []byte) (int, bool) {
	switch {
	case typ == "message_start":
		// Anthropic 流首事件：output_tokens 通常只有 1，由后续 message_delta
		// 的累计值覆盖（estimate 取 max）。
		if v := gjson.GetBytes(payload, "message.usage.output_tokens").Int(); v > 0 {
			return int(v), true
		}
		return 0, false
	case typ == "message_delta":
		// Anthropic 流末事件：usage.output_tokens 为本次响应累计输出。
		if v := gjson.GetBytes(payload, "usage.output_tokens").Int(); v > 0 {
			return int(v), true
		}
		return 0, false
	case typ == "response.completed" || typ == "response.incomplete":
		// OpenAI Responses API 终态：response.usage.output_tokens。
		if v := gjson.GetBytes(payload, "response.usage.output_tokens").Int(); v > 0 {
			return int(v), true
		}
		return 0, false
	default:
		// OpenAI chat.completion.chunk（include_usage 末块）与兼容上游：
		// usage.completion_tokens 优先，兼容 usage.output_tokens 变体。
		if usage := gjson.GetBytes(payload, "usage"); usage.Exists() {
			v := usage.Get("completion_tokens").Int()
			if v <= 0 {
				v = usage.Get("output_tokens").Int()
			}
			if v > 0 {
				return int(v), true
			}
		}
		// Gemini 原生流式：usageMetadata.candidatesTokenCount（累计值）。
		if v := gjson.GetBytes(payload, "usageMetadata.candidatesTokenCount").Int(); v > 0 {
			return int(v), true
		}
		return 0, false
	}
}

// streamDeltaTextBytes 累计事件内模型输出文本的字节数（不含 SSE 外壳与
// JSON 结构字段）。返回 0 表示该事件不含可识别的输出文本。
func streamDeltaTextBytes(typ string, payload []byte) int {
	switch {
	case typ == "content_block_delta":
		var total int
		for _, path := range anthropicDeltaTextPaths {
			total += len(gjson.GetBytes(payload, path).String())
		}
		return total
	case strings.HasPrefix(typ, "response.") && strings.HasSuffix(typ, ".delta"):
		// OpenAI Responses 增量事件（output_text.delta /
		// function_call_arguments.delta / reasoning_text.delta 等）：
		// 输出文本统一在顶层 delta 字段。
		return len(gjson.GetBytes(payload, "delta").String())
	default:
		// Gemini 原生流式：candidates[].content.parts[].text。
		if candidates := gjson.GetBytes(payload, "candidates"); candidates.IsArray() {
			total := 0
			candidates.ForEach(func(_, candidate gjson.Result) bool {
				candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
					total += len(part.Get("text").String())
					return true
				})
				return true
			})
			return total
		}
		// OpenAI chat.completion.chunk 与兼容上游：遍历 choices[].delta。
		choices := gjson.GetBytes(payload, "choices")
		if !choices.IsArray() {
			return 0
		}
		total := 0
		choices.ForEach(func(_, choice gjson.Result) bool {
			delta := choice.Get("delta")
			total += len(delta.Get("content").String())
			total += len(delta.Get("reasoning_content").String())
			total += len(delta.Get("reasoning").String())
			delta.Get("tool_calls").ForEach(func(_, toolCall gjson.Result) bool {
				total += len(toolCall.Get("function.arguments").String())
				return true
			})
			return true
		})
		return total
	}
}

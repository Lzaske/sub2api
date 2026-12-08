package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// feedSSE 把一组 SSE 事件按上游切分方式喂给 note()。chunkSize 模拟不同
// chunk 切分（含跨行、跨事件切分），验证组帧正确性。
func feedSSE(t *testing.T, chunkSize int, events ...string) *usageInflightWriteState {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("Accept", "text/event-stream")

	state := &usageInflightWriteState{
		ginCtx:     c,
		requestCtx: nil,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-stream-parser",
			StartedAt: time.Now(),
			Stream:    true,
		},
		stream: newUsageInflightStreamParser(),
	}
	all := strings.Join(events, "")
	for i := 0; i < len(all); i += chunkSize {
		end := i + chunkSize
		if end > len(all) {
			end = len(all)
		}
		chunk := []byte(all[i:end])
		state.note(len(chunk), c.Request.Header, false, chunk)
	}
	return state
}

// anthropicTextStream 构造一段 Anthropic SSE 流：N 个 content_block_delta
// 外壳远大于文本内容，凸显全字节口径的放大。
func anthropicTextStream(text string, count int) []string {
	events := make([]string, 0, count+3)
	events = append(events,
		"event: message_start\n"+
			`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":100,"output_tokens":1}}}`+"\n\n",
	)
	for i := 0; i < count; i++ {
		events = append(events,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+text+`"}}`+"\n\n",
		)
	}
	events = append(events,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":`+fmt.Sprintf("%d", count)+`}}`+"\n\n",
		`data: {"type":"message_stop"}`+"\n\n",
	)
	return events
}

func TestUsageInflightStreamParserAnthropicText(t *testing.T) {
	const eventCount = 40
	const text = "abcd" // 4 字节 → 1 token
	state := feedSSE(t, 256, anthropicTextStream(text, eventCount)...)
	snap := state.snapshotLocked()

	// 全字节口径：每个事件外壳约 100 字节，总字节/4 远大于真实 token 数。
	fullBytesEstimate := state.bytes / 4
	// 解析口径：真实 usage（message_delta 的 output_tokens）精确等于 eventCount。
	require.Equal(t, eventCount, snap.OutputTokens,
		"message_delta 真实 usage 应精确覆盖估算")
	require.True(t, snap.OutputTokens < fullBytesEstimate/2,
		"文本/usage 口径 (%d) 应显著小于全字节口径 (%d)", snap.OutputTokens, fullBytesEstimate)
}

func TestUsageInflightStreamParserAnthropicTextFallback(t *testing.T) {
	// 真实 usage 尚未到达（只有 message_start + 文本 delta）时，文本口径兜底。
	text1 := "hello world, this is a longer text delta"
	text2 := "second chunk of output text"
	state := feedSSE(t, 128,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`+"\n\n",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"`+text1+`"}}`+"\n\n",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"`+text2+`"}}`+"\n\n",
	)
	snap := state.snapshotLocked()
	require.Equal(t, (len(text1)+len(text2))/4, snap.OutputTokens,
		"无 message_delta 时按文本字节/4 兜底")
}

func TestUsageInflightStreamParserAnthropicToolArguments(t *testing.T) {
	// 工具调用参数走 input_json_delta.partial_json，同样计入文本口径。
	args := strings.Repeat("a", 80)
	state := feedSSE(t, 200,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"`+args+`"}}`+"\n\n",
	)
	snap := state.snapshotLocked()
	require.Equal(t, len(args)/4, snap.OutputTokens, "partial_json 文本应计入兜底口径")
}

func TestUsageInflightStreamParserOpenAIChatChunk(t *testing.T) {
	// OpenAI chat.completion.chunk：文本在 choices[].delta.content，末块带 usage。
	const chunkText = "abcdefgh" // 8 字节 → 2 token/chunk
	var events []string
	for i := 0; i < 30; i++ {
		events = append(events,
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"`+chunkText+`"}}]}`+"\n\n",
		)
	}
	events = append(events,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":60}}`+"\n\n",
		"data: [DONE]\n\n",
	)
	state := feedSSE(t, 300, events...)
	snap := state.snapshotLocked()
	require.Equal(t, 60, snap.OutputTokens, "include_usage 末块 completion_tokens 应精确覆盖")

	fullBytes := state.bytes / 4
	require.True(t, snap.OutputTokens < fullBytes/2,
		"usage 口径 (%d) 应显著小于全字节口径 (%d)", snap.OutputTokens, fullBytes)
}

func TestUsageInflightStreamParserOpenAIToolCalls(t *testing.T) {
	// 工具调用：参数在 choices[].delta.tool_calls[].function.arguments，
	// 文本兜底口径应计入参数字节。
	argChunk := strings.Repeat("a", 40)
	var events []string
	for i := 0; i < 10; i++ {
		events = append(events,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":"`+argChunk+`"}}]}}]}`+"\n\n",
		)
	}
	events = append(events,
		`data: {"choices":[],"usage":{"completion_tokens":100}}`+"\n\n",
	)
	state := feedSSE(t, 400, events...)
	snap := state.snapshotLocked()
	require.Equal(t, 100, snap.OutputTokens, "工具调用流同样以真实 usage 为准")

	// 去掉末块 usage 再验一次：文本兜底口径覆盖工具调用参数字节。
	stateNoUsage := feedSSE(t, 400, events[:len(events)-1]...)
	snapNoUsage := stateNoUsage.snapshotLocked()
	require.Equal(t, 10*len(argChunk)/4, snapNoUsage.OutputTokens,
		"无 usage 时工具调用参数按文本字节/4 兜底")
}

func TestUsageInflightStreamParserResponsesAPI(t *testing.T) {
	// OpenAI Responses API：response.output_text.delta 增量 + response.completed 终态。
	// 文本增量共 20×8=160 字节（≈40 token），终态 usage=55，取 max 后应精确取 55。
	var events []string
	for i := 0; i < 20; i++ {
		events = append(events,
			`event: response.output_text.delta`+"\n"+
				`data: {"type":"response.output_text.delta","delta":"abcdefgh"}`+"\n\n",
		)
	}
	events = append(events,
		`event: response.completed`+"\n"+
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":55}}}`+"\n\n",
	)
	state := feedSSE(t, 512, events...)
	snap := state.snapshotLocked()
	require.Equal(t, 55, snap.OutputTokens, "response.completed 终态 usage 应精确覆盖")
}

func TestUsageInflightStreamParserFallbackOnGarbage(t *testing.T) {
	// 非 SSE 二进制 / 畸形输入：首写惰性检测判定非流式，不挂解析器，
	// 估算回退 bytes/4 旧口径。
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	state := &usageInflightWriteState{
		ginCtx: c,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-garbage",
			StartedAt: time.Now(),
		},
	}
	garbage := []byte("\x00\x01\x02garbage-binary-payload\n\n")
	state.note(len(garbage), http.Header{}, false, garbage)
	require.Nil(t, state.stream, "首写不是 SSE 帧时不应挂解析器")

	snap := state.snapshotLocked()
	require.Equal(t, state.bytes/4, snap.OutputTokens,
		"解析器未挂载时必须保持 bytes/4 旧口径")
}

func TestUsageInflightStreamParserNonStreamUnaffected(t *testing.T) {
	// 非流式（无 stream 解析器）请求快照口径保持 bytes/4 不变。
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	state := &usageInflightWriteState{
		ginCtx: c,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-non-stream",
			StartedAt: time.Now(),
		},
	}
	payload := strings.Repeat("x", 400)
	state.note(len(payload), http.Header{}, false, []byte(payload))
	snap := state.snapshotLocked()
	require.Equal(t, 100, snap.OutputTokens, "非流式路径保持 bytes/4 口径")
}

func TestUsageInflightStreamParserHugePendingLineDropped(t *testing.T) {
	// 单独一行超出组帧上限：只丢这一行，不放弃整流；无非空事件时
	// 估算保持 bytes/4 旧口径，且应释放行缓冲、不膨胀内存。
	state := feedSSE(t, 1024, strings.Repeat("a", 64<<10+4096)+"\n\n")
	snap := state.snapshotLocked()
	require.False(t, state.stream.overflow, "单行超限不应永久放弃整流")
	require.Empty(t, state.stream.pending, "丢弃该行后应释放行缓冲")
	require.Equal(t, state.bytes/4, snap.OutputTokens, "无非空事件时保持旧口径")
}

func TestUsageInflightStreamParserCrossChunkFrame(t *testing.T) {
	// 单个 JSON 事件被 1 字节 chunk 切碎：组帧必须无损，最终仍取到真实 usage。
	state := feedSSE(t, 1,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`+"\n\n",
	)
	snap := state.snapshotLocked()
	require.Equal(t, 42, snap.OutputTokens, "跨 chunk 事件组帧后真实 usage 仍应生效")
}

// 单次写入 20KB、包含数百行合法 SSE：drain 必须先逐行消费，
// 不能因为「一次写入大」就整体放弃（pending 上限只约束尾部未完成的行）。
func TestUsageInflightStreamParserLargeMultiLineWrite(t *testing.T) {
	var b strings.Builder
	const lineCount = 300
	for i := 0; i < lineCount; i++ {
		b.WriteString(`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"abcd"}}` + "\n\n")
	}
	body := b.String()
	require.Greater(t, len(body), 20<<10, "构造的单次写入应超过旧上限")
	state := feedSSE(t, len(body), body) // 一次性写入 20KB+
	require.False(t, state.stream.overflow, "多行大写不应触发 abandon")

	snap := state.snapshotLocked()
	require.Equal(t, lineCount*len("abcd")/4, snap.OutputTokens,
		"逐行消费后文本口径应正常生效")
}

// 单行 20KB 一次性到达（含换行）：整行跳过，后续事件仍正常解析。
func TestUsageInflightStreamParserSingleHugeLineDropsOnly(t *testing.T) {
	line := "data: " + strings.Repeat("a", 20<<10) + "\n\n"
	state := feedSSE(t, len(line), line)
	require.False(t, state.stream.overflow, "单行超限不应放弃整流")

	snap := state.snapshotLocked()
	require.Equal(t, state.bytes/4, snap.OutputTokens, "被跳过的行不产生信号，保持旧口径")
}

// 1) 的验收：请求体 {"stream":true} + Accept: application/json + 响应首帧
// data: {...} → 首写惰性检测必须挂上解析器（旧的请求侧判断会漏掉这类客户端）。
func TestUsageInflightStreamLazyDetectFromBodyAndFirstFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	// OpenAI 兼容客户端常见组合：Accept 不是 SSE。
	c.Request.Header.Set("Accept", "application/json")

	state := &usageInflightWriteState{
		ginCtx: c,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-lazy-sse",
			StartedAt: time.Now(),
		},
	}
	// 请求侧判断不命中 → 不提前创建解析器。
	require.Nil(t, state.stream)

	// 响应头也不是 SSE（个别代理只回 application/json），但首帧是 data:。
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	chunk := []byte(`data: {"type":"message_delta","delta":{},"usage":{"output_tokens":33}}` + "\n\n")
	state.note(len(chunk), header, false, chunk)

	require.NotNil(t, state.stream, "首帧 data: 必须触发惰性挂载")
	snap := state.snapshotLocked()
	require.Equal(t, 33, snap.OutputTokens, "惰性挂载后真实 usage 应生效")
}

// 4) Content-Type: text/event-stream 但完整首帧尚未到达：不 panic；
// 响应头已声明 SSE，首写即可挂解析器。首个完整事件出现前仍用 bytes/4，
// 出现后立即切到解析值。
func TestUsageInflightStreamHeaderOnlyBeforeFirstFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("Accept", "application/json")

	state := &usageInflightWriteState{
		ginCtx: c,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-header-only",
			StartedAt: time.Now(),
		},
	}
	header := http.Header{}
	header.Set("Content-Type", "text/event-stream")

	// 首个写入是 200 字节的不完整帧前缀（无换行）：响应头已声明 SSE，
	// 首写即可挂解析器；尚无完整事件，估算仍走 bytes/4 = 200/4 = 50。
	full := []byte(`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` +
		strings.Repeat("a", 400) + `"}}` + "\n\n")
	require.Greater(t, len(full), 200)
	prefix := full[:200]
	state.note(len(prefix), header, false, prefix)
	require.NotNil(t, state.stream, "响应头声明 SSE 时首写即可挂解析器")
	require.False(t, state.stream.sawEvent, "不完整帧不应算作完整事件")
	require.Equal(t, 50, state.snapshotLocked().OutputTokens,
		"完整事件到达前继续用 bytes/4（200/4=50）")

	// 补齐剩余字节，完整事件 + 空行形成后：解析值（400 字节文本 → 100 token）接管。
	state.note(len(full)-len(prefix), header, false, full[len(prefix):])
	snap := state.snapshotLocked()
	require.Equal(t, 100, snap.OutputTokens, "完整事件到达后解析值接管")
}

// 任意切分一致：同一字节流按 1/7/64/4096/整块喂，estimate 必须相同。
func TestUsageInflightStreamParserSplitInvariance(t *testing.T) {
	stream := `event: message_start` + "\n" +
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hello world"}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"think"}}` + "\n\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}` + "\n\n"

	sizes := []int{1, 7, 64, 4096, len(stream)}
	var want int
	for i, size := range sizes {
		state := feedSSE(t, size, stream)
		got := state.snapshotLocked().OutputTokens
		if i == 0 {
			want = got
			require.Equal(t, 25, want, "真实 usage 应精确覆盖")
			continue
		}
		require.Equal(t, want, got, "chunkSize=%d 与 chunkSize=%d 估算必须一致", size, sizes[0])
	}
}

// 本轮核心：单行 >16KB 分多次写入到达时，只丢该行，后续事件仍被解析。
func TestUsageInflightStreamParserLongLineSplitAcrossWritesKeepsLaterEvents(t *testing.T) {
	stream := `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` +
		strings.Repeat("a", 20<<10) + `"}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"abcd"}}` + "\n\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}` + "\n\n"

	state := feedSSE(t, 1000, stream) // 超长行在拿到换行前就触顶 → 进入丢弃模式
	require.False(t, state.stream.overflow, "超长行不应永久放弃整流")
	require.False(t, state.stream.discarding, "换行到达后应退出丢弃模式")

	snap := state.snapshotLocked()
	require.Equal(t, 42, snap.OutputTokens,
		"只丢超长行；若把 20KB 文本算进去会得到数千，若整流被放弃则回退 bytes/4")
}

// 单事件 data 累计超 64KB：只丢该事件，后续事件继续解析。
func TestUsageInflightStreamParserEventOverflowDropsEventOnly(t *testing.T) {
	var b strings.Builder
	b.WriteString(`data: {"type":"content_block_delta"` + "\n")
	for i := 0; i < 70; i++ {
		b.WriteString("data: " + strings.Repeat("b", 1000) + "\n")
	}
	b.WriteString("\n")
	b.WriteString(`data: {"type":"message_delta","delta":{},"usage":{"output_tokens":42}}` + "\n\n")

	state := feedSSE(t, 512, b.String())
	require.False(t, state.stream.overflow, "单事件超限不应放弃整流")
	require.Equal(t, 42, state.snapshotLocked().OutputTokens, "后续事件仍应被解析")
}

// CRLF 行尾、": ping" 注释行、同一事件多 data 行拼接。
func TestUsageInflightStreamParserCRLFCommentAndMultiDataLines(t *testing.T) {
	stream := ": ping\r\n\r\n" +
		"data: {\"type\":\"content_block_delta\",\r\n" +
		"data: \"delta\":{\"type\":\"text_delta\",\"text\":\"abcdefgh\"}}\r\n\r\n"
	state := feedSSE(t, 5, stream)
	snap := state.snapshotLocked()
	require.Equal(t, 2, snap.OutputTokens, "8 字节文本应折算 2 token（CRLF/注释/多 data 行）")
}

// Gemini 原生流式：文本在 candidates[].content.parts[].text，usage 在
// usageMetadata.candidatesTokenCount（键名以 usage 开头，曾被 "usage" 引号
// 提示挡死）。
func TestUsageInflightStreamParserGeminiCandidates(t *testing.T) {
	textOnly := `data: {"candidates":[{"content":{"parts":[{"text":"abcdefgh"}]}}]}` + "\n\n"
	state := feedSSE(t, 64, textOnly)
	require.Equal(t, 2, state.snapshotLocked().OutputTokens,
		"Gemini 文本应计入兜底口径")

	withUsage := textOnly +
		`data: {"candidates":[],"usageMetadata":{"candidatesTokenCount":12}}` + "\n\n"
	state = feedSSE(t, 64, withUsage)
	require.Equal(t, 12, state.snapshotLocked().OutputTokens,
		"Gemini usageMetadata.candidatesTokenCount 应精确覆盖")
}

// 首个完整事件不含任何输出信号（OpenAI chat 首块只有 role）：解析值为 0，
// 但仍按解析值显示 0，不回退 bytes/4，避免外壳字节先虚高再随首个 delta 骤降。
func TestUsageInflightStreamParserZeroEstimateAfterFirstEvent(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"
	state := feedSSE(t, 16, stream)
	require.True(t, state.stream.sawEvent)
	require.Equal(t, 0, state.snapshotLocked().OutputTokens,
		"已见到完整事件后 estimate 为 0 也不应回退旧口径")
}

// 走真实写入入口（usageInflightWriter）的首写惰性检测：首块含 delta.text，
// 必须挂上解析器且首块数据不丢（estimate 非 0）。
func TestUsageInflightWriterLazyDetectKeepsFirstChunk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","stream":true}`))
	c.Request.Header.Set("Accept", "application/json")

	state := &usageInflightWriteState{
		ginCtx: c,
		snap: service.UsageInflightSnapshot{
			RequestID: "req-writer-lazy",
			StartedAt: time.Now(),
		},
	}
	require.False(t, usageInflightStream(c), "请求侧判定不应命中该客户端")
	require.Nil(t, state.stream)

	writer := &usageInflightWriter{ResponseWriter: c.Writer, state: state}
	first := `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"abcdefgh"}}` + "\n\n"
	n, err := writer.Write([]byte(first))
	require.NoError(t, err)
	require.Equal(t, len(first), n)

	require.NotNil(t, state.stream, "首帧 data: 必须触发惰性挂载")
	require.True(t, state.stream.sawEvent, "首块必须作为事件参与解析")
	// 8 字节 → 2 token；首块若丢失，estimate 为 0 且已 sawEvent，会显示 0。
	require.Equal(t, 2, state.snapshotLocked().OutputTokens, "首块数据不能被丢弃")
}

// usageInflightShortWriter 模拟下游短写：Write 只接受 limit 字节。
type usageInflightShortWriter struct {
	gin.ResponseWriter
	limit int
}

func (w *usageInflightShortWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		return w.limit, nil
	}
	return len(p), nil
}

// 短写只统计真正写出去的字节：未写出的部分不能算进流式解析。
func TestUsageInflightWriterCountsOnlyWrittenBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	state := &usageInflightWriteState{
		ginCtx: c,
		snap:   service.UsageInflightSnapshot{StartedAt: time.Now()},
	}
	writer := &usageInflightWriter{
		ResponseWriter: &usageInflightShortWriter{ResponseWriter: c.Writer, limit: 10},
		state:          state,
	}
	n, err := writer.Write([]byte("0123456789abcdef"))
	require.NoError(t, err)
	require.Equal(t, 10, n)
	require.Equal(t, 10, state.bytes, "只统计真正写出去的字节")
}

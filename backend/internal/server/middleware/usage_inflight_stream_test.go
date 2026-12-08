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
	// 非 SSE 二进制 / 畸形 JSON：解析器放弃，估算回退 bytes/4 旧口径。
	state := feedSSE(t, 64, "\x00\x01\x02garbage-binary-payload\n\n", "not-json\n\n")
	snap := state.snapshotLocked()
	require.Equal(t, state.bytes/4, snap.OutputTokens,
		"解析失败时必须回退 bytes/4 旧口径")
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

func TestUsageInflightStreamParserHugePendingAbandons(t *testing.T) {
	// 超长行超出 pending 上限：放弃解析，估算回退 bytes/4，不 panic、不膨胀内存。
	state := feedSSE(t, 1024, strings.Repeat("a", 64<<10+4096)+"\n\n")
	snap := state.snapshotLocked()
	require.Equal(t, state.bytes/4, snap.OutputTokens, "超限后回退旧口径")
	require.Nil(t, state.stream.pending, "放弃后应释放行缓冲")
}

func TestUsageInflightStreamParserCrossChunkFrame(t *testing.T) {
	// 单个 JSON 事件被 1 字节 chunk 切碎：组帧必须无损，最终仍取到真实 usage。
	state := feedSSE(t, 1,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`+"\n\n",
	)
	snap := state.snapshotLocked()
	require.Equal(t, 42, snap.OutputTokens, "跨 chunk 事件组帧后真实 usage 仍应生效")
}

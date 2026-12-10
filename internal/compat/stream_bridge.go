package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// 本文件服务于“先向客户端提交 SSE、再在后台连接上游”的流式路径：
// 上游 gateway 在发出响应头之前就可能缓冲数秒到一分钟以上，代理必须在
// 上游请求完成前先应答客户端；因此上游的 HTTP 错误与非流式响应都要
// 转换成流式编码器能消费的 SSE 块。

// UpstreamErrorSSE 把上游错误包装成流内错误负载（编码器会转成协议错误事件）。
// status 为 0 表示传输层错误（连接失败等），body 为错误正文或错误消息。
func UpstreamErrorSSE(status int, body []byte) []byte {
	message := extractUpstreamErrorMessage(body)
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" && status > 0 {
		message = http.StatusText(status)
	}
	if status > 0 {
		message = fmt.Sprintf("上游错误 (HTTP %d): %s", status, message)
	}
	payload := mustJSON(map[string]any{
		"error": map[string]any{"message": message},
	})
	var b bytes.Buffer
	b.WriteString("data: ")
	b.Write(payload)
	b.WriteString("\n\n")
	return b.Bytes()
}

// maxGatewayPeekBytes 对齐 csc 的 peekGatewayErrorBody：只看流开头的 4KB。
const maxGatewayPeekBytes = 4096

// PeekGatewayError 读取 SSE 流的开头判断首帧是否是 CoStrict 网关错误。
//
// 网关会在 200 + text/event-stream 的首帧里塞 {"error":[{"ApiError":"..."}]}，此时响应头
// 已经发出，客户端会把它当正常增量解析。csc 读取首帧（最多 4KB 或到第一个空行）识别后改写为 503。
//
// 返回的 consumed 是本次从 r 读走的全部字节（可能超过首帧，因为一次 Read 可能跨越多个事件），
// 调用方必须用 ReplayReader 把它们接回流里，否则后续事件会丢失。
func PeekGatewayError(r io.Reader) (consumed []byte, message string, isGateway bool) {
	consumed = readUntilFirstFrame(r)
	payload := firstFramePayload(consumed)
	if IsGatewayError(payload) {
		return consumed, GatewayErrorMessage(payload), true
	}
	return consumed, "", false
}

// readUntilFirstFrame 从 r 读到出现第一个空行（一个 SSE 事件结束）或达到字节上限为止，
// 返回期间读到的全部字节——多读的部分属于后续事件，必须原样交还给调用方。
func readUntilFirstFrame(r io.Reader) []byte {
	var buf bytes.Buffer
	chunk := make([]byte, 512)
	for buf.Len() < maxGatewayPeekBytes {
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if bytes.Contains(buf.Bytes(), []byte("\n\n")) {
				return buf.Bytes()
			}
		}
		if err != nil {
			break
		}
	}
	return buf.Bytes()
}

// firstFramePayload 从已读内容里取出第一条 data 负载；没有 data 行时原样返回（交给上层判定）。
func firstFramePayload(frame []byte) []byte {
	if idx := bytes.Index(frame, []byte("\n\n")); idx >= 0 {
		frame = frame[:idx]
	}
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if after, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			return bytes.TrimSpace(after)
		}
	}
	return bytes.TrimSpace(frame)
}

// ReplayReader 把已读出的 head 接回原 reader 之前，供后续照常消费整条流。
func ReplayReader(head []byte, rest io.Reader) io.Reader {
	if len(head) == 0 {
		return rest
	}
	return io.MultiReader(bytes.NewReader(head), rest)
}

// ChatJSONToSSE 把非流式 Chat Completions JSON 响应转成等价的 SSE 块序列，
// 兜底“客户端要流式但上游返回了完整 JSON”的情况，让流式编码器统一处理。
func ChatJSONToSSE(body []byte) []byte {
	var resp chatCompletionResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return UpstreamErrorSSE(0, body)
	}
	var b bytes.Buffer
	writeData := func(v any) {
		b.WriteString("data: ")
		b.Write(mustJSON(v))
		b.WriteString("\n\n")
	}
	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		delta := chatDelta{Role: "assistant"}
		if choice.Message.Content != "" {
			content := choice.Message.Content
			delta.Content = &content
		}
		if reasoning := choice.Message.reasoningText(); reasoning != "" {
			delta.ReasoningContent = &reasoning
		}
		for i, tc := range choice.Message.ToolCalls {
			index := i
			tc.Index = &index
			delta.ToolCalls = append(delta.ToolCalls, tc)
		}
		finish := choice.FinishReason
		if finish == "" {
			finish = "stop"
		}
		writeData(chatChunk{ID: resp.ID, Model: resp.Model, Choices: []chatChunkChoice{{Delta: delta, FinishReason: &finish}}})
	}
	if resp.Usage != nil {
		writeData(chatChunk{ID: resp.ID, Model: resp.Model, Usage: resp.Usage})
	}
	b.WriteString("data: [DONE]\n\n")
	return b.Bytes()
}

package proxy

import (
	"encoding/json"
	"io"
	"strings"
)

// 本文件负责截断的可诊断性。
//
// csc 在工具调用被输出上限截断时会自动续写（prefill continuation），因为它自己驱动工具循环，
// 知道该怎么重做。Router 是代理，工具循环在客户端手里，替它续写会改变客户端看到的对话语义，
// 所以 Router 不续写，只做 csc 同样重视的那件事：让截断看得见。
//
// 协议层信号本身已经完整：原生入口透传 finish_reason=length，Messages 输出 stop_reason=max_tokens，
// Responses 输出 status=incomplete + incomplete_details。这里补的是 Router 自己的日志——
// 之前截断不会留下任何记录，用户只能从客户端的报错里猜。

// truncationDetector 旁路观察上游响应，记录截断与工具参数不完整的情况。
// 它只读不改：流式时逐条解析 SSE 负载，非流式时整体解析。
type truncationDetector struct {
	isSSE   bool
	lineBuf []byte
	bodyBuf []byte

	truncated bool
	toolArgs  map[int]*strings.Builder
}

// maxTruncationBodyBytes 限制非流式响应的缓冲大小，避免大响应占用内存。
const maxTruncationBodyBytes = 1024 * 1024

func newTruncationDetector(format string) *truncationDetector {
	return &truncationDetector{isSSE: format == "sse", toolArgs: make(map[int]*strings.Builder)}
}

func (d *truncationDetector) wrap(r io.Reader) io.Reader {
	return &truncationReader{inner: r, detector: d}
}

// result 返回本次响应是否被截断，以及是否有工具调用参数停在不完整的 JSON 上。
// 参数不完整意味着客户端拿到的 tool_use 无法执行，只能重试。
func (d *truncationDetector) result() (truncated, toolArgsTruncated bool) {
	// 非流式响应整体缓冲在 bodyBuf 里，到这里才解析一次。
	if !d.isSSE && len(d.bodyBuf) > 0 {
		d.observePayload(d.bodyBuf)
	}
	truncated = d.truncated
	if !truncated {
		return truncated, false
	}
	for _, builder := range d.toolArgs {
		if args := builder.String(); args != "" && !json.Valid([]byte(args)) {
			return true, true
		}
	}
	return truncated, false
}

func (d *truncationDetector) observe(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if d.isSSE {
		d.observeSSE(chunk)
		return
	}
	if len(d.bodyBuf) < maxTruncationBodyBytes {
		remaining := maxTruncationBodyBytes - len(d.bodyBuf)
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		d.bodyBuf = append(d.bodyBuf, chunk...)
	}
}

func (d *truncationDetector) observeSSE(chunk []byte) {
	d.lineBuf = append(d.lineBuf, chunk...)
	for {
		idx := strings.IndexByte(string(d.lineBuf), '\n')
		if idx < 0 {
			if len(d.lineBuf) > maxTruncationBodyBytes {
				d.lineBuf = d.lineBuf[len(d.lineBuf)-maxTruncationBodyBytes:]
			}
			return
		}
		line := strings.TrimSpace(string(d.lineBuf[:idx]))
		d.lineBuf = d.lineBuf[idx+1:]
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		d.observePayload([]byte(payload))
	}
}

// toolCallArg 是上游负载里工具调用参数的最小形状，流式 delta 与非流式 message 共用。
type toolCallArg struct {
	Index    *int `json:"index"`
	Function struct {
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func (d *truncationDetector) observePayload(payload []byte) {
	var probe struct {
		Choices []struct {
			FinishReason *string       `json:"finish_reason"`
			Delta        *toolCallList `json:"delta"`
			Message      *toolCallList `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return
	}
	for _, choice := range probe.Choices {
		if choice.FinishReason != nil && *choice.FinishReason == "length" {
			d.truncated = true
		}
		if choice.Delta != nil {
			d.accumulate(choice.Delta.ToolCalls)
		}
		if choice.Message != nil {
			d.accumulate(choice.Message.ToolCalls)
		}
	}
}

type toolCallList struct {
	ToolCalls []toolCallArg `json:"tool_calls"`
}

// accumulate 按工具调用序号累积参数增量，供 result 判断是否构成完整 JSON。
func (d *truncationDetector) accumulate(calls []toolCallArg) {
	for _, call := range calls {
		index := 0
		if call.Index != nil {
			index = *call.Index
		}
		builder := d.toolArgs[index]
		if builder == nil {
			builder = &strings.Builder{}
			d.toolArgs[index] = builder
		}
		builder.WriteString(call.Function.Arguments)
	}
}

type truncationReader struct {
	inner    io.Reader
	detector *truncationDetector
}

func (r *truncationReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.detector.observe(p[:n])
	}
	return n, err
}

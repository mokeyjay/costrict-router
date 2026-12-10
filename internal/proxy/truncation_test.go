package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"costrict-router/internal/config"
	"costrict-router/internal/logx"
)

// truncatedToolBody 用 json.Marshal 生成上游负载，避免手写转义出错：
// finish_reason=length 且工具参数停在不完整的 JSON 上。
func truncatedToolBody(t *testing.T) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "length",
			"message": map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    0,
					"function": map[string]any{"arguments": `{"file_path": "/tmp/a"`},
				}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// completeToolBody 同样截断，但工具参数恰好是完整 JSON。
func completeToolBody(t *testing.T) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "length",
			"message": map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    0,
					"function": map[string]any{"arguments": `{"a": 1}`},
				}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestTruncationDetectorOnJSON(t *testing.T) {
	d := newTruncationDetector("json")
	d.observe([]byte(truncatedToolBody(t)))
	truncated, toolArgs := d.result()
	if !truncated {
		t.Fatal("finish_reason=length 应判定为截断")
	}
	if !toolArgs {
		t.Fatal("不完整的工具参数应被识别")
	}
}

func TestTruncationDetectorCompleteToolArgs(t *testing.T) {
	// 截断但工具参数恰好完整：不额外报「参数不完整」。
	d := newTruncationDetector("json")
	d.observe([]byte(completeToolBody(t)))
	truncated, toolArgs := d.result()
	if !truncated || toolArgs {
		t.Fatalf("truncated=%v toolArgs=%v, want true/false", truncated, toolArgs)
	}
}

func TestTruncationDetectorNotTruncated(t *testing.T) {
	d := newTruncationDetector("json")
	d.observe([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`))
	if truncated, _ := d.result(); truncated {
		t.Fatal("finish_reason=stop 不应判定为截断")
	}
}

func TestTruncationDetectorOnSSE(t *testing.T) {
	// 流式：参数分多条增量到达，跨行累积后判定。
	stream := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	d := newTruncationDetector("sse")
	if _, err := io.ReadAll(d.wrap(strings.NewReader(stream))); err != nil {
		t.Fatal(err)
	}
	truncated, toolArgs := d.result()
	if !truncated || !toolArgs {
		t.Fatalf("truncated=%v toolArgs=%v, want true/true", truncated, toolArgs)
	}
}

func TestTruncationDetectorSSECompleteArgs(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\":1}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	d := newTruncationDetector("sse")
	if _, err := io.ReadAll(d.wrap(strings.NewReader(stream))); err != nil {
		t.Fatal(err)
	}
	truncated, toolArgs := d.result()
	if !truncated || toolArgs {
		t.Fatalf("truncated=%v toolArgs=%v, want true/false", truncated, toolArgs)
	}
}

func TestTruncationDetectorIgnoresGarbage(t *testing.T) {
	d := newTruncationDetector("sse")
	stream := "data: not json\n\ndata: [DONE]\n\n"
	if _, err := io.ReadAll(d.wrap(strings.NewReader(stream))); err != nil {
		t.Fatal(err)
	}
	if truncated, _ := d.result(); truncated {
		t.Fatal("无法解析的负载不应判定为截断")
	}
}

func TestTruncationLoggedWithoutDebug(t *testing.T) {
	// 截断日志不依赖 debug：用户遇到工具调用没反应时，默认日志里就要能看到。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	upstream := truncatedToolBody(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(upstream)),
		}, nil
	})}
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: client,
		// debug 关闭：模拟默认部署。
		Logger: logx.New(&logs, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","max_tokens":80,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	text := logs.String()
	if !strings.Contains(text, "max_tokens=80") {
		t.Fatalf("截断日志应带上 max_tokens: %q", text)
	}
	if !strings.Contains(text, "不完整") && !strings.Contains(text, "incomplete") {
		t.Fatalf("截断日志应提示工具参数不完整: %q", text)
	}
}

func TestNoTruncationLogWhenComplete(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)),
		}, nil
	})}
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: client,
		Logger: logx.New(&logs, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if strings.Contains(logs.String(), "截断") {
		t.Fatalf("正常完成不应记录截断: %s", logs.String())
	}
}

// 回归：messages 非流式路径必须从上游原始字节检测截断。
// 转换后的响应体里 finish_reason 已变成 stop_reason，包装转换后的字节检测不到。
func TestTruncationDetectedOnMessagesNonStreaming(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	upstream := truncatedToolBody(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(upstream)),
		}, nil
	})}
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: client,
		Logger: logx.New(&logs, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":80,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	text := logs.String()
	if !strings.Contains(text, "max_tokens=80") {
		t.Fatalf("messages 非流式应记录截断: %q", text)
	}
}

// 回归：responses 非流式路径同样要检测。
func TestTruncationDetectedOnResponsesNonStreaming(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	upstream := truncatedToolBody(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(upstream)),
		}, nil
	})}
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: client,
		Logger: logx.New(&logs, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"m","max_output_tokens":80,"input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if !strings.Contains(logs.String(), "max_tokens") {
		t.Fatalf("responses 非流式应记录截断: %q", logs.String())
	}
}

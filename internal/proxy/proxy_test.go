package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"costrict-router/internal/auth"
	"costrict-router/internal/config"
	"costrict-router/internal/logx"
	"costrict-router/internal/testutil"
)

type fakeTokens struct {
	cfg            config.Config
	recoverCalls   int
	refreshedToken string
	refreshErr     error
}

func (f *fakeTokens) Config() config.Config {
	return f.cfg
}

func (f *fakeTokens) EnsureFreshToken(context.Context) error {
	return nil
}

// RecoverFrom401 模拟自愈：refreshedToken 为空表示换不到 token，调用方应放弃重放。
func (f *fakeTokens) RecoverFrom401(context.Context, string) (string, error) {
	f.recoverCalls++
	if f.refreshErr != nil || f.refreshedToken == "" {
		return "", f.refreshErr
	}
	f.cfg.AccessToken = f.refreshedToken
	return f.refreshedToken, nil
}

func TestForwardChatAddsCostrictHeaders(t *testing.T) {
	// 验证聊天转发会改写到真实上游路径，并按 csc 的 createCoStrictFetch 补齐请求头。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/chat-rag/api/v1/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer access" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("zgsm-client-id") != "machine" {
			t.Fatalf("headers = %+v", r.Header)
		}
		if got, want := r.Header.Get("User-Agent"), "csc/"+auth.DefaultClientVersion; got != want {
			t.Fatalf("User-Agent = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("X-Costrict-Version"), "costrict-cli-"+auth.DefaultClientVersion; got != want {
			t.Fatalf("X-Costrict-Version = %q, want %q", got, want)
		}
		if got := r.Header.Get("HTTP-Referer"); got != auth.RefererURL {
			t.Fatalf("HTTP-Referer = %q", got)
		}
		if got := r.Header.Get("X-Title"); got != auth.Title {
			t.Fatalf("X-Title = %q", got)
		}
		if got := r.Header.Get("zgsm-client-ide"); got != auth.ClientIDE {
			t.Fatalf("zgsm-client-ide = %q", got)
		}
		if got := r.Header.Get("agent-type"); got != auth.DefaultAgentType {
			t.Fatalf("agent-type = %q", got)
		}
		if got := r.Header.Get("X-Session-Id"); got != "session-1" {
			t.Fatalf("X-Session-Id = %q", got)
		}
		// X-Request-ID 必须是 UUID v7（第三段以 7 开头）。
		if got := r.Header.Get("X-Request-ID"); len(got) != 36 || got[14] != '7' {
			t.Fatalf("X-Request-ID = %q", got)
		}
		// csc 不发的扩展专有头不应再出现在上游请求里。
		for _, key := range []string{"x-user-id", "zgsm-provider", "x-caller", "x-quota-identity", "x-costrict-idea", "zgsm-request-id", "zgsm-task-id"} {
			if value := r.Header.Get(key); value != "" {
				t.Fatalf("%s 不应发送，实际 = %q", key, value)
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})}

	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
			MachineCode:     "machine",
			UserID:          "user",
		}},
		Client:    client,
		Logger:    logx.New(&strings.Builder{}, false),
		SessionID: "session-1",
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func testHandler(apiKeyHash string, client *http.Client) *Handler {
	return &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
			MachineCode:     "machine",
			UserID:          "user",
		}},
		Client: client,
		Logger: logx.New(&strings.Builder{}, false),
	}
}

func TestForwardResponsesConvertsThroughChatCompletions(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/chat-rag/api/v1/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"messages"`) || !strings.Contains(string(body), `hello`) {
			t.Fatalf("upstream body = %s", body)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl-1","model":"glm-5","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)),
		}, nil
	})}
	handler := testHandler(apiKeyHash, client)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"glm-5","input":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"object":"response"`) || !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Fatalf("response body = %s", rec.Body.String())
	}
}

func TestForwardAnthropicMessagesConvertsThroughChatCompletions(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/chat-rag/api/v1/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"messages"`) || !strings.Contains(string(body), `hello`) {
			t.Fatalf("upstream body = %s", body)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl-1","model":"glm-5","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`)),
		}, nil
	})}
	handler := testHandler(apiKeyHash, client)

	// 使用 Anthropic 风格的 x-api-key 鉴权。
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"glm-5","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"type":"message"`) || !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Fatalf("response body = %s", rec.Body.String())
	}
}

func TestResponsesRejectsMissingInput(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	called := false
	handler := testHandler(apiKeyHash, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return nil, nil
	})})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"glm-5","previous_response_id":"resp_1"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("upstream was called for unsupported request")
	}
}

func TestForwardCompatConvertsUpstreamErrorFormat(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"slow down","type":"ai_model_error"}}`)),
		}, nil
	})}
	handler := testHandler(apiKeyHash, client)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", rec.Code)
	}
	var anthropicErr map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &anthropicErr); err != nil {
		t.Fatal(err)
	}
	if anthropicErr["type"] != "error" {
		t.Fatalf("messages error not anthropic-shaped: %s", rec.Body.String())
	}
	if anthropicErr["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Fatalf("error type = %v", anthropicErr["error"])
	}
}

func TestForwardRequiresLocalAPIKey(t *testing.T) {
	// 本地 /v1 入口必须先校验本地 API Key，失败时不能触达上游。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	called := false
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			return nil, nil
		})},
	}

	for _, tc := range []struct {
		name          string
		authorization string
	}{
		{name: "missing"},
		{name: "wrong", authorization: "Bearer " + apiKey + "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			if called {
				t.Fatal("upstream was called without a valid local api key")
			}
		})
	}
}

func TestModelsRequiresLocalAPIKey(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	called := false
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			if r.URL.Path != "/ai-gateway/api/v1/models" {
				t.Fatalf("path = %s", r.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
			}, nil
		})},
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without key = %d body = %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("upstream was called without a local api key")
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status with key = %d body = %s", rec.Code, rec.Body.String())
	}
	if !called {
		t.Fatal("upstream was not called with a valid local api key")
	}
}

func TestAuthDisabledBypassesLocalAPIKey(t *testing.T) {
	called := false
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:      "https://example.com",
			AccessToken:  "access",
			RefreshToken: "refresh",
			// 鉴权已关闭：无 LocalAPIKeyHash、无 Authorization 头也应放行。
			AuthDisabled: true,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
			}, nil
		})},
	}

	// 不带任何 token 也能通过。
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("鉴权关闭时无 token 应放行, status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !called {
		t.Fatal("鉴权关闭时请求应转发到上游")
	}

	// 带空 token 也能通过。
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("鉴权关闭时空 token 应放行, status=%d", rec.Code)
	}
}

func TestModelsAliasOnlyForAnthropicClient(t *testing.T) {
	// 上游返回 OpenAI 风格的完整模型列表
	upstreamBody := `{"data":[{"id":"Tencent-glm-5.1","object":"model","created":1781070586,"owned_by":"","contextWindow":198000,"maxTokens":32000,"supportsImages":false}],"object":"list"}`
	newHandler := func() *Handler {
		return &Handler{
			Tokens: &fakeTokens{cfg: config.Config{
				BaseURL:      "https://example.com",
				AccessToken:  "access",
				RefreshToken: "refresh",
				AuthDisabled: true,
			}},
			Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(upstreamBody)),
				}, nil
			})},
		}
	}

	// Claude Code（带 anthropic-version 头）：
	// id 应加 claude- 前缀，补 display_name，并转为 Anthropic 格式。
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	newHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// Anthropic 格式：id 带 claude- 前缀
	if !strings.Contains(body, `"id":"claude-Tencent-glm-5.1"`) {
		t.Fatalf("Claude Code 应得到加前缀的 id: %s", body)
	}
	// Anthropic 格式：display_name 存在
	if !strings.Contains(body, `"display_name"`) {
		t.Fatalf("Claude Code 应得到 display_name: %s", body)
	}
	// Anthropic 格式：type 而非 object
	if !strings.Contains(body, `"type":"model"`) {
		t.Fatalf("Anthropic 格式应用 type=model: %s", body)
	}
	if strings.Contains(body, `"object":"model"`) {
		t.Fatalf("Anthropic 格式不应包含 object=model: %s", body)
	}
	// Anthropic 格式：created_at 而非 created
	if !strings.Contains(body, `"created_at"`) {
		t.Fatalf("Anthropic 格式应用 created_at: %s", body)
	}
	if strings.Contains(body, `"created":`) {
		t.Fatalf("Anthropic 格式不应包含 created: %s", body)
	}
	// Anthropic 格式：max_input_tokens 而非 contextWindow
	if !strings.Contains(body, `"max_input_tokens"`) {
		t.Fatalf("Anthropic 格式应用 max_input_tokens: %s", body)
	}
	if strings.Contains(body, `"contextWindow"`) {
		t.Fatalf("Anthropic 格式不应包含 contextWindow: %s", body)
	}
	// Anthropic 格式：max_tokens 而非 maxTokens
	if !strings.Contains(body, `"max_tokens"`) {
		t.Fatalf("Anthropic 格式应用 max_tokens: %s", body)
	}
	if strings.Contains(body, `"maxTokens"`) {
		t.Fatalf("Anthropic 格式不应包含 maxTokens: %s", body)
	}
	// Anthropic 格式：顶层有 has_more/first_id/last_id，无 object:"list"
	if !strings.Contains(body, `"has_more":false`) {
		t.Fatalf("Anthropic 格式应有 has_more: %s", body)
	}
	if strings.Contains(body, `"object":"list"`) {
		t.Fatalf("Anthropic 格式不应包含 object=list: %s", body)
	}
	// 不应包含 OpenAI 特有字段
	if strings.Contains(body, `"owned_by"`) {
		t.Fatalf("Anthropic 格式不应包含 owned_by: %s", body)
	}
	// Content-Length 必须与改写后 body 一致。
	if cl := rec.Result().Header.Get("Content-Length"); cl != strconv.Itoa(len(rec.Body.Bytes())) {
		t.Fatalf("Content-Length=%q 与实际 body 长度 %d 不一致", cl, len(rec.Body.Bytes()))
	}

	// Codex 客户端：转换为当前 models manager 要求的 {"models":[...]} 格式，不加 Claude 前缀。
	req2 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req2.Header.Set("User-Agent", "codex_cli_rs/0.135.0")
	rec2 := httptest.NewRecorder()
	newHandler().ServeHTTP(rec2, req2)
	body2 := rec2.Body.String()
	if strings.Contains(body2, "claude-") {
		t.Fatalf("Codex 客户端不应使用 Claude 别名: %s", body2)
	}
	if !strings.Contains(body2, `"slug": "Tencent-glm-5.1"`) {
		t.Fatalf("Codex 模型列表缺少真实模型: %s", body2)
	}
	if !strings.Contains(body2, `"models"`) {
		t.Fatalf("Codex 格式应包含 models: %s", body2)
	}
	if strings.Contains(body2, `"object":"model"`) || strings.Contains(body2, `"data"`) {
		t.Fatalf("Codex 格式不应保留 OpenAI 列表信封: %s", body2)
	}

	// 普通 OpenAI 客户端仍收到标准 data/object 列表，避免 Codex 专用格式污染通用接口。
	req3 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req3.Header.Set("User-Agent", "openai-go/1.0")
	rec3 := httptest.NewRecorder()
	newHandler().ServeHTTP(rec3, req3)
	body3 := rec3.Body.String()
	if !strings.Contains(body3, `"data"`) || !strings.Contains(body3, `"object":"model"`) {
		t.Fatalf("OpenAI 客户端应保留标准列表格式: %s", body3)
	}
}

func TestDebugLogsChatMetricsWithoutRequestBody(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), "secret prompt") {
				t.Fatalf("upstream body = %s", body)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)),
			}, nil
		})},
		Logger: logx.New(&logs, true),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[{"role":"user","content":"secret prompt"}],"max_tokens":100,"temperature":0.7}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	logText := logs.String()
	if !containsAny(logText, "chat metrics", "对话指标") || !strings.Contains(logText, "gpt-test") || !containsAny(logText, "usage=prompt=10 completion=5 total=15", "token=输入=10 输出=5 总计=15") {
		t.Fatalf("metrics log missing expected fields: %s", logText)
	}
	if strings.Contains(logText, "secret prompt") {
		t.Fatalf("debug log leaked request body: %s", logText)
	}
}

func TestDebugFullRequestLogsRequestBody(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)),
			}, nil
		})},
		Logger:           logx.New(&logs, true),
		DebugFullRequest: true,
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[{"role":"user","content":"secret prompt"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	logText := logs.String()
	if !strings.Contains(logText, "forward request") || !strings.Contains(logText, "secret prompt") {
		t.Fatalf("full request log missing request body: %s", logText)
	}
}

func TestDebugLogsSSEUsageMetrics(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var logs strings.Builder
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "access",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		}},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
				"data: [DONE]\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		Logger: logx.New(&logs, true),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "true") || !containsAny(logs.String(), "usage=prompt=3 completion=2 total=5", "token=输入=3 输出=2 总计=5") {
		t.Fatalf("SSE metrics log missing expected fields: %s", logs.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestHealthzOnlyReturnsHealthState(t *testing.T) {
	// 健康检查无鉴权，只能返回最小健康状态，避免暴露本地配置详情。
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:               "https://example.com",
			ListenAddr:            "127.0.0.1:14567",
			AccessToken:           "abcdefghijklmnopqrstuvwxyz",
			RefreshToken:          "refreshabcdefghijklmnopqrstuvwxyz",
			LocalAPIKeyHash:       "v1:sha256:salt:digest",
			MachineCode:           "machineabcdefghijklmnopqrstuvwxyz",
			UserID:                "useridabcdefghijklmnopqrstuvwxyz",
			AccessTokenExpiresAt:  time.Unix(1893456000, 0),
			RefreshTokenExpiresAt: time.Unix(1893456000, 0),
		}},
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["ok"] != true || len(payload) != 1 {
		t.Fatalf("healthz 应只返回 ok 字段: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "abcdefghijklmnopqrstuvwxyz") || strings.Contains(rec.Body.String(), "https://example.com") {
		t.Fatalf("healthz leaked detailed config: %s", rec.Body.String())
	}
}

func TestStatusRedactsTokensAndRequiresAuth(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	handler := &Handler{
		Tokens: &fakeTokens{cfg: config.Config{
			BaseURL:               "https://example.com",
			ListenAddr:            "127.0.0.1:14567",
			AccessToken:           "abcdefghijklmnopqrstuvwxyz",
			RefreshToken:          "refreshabcdefghijklmnopqrstuvwxyz",
			LocalAPIKeyHash:       apiKeyHash,
			MachineCode:           "machineabcdefghijklmnopqrstuvwxyz",
			UserID:                "useridabcdefghijklmnopqrstuvwxyz",
			AccessTokenExpiresAt:  time.Unix(1893456000, 0),
			RefreshTokenExpiresAt: time.Unix(1893456000, 0),
		}},
		StatusToken: "shutdown-token",
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without auth = %d body=%s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assertStatusPayloadRedacted(t, rec)

	req = httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("X-Shutdown-Token", "shutdown-token")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assertStatusPayloadRedacted(t, rec)
}

func assertStatusPayloadRedacted(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("status leaked token-like value: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "https://example.com") {
		t.Fatalf("status leaked full base_url: %s", rec.Body.String())
	}
	if payload["local_api_key_configured"] != true {
		t.Fatalf("local_api_key_configured = %v", payload["local_api_key_configured"])
	}
}

func localAPIKeyForTest(t *testing.T) (string, string) {
	t.Helper()
	apiKey, err := config.GenerateLocalAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := config.HashLocalAPIKey(apiKey)
	if err != nil {
		t.Fatal(err)
	}
	return apiKey, hash
}

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func TestUpstream401TriggersTokenRefreshAndReplay(t *testing.T) {
	// 对齐 csc 的 recoverFrom401：上游 401 时强制刷新 token 并换新 X-Request-ID 重放一次。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	var authHeaders []string
	var requestIDs []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		requestIDs = append(requestIDs, r.Header.Get("X-Request-ID"))
		if len(authHeaders) == 1 {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"token expired"}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})}

	tokens := &fakeTokens{
		cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "stale",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		},
		refreshedToken: "fresh",
	}
	handler := &Handler{Tokens: tokens, Client: client, Logger: logx.New(&strings.Builder{}, false)}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if tokens.recoverCalls != 1 {
		t.Fatalf("RecoverFrom401 调用次数 = %d, want 1", tokens.recoverCalls)
	}
	if len(authHeaders) != 2 {
		t.Fatalf("上游请求次数 = %d, want 2", len(authHeaders))
	}
	if authHeaders[0] != "Bearer stale" || authHeaders[1] != "Bearer fresh" {
		t.Fatalf("Authorization 序列 = %v", authHeaders)
	}
	if requestIDs[0] == requestIDs[1] {
		t.Fatalf("重放应使用新的 X-Request-ID，实际两次相同: %s", requestIDs[0])
	}
}

func TestUpstream401DoesNotRetryTwice(t *testing.T) {
	// 最多重放一次：第二次仍 401 时直接返回，不无限重试。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unauthorized"}}`)),
		}, nil
	})}
	tokens := &fakeTokens{
		cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "stale",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		},
		refreshedToken: "fresh",
	}
	handler := &Handler{Tokens: tokens, Client: client, Logger: logx.New(&strings.Builder{}, false)}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if calls != 2 {
		t.Fatalf("上游请求次数 = %d, want 2", calls)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestGatewayErrorInJSONNormalizedTo503(t *testing.T) {
	// 网关用 200 携带 {"error":[{"ApiError":"..."}]}，原生入口也要改写成 503。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":[{"ApiError":"channel_error"}]}`)),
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
		Logger: logx.New(&strings.Builder{}, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "channel_error") {
		t.Fatalf("body 应保留网关错误信息: %s", rec.Body.String())
	}
}

func TestGatewayErrorInSSEFirstFrameNormalizedTo503(t *testing.T) {
	// 流式首帧是网关错误时改写为 503，且不能丢掉后续事件。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := "data: {\"error\":[{\"ApiError\":\"upstream down\"}]}\n\ndata: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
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
		Logger: logx.New(&strings.Builder{}, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream down") {
		t.Fatalf("body 应保留网关错误信息: %s", rec.Body.String())
	}
}

func TestSSEStreamPreservesEventsAfterPeek(t *testing.T) {
	// 窥探首帧后必须把已读字节接回流：多事件流的内容不能丢。
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"second\"}}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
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
		Logger: logx.New(&strings.Builder{}, false),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	body := rec.Body.String()
	for _, want := range []string{"first", "second", "total_tokens"} {
		if !strings.Contains(body, want) {
			t.Fatalf("响应丢失了 %q: %s", want, body)
		}
	}
}

// 回归：换不到新 token 时必须放弃重放，把上游原始 401 返回给客户端。
// 用同一个失效 token 再打一次只会浪费请求，且会掩盖上游的真实错误体。
func TestUpstream401WithoutRecoveryDoesNotReplay(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"account suspended"}}`)),
		}, nil
	})}
	// refreshedToken 为空：换不到 token。
	tokens := &fakeTokens{
		cfg: config.Config{
			BaseURL:         "https://example.com",
			AccessToken:     "stale",
			RefreshToken:    "refresh",
			LocalAPIKeyHash: apiKeyHash,
		},
		refreshErr: errors.New("refresh token invalid"),
	}
	handler := &Handler{Tokens: tokens, Client: client, Logger: logx.New(&strings.Builder{}, false)}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if calls != 1 {
		t.Fatalf("换不到 token 时不应重放，上游请求次数 = %d, want 1", calls)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	// 上游的原始错误体必须原样返回，不能被重放结果覆盖。
	if !strings.Contains(rec.Body.String(), "account suspended") {
		t.Fatalf("应返回上游原始 401 响应体: %s", rec.Body.String())
	}
}

// 视觉模型图片必须原样透传给上游；非视觉模型必须剥离成提示文本。
//
// 图片由 compat 包的 validPNG 生成：手写 base64 曾用过一张 CRC 损坏的 PNG，
// 上游返回 400 后被误判成"视觉模型不支持图片"。
func TestImageForwardingAndStripping(t *testing.T) {
	// 上游按模型名决定是否声明支持图片，模拟真实 /models 接口的 supportsImages 字段。
	upstreamModels := `{"data":[
		{"id":"vision-model","supportsImages":true},
		{"id":"text-model","supportsImages":false}
	]}`

	tests := []struct {
		name       string
		model      string
		wantImage  bool // 上游请求体里应保留图片
		wantNotice bool // 上游请求体里应出现剥离提示
	}{
		{"视觉模型保留图片", "vision-model", true, false},
		{"非视觉模型剥离图片", "text-model", false, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			apiKey, apiKeyHash := localAPIKeyForTest(t)
			var upstreamBody string
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/models") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(upstreamModels)),
					}, nil
				}
				body, _ := io.ReadAll(r.Body)
				upstreamBody = string(body)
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
				Logger: logx.New(&strings.Builder{}, false),
				Models: NewModelResolver(),
			}

			imageURL := testutil.ValidPNGDataURL(1)
			reqBody := `{"model":"` + test.model + `","max_tokens":100,"messages":[{"role":"user","content":[` +
				`{"type":"text","text":"What color?"},` +
				`{"type":"image_url","image_url":{"url":"` + imageURL + `"}}]}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			if test.wantImage && !strings.Contains(upstreamBody, "image_url") {
				t.Fatalf("视觉模型应保留图片，上游请求体: %s", upstreamBody)
			}
			if !test.wantImage && strings.Contains(upstreamBody, "image_url") {
				t.Fatalf("非视觉模型应剥离图片，上游请求体: %s", upstreamBody)
			}
			if test.wantNotice && !strings.Contains(upstreamBody, "An image was removed") {
				t.Fatalf("剥离后应写入提示文本，上游请求体: %s", upstreamBody)
			}
		})
	}
}

// 原生透传入口必须在本地拒绝远程图片 URL：上游返回的是含混的 channel_error
// （fetch object failed），Router 也不代为下载以避免 SSRF。
func TestNativeEntryRejectsRemoteImageURL(t *testing.T) {
	apiKey, apiKeyHash := localAPIKeyForTest(t)
	called := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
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
		Logger: logx.New(&strings.Builder{}, false),
	}

	reqBody := `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("远程图片应在本地拒绝，不应转发到上游")
	}
	if !strings.Contains(rec.Body.String(), "远程图片") {
		t.Fatalf("错误信息应说明原因: %s", rec.Body.String())
	}
}

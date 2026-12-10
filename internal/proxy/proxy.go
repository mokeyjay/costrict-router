package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"costrict-router/internal/auth"
	"costrict-router/internal/compat"
	"costrict-router/internal/config"
	"costrict-router/internal/gitctx"
	"costrict-router/internal/i18n"
	"costrict-router/internal/ids"
	"costrict-router/internal/logx"
)

type TokenProvider interface {
	Config() config.Config
	EnsureFreshToken(context.Context) error
	// RecoverFrom401 在上游返回 401 时换一个新 token，返回空串表示无法恢复。
	RecoverFrom401(ctx context.Context, staleAccessToken string) (string, error)
}

type Handler struct {
	Tokens           TokenProvider
	Client           *http.Client
	Logger           *logx.Logger
	DebugFullRequest bool
	// StatusToken 允许后台 CLI 通过 PID 文件中的本机 token 读取脱敏状态，
	// 避免要求用户记住只显示一次的本地 API Key。
	StatusToken string
	// Models 把未知模型名替换为第一个可用模型；为 nil 时不做替换（原样透传）。
	Models *ModelResolver
	// Git 采集 csc 上报的 git 上下文请求头；为 nil 时不发这三个头。
	Git *gitctx.Collector
	// SessionID 是本次进程生命周期内固定的会话标识，对应 csc 的 X-Session-Id。
	SessionID string
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		h.handleHealth(w)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
		if !h.authorizeStatus(w, r) {
			return
		}
		h.handleStatus(w)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		if !h.authorizeLocalAPIKey(w, r) {
			return
		}
		h.forward(w, r, "/chat-rag/api/v1/chat/completions", true)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
		if !h.authorizeLocalAPIKey(w, r) {
			return
		}
		h.forwardCompat(w, r, compat.ResponsesCodec{})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
		if !h.authorizeLocalAPIKey(w, r) {
			return
		}
		h.forwardCompat(w, r, compat.MessagesCodec{})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/count_tokens":
		if !h.authorizeLocalAPIKey(w, r) {
			return
		}
		h.handleCountTokens(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		if !h.authorizeLocalAPIKey(w, r) {
			return
		}
		h.handleModels(w, r)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", i18n.T("local route not found", "未找到本地路由"))
	}
}

func (h *Handler) handleHealth(w http.ResponseWriter) {
	cfg := h.Tokens.Config()
	payload := map[string]any{
		"ok": cfg.LoggedIn(),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *Handler) handleStatus(w http.ResponseWriter) {
	cfg := h.Tokens.Config()
	payload := map[string]any{
		"ok":                       cfg.LoggedIn(),
		"base_url":                 config.Redact(cfg.BaseURL),
		"listen_addr":              cfg.ListenAddr,
		"machine_code":             config.Redact(cfg.MachineCode),
		"user_id":                  config.Redact(cfg.UserID),
		"access_token":             config.Redact(cfg.AccessToken),
		"refresh_token":            config.Redact(cfg.RefreshToken),
		"access_expires":           cfg.AccessTokenExpiresAt,
		"local_api_key_configured": cfg.LocalAPIKeyHash != "",
		"auth_disabled":            cfg.AuthDisabled,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *Handler) authorizeStatus(w http.ResponseWriter, r *http.Request) bool {
	cfg := h.Tokens.Config()
	if cfg.AuthDisabled || validLocalAPIKey(cfg, r) {
		return true
	}
	if validStatusToken(h.StatusToken, r.Header.Get("X-Shutdown-Token")) {
		return true
	}
	if cfg.LocalAPIKeyHash == "" {
		writeOpenAIError(w, http.StatusInternalServerError, "configuration_error", i18n.T("local API key is not configured; restart costrict-router to generate one", "本地 API Key 未配置，请重启 costrict-router 生成"))
		return false
	}
	writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", i18n.T("missing or invalid local API key", "缺少或提供了无效的本地 API Key"))
	return false
}

func (h *Handler) authorizeLocalAPIKey(w http.ResponseWriter, r *http.Request) bool {
	cfg := h.Tokens.Config()
	if cfg.AuthDisabled {
		// 鉴权已被显式关闭：不校验本地 API Key，无 token 或空 token 均放行。
		return true
	}
	if cfg.LocalAPIKeyHash == "" {
		writeOpenAIError(w, http.StatusInternalServerError, "configuration_error", i18n.T("local API key is not configured; restart costrict-router to generate one", "本地 API Key 未配置，请重启 costrict-router 生成"))
		return false
	}
	apiKey := localAPIKeyFromRequest(r)
	if apiKey == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", i18n.T("missing local API key", "缺少本地 API Key"))
		return false
	}
	if !cfg.VerifyLocalAPIKey(apiKey) {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", i18n.T("invalid local API key", "本地 API Key 无效"))
		return false
	}
	return true
}

func validLocalAPIKey(cfg config.Config, r *http.Request) bool {
	return cfg.LocalAPIKeyHash != "" && cfg.VerifyLocalAPIKey(localAPIKeyFromRequest(r))
}

func localAPIKeyFromRequest(r *http.Request) string {
	apiKey, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok || apiKey == "" {
		// Anthropic 风格客户端用 x-api-key 鉴权，OpenAI 风格用 Authorization: Bearer，两者都接受。
		apiKey = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	return apiKey
}

// handleCountTokens 本地估算 Anthropic count_tokens 请求。上游没有对应接口，
// 而 Claude Code 会调它跟踪上下文用量；返回启发式估算值，避免 404 让客户端反复降级。
func (h *Handler) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	tokens, err := compat.EstimateMessagesTokens(body)
	if err != nil {
		if apiErr := compat.AsAPIError(err); apiErr != nil {
			writeAnthropicError(w, apiErr.Status, apiErr.Type, apiErr.Message)
			return
		}
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": tokens})
}

// forwardCompat 处理需要协议转换的入口（/v1/responses、/v1/messages）：
// 先把客户端请求体翻译成 Chat Completions，转发到上游，再把响应翻译回客户端协议。
func (h *Handler) forwardCompat(w http.ResponseWriter, r *http.Request, codec compat.Codec) {
	start := time.Now()
	// 转换入口的本地错误按客户端协议输出信封：/v1/messages 用 Anthropic 形状，
	// /v1/responses 用 OpenAI 形状，避免客户端 SDK 解析错误体失败。
	writeErr := func(status int, typ, message string) {
		if codec.Name() == "messages" {
			writeAnthropicError(w, status, typ, message)
			return
		}
		writeOpenAIError(w, status, typ, message)
	}
	writeAPIErr := func(err error, fallbackStatus int, fallbackType string) {
		if apiErr := compat.AsAPIError(err); apiErr != nil {
			writeErr(apiErr.Status, apiErr.Type, apiErr.Message)
			return
		}
		writeErr(fallbackStatus, fallbackType, err.Error())
	}
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	chatBody, stream, err := codec.DecodeRequest(bodyBytes)
	if err != nil {
		writeAPIErr(err, http.StatusBadRequest, "invalid_request_error")
		return
	}

	if err := h.Tokens.EnsureFreshToken(r.Context()); err != nil {
		writeErr(http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	cfg := h.Tokens.Config()
	if !cfg.LoggedIn() {
		writeErr(http.StatusUnauthorized, "authentication_error", i18n.T("not logged in; run costrict-router login first", "未登录，请先执行 costrict-router login"))
		return
	}

	// 未知模型替换：codex 辅助功能（multi_agent/guardian/记忆）与 claude-code 会用上游不存在的
	// 模型名，统一替换成兜底模型（用户配置的 fallback_model 或第一个可用模型），避免这些功能失败。
	h.ensureModels(r.Context(), cfg)
	chatBody = h.applyModelSubstitution(chatBody, cfg.FallbackModel)
	// 按上游声明的模型能力调整请求体（上限参数名、非视觉模型剥离图片）。
	chatBody = h.applyUpstreamModelMeta(chatBody)
	chatBody, err = compat.ApplyUpstreamModelPolicy(chatBody, cfg.ModelPolicyOverrides)
	if err != nil {
		writeErr(http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	parallelToolCalls := compat.ChatParallelToolCalls(chatBody)

	upstreamURL, err := joinURL(cfg.BaseURL, "/chat-rag/api/v1/chat/completions")
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "configuration_error", err.Error())
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(chatBody))
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "proxy_error", err.Error())
		return
	}
	copySelectedHeaders(req.Header, r.Header)
	req.Header.Set("Content-Type", "application/json")
	applyCostrictHeaders(req.Header, cfg, r, h.SessionID, h.gitContext())

	requestID := req.Header.Get("X-Request-ID")
	chatSummary := summarizeChatRequest(chatBody)
	if h.Logger != nil && h.Logger.DebugEnabled() && h.DebugFullRequest {
		h.Logger.Debugf("forward %s request id=%s method=%s path=%s upstream=%s headers=%v body=%q",
			codec.Name(), requestID, r.Method, r.URL.Path, upstreamURL, logx.RedactHeader(req.Header), logx.TruncateBody(chatBody, 32*1024))
	}

	// 流式请求先向客户端提交 SSE 再连上游：上游 gateway 在发出响应头前就可能
	// 缓冲数秒到一分钟以上，同步等待会让客户端按空闲超时断开。
	if stream {
		h.streamCompatResponse(w, r, codec, req, requestID, chatSummary, modelName(chatBody), parallelToolCalls, len(chatBody), start)
		return
	}

	resp, err := h.doWithAuthRetry(r.Context(), req)
	headersAt := time.Now()
	if err != nil {
		h.logUpstreamFailure(r, requestID, err)
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	h.logAutoSelection(resp, requestID)

	status := resp.StatusCode
	outputFormat := responseFormat(resp.Header)
	var responseBody io.Reader = resp.Body
	// 截断检测必须看上游原始字节：转换后的响应体里 finish_reason 已变成 stop_reason，
	// 检测器认不出来。检测始终开启（不随 debug），否则截断不留任何痕迹。
	truncation := newTruncationDetector(outputFormat)
	switch {
	case status >= 200 && status < 300:
		upstreamBody, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", readErr.Error())
			return
		}
		truncation.observePayload(upstreamBody)
		// 网关会用 200 携带 {"error":[{"ApiError":"..."}]}，按 csc 归一化成 503，
		// 否则客户端会把错误体当正常响应解析。
		if compat.IsGatewayError(upstreamBody) {
			status = compat.GatewayErrorStatus
			responseBody = bytes.NewReader(codec.EncodeError(status, upstreamBody))
			copyTransformedResponseHeaders(w.Header(), resp.Header, "application/json")
			outputFormat = "json"
			break
		}
		converted, convertErr := codec.EncodeResponse(upstreamBody, parallelToolCalls)
		if convertErr != nil {
			writeOpenAIError(w, http.StatusBadGateway, "proxy_error", convertErr.Error())
			return
		}
		responseBody = bytes.NewReader(converted)
		copyTransformedResponseHeaders(w.Header(), resp.Header, "application/json")
		outputFormat = "json"
	default:
		// 上游错误体是 OpenAI 形状，转换成目标协议的错误信封，避免客户端 SDK 解析失败。
		upstreamBody, _ := io.ReadAll(resp.Body)
		truncation.observePayload(upstreamBody)
		responseBody = bytes.NewReader(codec.EncodeError(status, upstreamBody))
		copyTransformedResponseHeaders(w.Header(), resp.Header, "application/json")
		outputFormat = "json"
	}

	var collector *responseMetricsCollector
	if h.Logger != nil && h.Logger.DebugEnabled() {
		collector = newResponseMetricsCollector(start, headersAt, outputFormat)
		responseBody = collector.wrap(responseBody)
	}
	w.WriteHeader(status)
	_, copyErr := copyAndFlush(w, responseBody)
	h.logTruncation(requestID, r, chatSummary, truncation)
	if h.Logger != nil {
		if h.Logger.DebugEnabled() {
			if collector != nil {
				h.logChatMetrics(requestID, r, status, start, chatSummary, collector.finish(), len(chatBody), copyErr)
			}
		} else if status >= 400 {
			h.Logger.Warnf(i18n.T("upstream returned error method=%s path=%s status=%d request_id=%s duration=%s", "上游返回错误 method=%s path=%s status=%d request_id=%s duration=%s"),
				r.Method, r.URL.Path, status, requestID, time.Since(start))
		}
	}
	if copyErr != nil && h.Logger != nil {
		h.Logger.Warnf(i18n.T("failed to copy upstream response request_id=%s err=%v", "复制上游响应失败 request_id=%s err=%v"), requestID, copyErr)
	}
}

// doWithAuthRetry 发出上游请求，上游返回 401 时换新 token 并用新的 X-Request-ID 重放一次。
//
// 对齐 csc 的 recoverFrom401：token 可能在别的进程里被轮换，或本地缓存的过期时间不准，
// 这时直接失败会让客户端看到无谓的 401。最多重放一次；换不到新 token 时放弃重放，
// 把上游原始的 401 响应体返回给客户端——用同一个失效 token 再打一次只会浪费请求。
func (h *Handler) doWithAuthRetry(ctx context.Context, req *http.Request) (*http.Response, error) {
	resp, err := h.httpClient().Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	staleToken := bearerValue(req.Header.Get("Authorization"))

	// 先把上游的 401 响应体留下来：换不到 token 时要原样返回给客户端。
	originalBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	newToken, refreshErr := h.Tokens.RecoverFrom401(ctx, staleToken)
	if newToken == "" {
		if h.Logger != nil {
			h.Logger.Warnf(i18n.T("upstream returned 401 and token recovery failed; not retrying: %v", "上游返回 401 且无法换新 token，不重放: %v"), refreshErr)
		}
		return &http.Response{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Header:     resp.Header,
			Body:       io.NopCloser(bytes.NewReader(originalBody)),
			Request:    resp.Request,
		}, nil
	}
	if h.Logger != nil && refreshErr == nil {
		h.Logger.Infof(i18n.T("upstream returned 401; retrying with refreshed token", "上游返回 401，已换新 token 重放"))
	}

	replay, err := cloneRequestForRetry(req, newToken)
	if err != nil {
		return nil, err
	}
	return h.httpClient().Do(replay)
}

// bearerValue 取出 Authorization 头里的 token 值，取不到时返回空串。
func bearerValue(header string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// cloneRequestForRetry 复制请求并换上新 token 与新的 X-Request-ID（csc 重放时也会重新生成）。
func cloneRequestForRetry(req *http.Request, accessToken string) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = body
	}
	clone.Header.Set("Authorization", "Bearer "+accessToken)
	clone.Header.Set("X-Request-ID", ids.UUIDv7())
	return clone, nil
}

// streamCompatResponse 处理流式协议转换：立即向客户端提交 200 + SSE（编码器随即发出
// 起始事件并周期保活），上游请求在后台进行。代价是上游错误只能以流内错误事件送达，
// 无法再映射为 HTTP 状态码；上游响应头也不再透传（此时客户端头已发出）。
func (h *Handler) streamCompatResponse(w http.ResponseWriter, r *http.Request, codec compat.Codec, req *http.Request, requestID string, chatSummary chatRequestSummary, model string, parallelToolCalls bool, requestBytes int, start time.Time) {
	pr, pw := io.Pipe()
	encoded := codec.EncodeStream(pr, model, parallelToolCalls)
	// 客户端中途断开时 copyAndFlush 会停止消费；关闭编码器出口可解除其内部
	// goroutine 的写阻塞，避免泄漏。
	if closer, ok := encoded.(io.Closer); ok {
		defer closer.Close()
	}

	var upstreamStatus atomic.Int64
	// 截断检测观察上游原始字节：编码器输出里 finish_reason 已被转成 stop_reason，
	// 在那里判断会晚于客户端收到截断内容的时刻。
	truncation := newTruncationDetector("sse")
	go func() {
		defer pw.Close()
		resp, err := h.doWithAuthRetry(r.Context(), req)
		if err != nil {
			h.logUpstreamFailure(r, requestID, err)
			_, _ = pw.Write(compat.UpstreamErrorSSE(0, []byte(err.Error())))
			return
		}
		defer resp.Body.Close()
		upstreamStatus.Store(int64(resp.StatusCode))
		h.logAutoSelection(resp, requestID)
		switch {
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			body, _ := io.ReadAll(resp.Body)
			if h.Logger != nil {
				h.Logger.Warnf(i18n.T("upstream returned error method=%s path=%s status=%d request_id=%s duration=%s", "上游返回错误 method=%s path=%s status=%d request_id=%s duration=%s"),
					r.Method, r.URL.Path, resp.StatusCode, requestID, time.Since(start))
			}
			_, _ = pw.Write(compat.UpstreamErrorSSE(resp.StatusCode, body))
		case responseFormat(resp.Header) != "sse":
			// 上游没按流式返回（整体缓冲成 JSON），转成等价 SSE 块交给编码器。
			body, _ := io.ReadAll(resp.Body)
			truncation.observePayload(body)
			_, _ = pw.Write(compat.ChatJSONToSSE(body))
		default:
			// 网关可能在 200 的 SSE 首帧里塞错误对象：识别出来改写成流内错误事件，
			// 否则编码器会把它当正常增量发给客户端。
			head, gatewayMessage, isGateway := compat.PeekGatewayError(resp.Body)
			if isGateway {
				upstreamStatus.Store(int64(compat.GatewayErrorStatus))
				if h.Logger != nil {
					h.Logger.Warnf(i18n.T("upstream gateway error in stream: %s request_id=%s", "上游流内网关错误: %s request_id=%s"), gatewayMessage, requestID)
				}
				_, _ = pw.Write(compat.UpstreamErrorSSE(compat.GatewayErrorStatus, head))
				return
			}
			_, copyErr := io.Copy(pw, truncation.wrap(compat.ReplayReader(head, resp.Body)))
			if copyErr != nil {
				_ = pw.CloseWithError(copyErr)
			}
		}
	}()

	var collector *responseMetricsCollector
	responseBody := io.Reader(encoded)
	if h.Logger != nil && h.Logger.DebugEnabled() {
		collector = newResponseMetricsCollector(start, start, "sse")
		responseBody = collector.wrap(responseBody)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, copyErr := copyAndFlush(w, responseBody)
	h.logTruncation(requestID, r, chatSummary, truncation)
	if h.Logger != nil && h.Logger.DebugEnabled() && collector != nil {
		h.logChatMetrics(requestID, r, int(upstreamStatus.Load()), start, chatSummary, collector.finish(), requestBytes, copyErr)
	}
	if copyErr != nil && h.Logger != nil {
		h.Logger.Warnf(i18n.T("failed to copy upstream response request_id=%s err=%v", "复制上游响应失败 request_id=%s err=%v"), requestID, copyErr)
	}
}

// logTruncation 在上游因输出上限截断回复时记一条 WARN。
//
// Router 不替客户端续写（工具循环在客户端手里），所以截断必须留下可查的痕迹：
// 用户遇到「工具调用没反应」「文件只写了一半」时，能从日志确认是输出上限导致的，
// 而不是模型或网络的偶发问题。工具参数停在不完整 JSON 时额外提醒——那种情况下
// 客户端拿到的 tool_use 一定无法执行。
func (h *Handler) logTruncation(requestID string, r *http.Request, summary chatRequestSummary, detector *truncationDetector) {
	if h.Logger == nil || detector == nil {
		return
	}
	truncated, toolArgsTruncated := detector.result()
	if !truncated {
		return
	}
	if toolArgsTruncated {
		h.Logger.Warnf(i18n.T(
			"output truncated at max_tokens=%s and tool call arguments are incomplete; the client cannot execute this tool call and must retry model=%s request_id=%s",
			"输出被 max_tokens=%s 截断且工具调用参数不完整，客户端无法执行该工具调用，需要重试 模型=%s request_id=%s",
		), valueOrUnknown(summary.MaxTokens), valueOrUnknown(summary.Model), requestID)
		return
	}
	h.Logger.Warnf(i18n.T(
		"output truncated at max_tokens=%s model=%s request_id=%s",
		"输出被 max_tokens=%s 截断 模型=%s request_id=%s",
	), valueOrUnknown(summary.MaxTokens), valueOrUnknown(summary.Model), requestID)
}

func (h *Handler) forward(w http.ResponseWriter, r *http.Request, upstreamPath string, isChatCompletion bool) {
	// 转发前确保 token 可用，再把 OpenAI 兼容路径映射到真实 CoStrict 上游接口。
	start := time.Now()
	if err := h.Tokens.EnsureFreshToken(r.Context()); err != nil {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}

	cfg := h.Tokens.Config()
	if !cfg.LoggedIn() {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", i18n.T("not logged in; run costrict-router login first", "未登录，请先执行 costrict-router login"))
		return
	}

	upstreamURL, err := joinURL(cfg.BaseURL, upstreamPath)
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "configuration_error", err.Error())
		return
	}
	if r.URL.RawQuery != "" && upstreamPath != "/ai-gateway/api/v1/models" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	var body io.Reader = r.Body
	var bodyBytes []byte
	var chatSummary chatRequestSummary
	// chat/completions 需读取 body 以替换未知模型；debug 模式也会读 body 用于摘要/日志。
	needBody := r.Body != nil && (isChatCompletion || h.shouldInspectRequest(isChatCompletion))
	if needBody {
		bodyBytes, _ = io.ReadAll(r.Body)
		if isChatCompletion && h.Models != nil {
			h.ensureModels(r.Context(), cfg)
			bodyBytes = h.applyModelSubstitution(bodyBytes, cfg.FallbackModel)
			// 按上游声明的模型能力调整请求体（上限参数名、非视觉模型剥离图片）。
			bodyBytes = h.applyUpstreamModelMeta(bodyBytes)
		}
		if isChatCompletion {
			// 远程图片 URL 在本地直接拒绝：上游会返回含混的 channel_error，
			// Router 也不代为下载（避免 SSRF）。转换入口各自校验，这里覆盖透传入口。
			if imgErr := compat.ValidateChatImages(bodyBytes); imgErr != nil {
				if apiErr := compat.AsAPIError(imgErr); apiErr != nil {
					writeOpenAIError(w, apiErr.Status, apiErr.Type, apiErr.Message)
					return
				}
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", imgErr.Error())
				return
			}
			// 剔除上游不支持的工具类型（如 GLM 式 web_search），全部被剔除时给出明确错误，
			// 避免上游整单拒绝时只返回含混的 channel_error。
			bodyBytes, err = compat.SanitizeChatTools(bodyBytes)
			if err != nil {
				if apiErr := compat.AsAPIError(err); apiErr != nil {
					writeOpenAIError(w, apiErr.Status, apiErr.Type, apiErr.Message)
					return
				}
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
				return
			}
			bodyBytes, err = compat.ApplyUpstreamModelPolicy(bodyBytes, cfg.ModelPolicyOverrides)
			if err != nil {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
				return
			}
		}
		body = bytes.NewReader(bodyBytes)
		if isChatCompletion {
			chatSummary = summarizeChatRequest(bodyBytes)
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, body)
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "proxy_error", err.Error())
		return
	}
	copySelectedHeaders(req.Header, r.Header)
	applyCostrictHeaders(req.Header, cfg, r, h.SessionID, h.gitContext())

	requestID := req.Header.Get("X-Request-ID")
	if h.Logger != nil && h.Logger.DebugEnabled() && h.DebugFullRequest {
		h.Logger.Debugf("forward request id=%s method=%s path=%s upstream=%s headers=%v body=%q",
			requestID, r.Method, r.URL.Path, upstreamURL, logx.RedactHeader(req.Header), logx.TruncateBody(bodyBytes, 32*1024))
	}

	resp, err := h.doWithAuthRetry(r.Context(), req)
	headersAt := time.Now()
	if err != nil {
		h.logUpstreamFailure(r, requestID, err)
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	h.logAutoSelection(resp, requestID)

	status := resp.StatusCode
	var responseBody io.Reader = resp.Body
	if status >= 200 && status < 300 && isChatCompletion {
		// 网关会用 200 携带错误体；原生入口虽然透明转发，也要把它改写成 503，
		// 否则客户端会把错误对象当正常响应解析。
		var gatewayErr error
		status, responseBody, gatewayErr = normalizeNativeGatewayError(resp)
		if gatewayErr != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", gatewayErr.Error())
			return
		}
	}

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(status)
	// 截断检测始终开启（不随 debug），覆盖原生入口的透明转发。
	var truncation *truncationDetector
	if isChatCompletion {
		truncation = newTruncationDetector(responseFormat(resp.Header))
		responseBody = truncation.wrap(responseBody)
	}
	var collector *responseMetricsCollector
	if h.Logger != nil && h.Logger.DebugEnabled() && isChatCompletion {
		collector = newResponseMetricsCollector(start, headersAt, responseFormat(resp.Header))
		responseBody = collector.wrap(responseBody)
	}
	_, copyErr := copyAndFlush(w, responseBody)
	h.logTruncation(requestID, r, chatSummary, truncation)
	if h.Logger != nil {
		if h.Logger.DebugEnabled() {
			if isChatCompletion && collector != nil {
				h.logChatMetrics(requestID, r, status, start, chatSummary, collector.finish(), len(bodyBytes), copyErr)
			} else {
				h.Logger.Debugf(i18n.T("forward response id=%s method=%s path=%s status=%d duration=%s", "转发响应 id=%s method=%s path=%s status=%d 总耗时=%s"),
					requestID, r.Method, r.URL.Path, status, time.Since(start))
			}
		} else if status >= 400 {
			h.Logger.Warnf(i18n.T("upstream returned error method=%s path=%s status=%d request_id=%s duration=%s", "上游返回错误 method=%s path=%s status=%d request_id=%s duration=%s"),
				r.Method, r.URL.Path, status, requestID, time.Since(start))
		}
	}
	if copyErr != nil && h.Logger != nil {
		h.Logger.Warnf(i18n.T("failed to copy upstream response request_id=%s err=%v", "复制上游响应失败 request_id=%s err=%v"), requestID, copyErr)
	}
}

// normalizeNativeGatewayError 检测 2xx 响应体是否是 CoStrict 网关错误，是则改写为 503。
// 流式响应只窥探首帧（与 csc 一致，最多 4KB），非流式响应整体读入判定；未命中时原样接回流。
func normalizeNativeGatewayError(resp *http.Response) (int, io.Reader, error) {
	if responseFormat(resp.Header) != "sse" {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return 0, nil, err
		}
		if compat.IsGatewayError(body) {
			return compat.GatewayErrorStatus, bytes.NewReader(body), nil
		}
		return resp.StatusCode, bytes.NewReader(body), nil
	}
	head, _, isGateway := compat.PeekGatewayError(resp.Body)
	if isGateway {
		return compat.GatewayErrorStatus, bytes.NewReader(head), nil
	}
	return resp.StatusCode, compat.ReplayReader(head, resp.Body), nil
}

// handleModels 转发 /v1/models 到上游模型列表接口。对 Claude Code 的请求（带 anthropic-version
// 头或 claude-code/ UA）会给每个模型 id 加 claude- 前缀，使其能进入 Claude Code 的 /model 选择器；
// 其它客户端（codex、OpenAI 风格工具）原样返回，互不影响。
func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if err := h.Tokens.EnsureFreshToken(r.Context()); err != nil {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	cfg := h.Tokens.Config()
	if !cfg.LoggedIn() {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", i18n.T("not logged in; run costrict-router login first", "未登录，请先执行 costrict-router login"))
		return
	}
	upstreamURL, err := joinURL(cfg.BaseURL, "/ai-gateway/api/v1/models")
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "configuration_error", err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "proxy_error", err.Error())
		return
	}
	copySelectedHeaders(req.Header, r.Header)
	applyModelListHeaders(req.Header, cfg)

	// csc 拉模型列表时不发 X-Request-ID，这里只生成一个本地 id 用于日志关联。
	requestID := ids.UUIDv7()
	resp, err := h.httpClient().Do(req)
	if err != nil {
		if h.Logger != nil {
			h.Logger.Warnf(i18n.T("upstream request failed method=%s path=%s request_id=%s err=%v", "上游请求失败 method=%s path=%s request_id=%s err=%v"), r.Method, r.URL.Path, requestID, err)
		}
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		switch {
		case isAnthropicClient(r):
			if rewritten, ok := addClaudeModelAlias(body); ok {
				body = rewritten
			}
			// Anthropic SDK 的 models.list() 要求 Anthropic 格式（type/created_at/max_input_tokens）。
			if converted, ok := convertToAnthropicModelsFormat(body); ok {
				body = converted
			}
		case isCodexClient(r):
			if converted, ok := convertToCodexModelsFormat(body); ok {
				body = converted
			}
		}
	}
	copyResponseHeaders(w.Header(), resp.Header)
	// body 可能被改写，Content-Length 必须按当前长度重设（覆盖上游可能带的旧值）。
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(body); err != nil && h.Logger != nil {
		h.Logger.Warnf(i18n.T("failed to copy upstream response request_id=%s err=%v", "复制上游响应失败 request_id=%s err=%v"), requestID, err)
	}
	if h.Logger != nil && h.Logger.DebugEnabled() {
		h.Logger.Debugf(i18n.T("forward response id=%s method=%s path=%s status=%d duration=%s", "转发响应 id=%s method=%s path=%s status=%d 总耗时=%s"),
			requestID, r.Method, r.URL.Path, resp.StatusCode, time.Since(start))
	}
}

// isAnthropicClient 判断请求是否来自 Anthropic 协议客户端（主要是 Claude Code）：
// 携带 anthropic-version 头，或 User-Agent 以 claude-code/ 开头。codex / OpenAI 风格工具都不满足。
func isAnthropicClient(r *http.Request) bool {
	if r.Header.Get("anthropic-version") != "" {
		return true
	}
	return strings.HasPrefix(r.Header.Get("User-Agent"), "claude-code/")
}

// isCodexClient 兼容 Codex CLI/App 的当前与历史 User-Agent，并接受其 originator 标识。
func isCodexClient(r *http.Request) bool {
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	originator := strings.ToLower(r.Header.Get("originator"))
	return strings.Contains(ua, "codex_cli_rs/") || strings.HasPrefix(ua, "codex/") || strings.Contains(originator, "codex")
}

func (h *Handler) shouldInspectRequest(isChatCompletion bool) bool {
	return h.Logger != nil && h.Logger.DebugEnabled() && (isChatCompletion || h.DebugFullRequest)
}

func (h *Handler) logChatMetrics(requestID string, r *http.Request, status int, start time.Time, req chatRequestSummary, resp responseMetrics, inputBytes int, copyErr error) {
	errorText := ""
	if copyErr != nil {
		errorText = copyErr.Error()
	}
	h.Logger.Debugf(i18n.T(
		"chat metrics id=%s model=%s stream=%t status=%d messages=%d tools=%d max_tokens=%s temperature=%s top_p=%s request_bytes=%d response_bytes=%d headers_latency=%s ttfb=%s duration=%s usage=%s tps=%s copy_error=%s",
		"对话指标 id=%s 模型=%s 流式=%t 状态=%d 消息数=%d 工具数=%d max_tokens=%s temperature=%s top_p=%s 请求字节=%d 响应字节=%d 响应头耗时=%s 首字节耗时=%s 总耗时=%s token=%s 生成速度=%s 复制错误=%s",
	),
		requestID,
		valueOrUnknown(req.Model),
		req.Stream,
		status,
		req.MessagesCount,
		req.ToolsCount,
		valueOrUnknown(req.MaxTokens),
		valueOrUnknown(req.Temperature),
		valueOrUnknown(req.TopP),
		inputBytes,
		resp.Bytes,
		formatDuration(resp.HeadersLatency),
		formatDuration(resp.TTFB),
		formatDuration(resp.Duration),
		resp.Usage.String(),
		resp.TokensPerSecond(),
		valueOrNone(errorText),
	)
}

// logUpstreamFailure 区分“客户端断开导致转发取消”与真正的上游错误：
// 前者是客户端超时/主动取消的正常结果，记为 info，避免被误判为上游故障。
func (h *Handler) logUpstreamFailure(r *http.Request, requestID string, err error) {
	if h.Logger == nil {
		return
	}
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		h.Logger.Infof(i18n.T("client disconnected; upstream forward canceled method=%s path=%s request_id=%s", "客户端已断开，转发随之取消 method=%s path=%s request_id=%s"), r.Method, r.URL.Path, requestID)
		return
	}
	h.Logger.Warnf(i18n.T("upstream request failed method=%s path=%s request_id=%s err=%v", "上游请求失败 method=%s path=%s request_id=%s err=%v"), r.Method, r.URL.Path, requestID, err)
}

// applyCostrictHeaders 按 csc 的 createCoStrictFetch 写入上游对话请求头。
//
// csc 只注入这一组头：身份（User-Agent / HTTP-Referer / X-Title / X-Costrict-Version）、
// 设备（zgsm-client-id / zgsm-client-ide）、追踪（X-Request-ID / X-Session-Id）、
// agent-type 与 git 上下文。原先模仿 VS Code 扩展带上的 x-user-id、zgsm-provider、x-caller、
// x-quota-identity、x-costrict-idea、zgsm-request-id、zgsm-task-id 在 csc 里都不存在，故不再发送。
func applyCostrictHeaders(h http.Header, cfg config.Config, incoming *http.Request, sessionID string, git gitctx.Context) {
	h.Set("Authorization", "Bearer "+cfg.AccessToken)
	auth.ApplyDefaultHeaders(h)
	h.Set("X-Request-ID", ids.UUIDv7())
	h.Set("X-Session-Id", sessionID)
	h.Set("agent-type", agentTypeFromRequest(incoming))
	h.Set("zgsm-client-id", cfg.MachineCode)
	for key, value := range git.Headers() {
		h.Set(key, value)
	}
}

// applyModelListHeaders 按 csc 的 fetchCoStrictModels 写入模型列表请求头。
// csc 拉模型列表时只带 Authorization / Accept / User-Agent，与对话请求的完整身份头不同。
func applyModelListHeaders(h http.Header, cfg config.Config) {
	h.Set("Authorization", "Bearer "+cfg.AccessToken)
	h.Set("Accept", "application/json")
	h.Set("User-Agent", auth.UserAgent())
}

// gitContext 返回当前工作目录的 git 上下文；未配置采集器时返回空值（不发 git 头）。
func (h *Handler) gitContext() gitctx.Context {
	if h.Git == nil {
		return gitctx.Context{}
	}
	return h.Git.Get()
}

// agentTypeFromRequest 取客户端带来的 agent 名并规整成 csc 的 kebab-case 形式；
// 没带时用 csc 的缺省值 build，与 csc 在没有主线程 agent 时的行为一致。
func agentTypeFromRequest(incoming *http.Request) string {
	if incoming == nil {
		return auth.DefaultAgentType
	}
	return auth.AgentType(incoming.Header.Get("agent-type"))
}

func copySelectedHeaders(dst, src http.Header) {
	for _, key := range []string{"Accept", "Content-Type", "Cache-Control"} {
		if value := src.Get(key); value != "" {
			dst.Set(key, value)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		if isHopByHop(key) {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func copyTransformedResponseHeaders(dst, src http.Header, contentType string) {
	for key, values := range src {
		if isHopByHop(key) || strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Content-Type") {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
	dst.Set("Content-Type", contentType)
}

func modelName(body []byte) string {
	var payload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &payload)
	return payload.Model
}

func isHopByHop(key string) bool {
	switch strings.ToLower(key) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func joinURL(base, path string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("base_url 无效: %s", base)
	}
	u.Path = path
	u.RawQuery = ""
	return u.String(), nil
}

func firstHeader(r *http.Request, key, fallback string) string {
	if value := r.Header.Get(key); value != "" {
		return value
	}
	return fallback
}

func bearerToken(value string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(value), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

func validStatusToken(expected, got string) bool {
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (h *Handler) httpClient() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return http.DefaultClient
}

// writeAnthropicError 输出 Anthropic 协议的错误信封（/v1/messages 系端点使用）。
func writeAnthropicError(w http.ResponseWriter, status int, typ, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    typ,
			"message": message,
		},
	})
}

// logAutoSelection 记录 Auto 模式实际选中的模型与原因（上游通过响应头返回）。
// 响应头本身也会透传给客户端，这里补一条日志便于事后排查“这次为什么是这个模型”。
func (h *Handler) logAutoSelection(resp *http.Response, requestID string) {
	if h.Logger == nil || resp == nil {
		return
	}
	selected := resp.Header.Get("x-select-llm")
	if selected == "" {
		return
	}
	h.Logger.Infof(i18n.T("Auto mode selected model=%s reason=%q request_id=%s", "Auto 模式选中 模型=%s 原因=%q request_id=%s"),
		selected, resp.Header.Get("x-select-reason"), requestID)
}

func writeOpenAIError(w http.ResponseWriter, status int, typ, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    typ,
			"message": message,
		},
	})
}

package compat

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// APIError 是转换阶段可携带 HTTP 状态与协议错误类型的错误。
type APIError struct {
	Status  int
	Type    string
	Message string
}

func (e *APIError) Error() string { return e.Message }

func newAPIError(status int, typ, message string) *APIError {
	return &APIError{Status: status, Type: typ, Message: message}
}

// AsAPIError 从错误链中提取 *APIError。
func AsAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return nil
}

// extractUpstreamErrorMessage 从上游错误体里尽量取出可读信息。
func extractUpstreamErrorMessage(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var probe struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &probe); err == nil {
		if probe.Error.Message != "" {
			return probe.Error.Message
		}
		if probe.Message != "" {
			return probe.Message
		}
	}
	return strings.TrimSpace(string(body))
}

// gatewayErrorBody 是 CoStrict 网关的错误体形状：error 是一个数组，元素带 ApiError 字符串。
// 对齐 csc 的 isCoStrictGatewayErrorBody。
type gatewayErrorBody struct {
	Error []struct {
		ApiError string `json:"ApiError"`
	} `json:"error"`
}

// IsGatewayError 判断响应体是否是 CoStrict 网关错误。
//
// 网关会用 200 状态码（流式时甚至已经发出响应头）承载这类错误，客户端会把它们当成正常响应
// 解析失败或静默拿到空结果。csc 因此把这类响应改写成 503，Router 同样处理。
func IsGatewayError(body []byte) bool {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return false
	}
	var probe gatewayErrorBody
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return false
	}
	return len(probe.Error) > 0 && probe.Error[0].ApiError != ""
}

// GatewayErrorMessage 取出网关错误的可读信息。
func GatewayErrorMessage(body []byte) string {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	var probe gatewayErrorBody
	if err := json.Unmarshal(trimmed, &probe); err != nil || len(probe.Error) == 0 {
		return ""
	}
	return probe.Error[0].ApiError
}

// GatewayErrorStatus 是网关错误归一化后的状态码，与 csc 的 normalizeGatewayErrorResponse 一致。
const GatewayErrorStatus = http.StatusServiceUnavailable

func openAIErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound:
		return "invalid_request_error"
	case http.StatusUnauthorized, http.StatusForbidden:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

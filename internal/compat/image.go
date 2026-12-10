package compat

import (
	"encoding/json"
	"net/http"
	"strings"
)

// CoStrict 的视觉通道明确拒绝远程图片 URL。Router 不代为下载——那会引入 SSRF 与内网
// 资源探测风险——而是在本地直接返回 400。
//
// 转换入口（Messages / Responses）在各自的消息解析里逐个校验；原生 /chat/completions
// 是透传入口，请求体不会被重新解析，因此由 ValidateChatImages 统一扫一遍。

// validateUpstreamImageURL 限制图片为 data URL。
func validateUpstreamImageURL(url string) (string, error) {
	if url == "" {
		return "", nil
	}
	if strings.HasPrefix(strings.ToLower(url), "data:") {
		return url, nil
	}
	return "", newAPIError(http.StatusBadRequest, "invalid_request_error", "CoStrict 上游仅支持 base64/data URL 图片，不支持远程图片 URL")
}

// ValidateChatImages 检查 Chat Completions 请求体里是否带远程图片 URL，有则返回 400。
//
// 只看 messages 里的 image_url 分片；请求体无法解析时放行，交给上游报错。
func ValidateChatImages(chatBody []byte) error {
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(chatBody, &payload); err != nil {
		return nil
	}
	for _, message := range payload.Messages {
		if len(message.Content) == 0 {
			continue
		}
		var parts []struct {
			Type     string `json:"type"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		if err := json.Unmarshal(message.Content, &parts); err != nil {
			// content 是普通字符串，没有图片分片。
			continue
		}
		for _, part := range parts {
			if part.ImageURL == nil {
				continue
			}
			if _, err := validateUpstreamImageURL(part.ImageURL.URL); err != nil {
				return err
			}
		}
	}
	return nil
}

package compat

import (
	"bytes"
	"encoding/json"
)

// 本文件实现 csc 对"模型不支持图片输入"的处理：
// csc 的 stripImagesFromMessages 会把 image 块替换成一段固定提示文本，让请求继续发出去，
// 而不是让上游整单拒绝。Router 之前不做这件事，非视觉模型收到图片时会直接拿到上游报错。

// strippedImageNotice 是替换图片块时写入的文本，逐字对齐 csc 的 stripImageBlocks。
const strippedImageNotice = "[An image was removed because the current model does not " +
	"support image input. Do NOT attempt to describe or analyze " +
	"this image. Proceed with the user's text instructions.]"

// StripChatImages 把 Chat Completions 请求体里的图片分片替换成提示文本。
//
// 返回 (改写后的请求体, 是否发生了替换)。请求体无法解析或不含图片时原样返回，
// 保证未知的扩展字段不被破坏。
func StripChatImages(body []byte) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body, false
	}
	raw, ok := fields["messages"]
	if !ok {
		return body, false
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return body, false
	}

	changed := false
	for i, message := range messages {
		updated, hit := stripMessageImages(message)
		if hit {
			messages[i] = updated
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	encoded, err := json.Marshal(messages)
	if err != nil {
		return body, false
	}
	fields["messages"] = encoded
	out, err := jsonMarshal(fields)
	if err != nil {
		return body, false
	}
	return out, true
}

// stripMessageImages 处理单条消息：content 是分片数组时逐片替换图片。
func stripMessageImages(message json.RawMessage) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(message, &fields); err != nil {
		return message, false
	}
	raw, ok := fields["content"]
	if !ok {
		return message, false
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		// content 是普通字符串，没有图片分片。
		return message, false
	}
	updated, changed := stripContentParts(parts)
	if !changed {
		return message, false
	}
	encoded, err := json.Marshal(updated)
	if err != nil {
		return message, false
	}
	fields["content"] = encoded
	out, err := jsonMarshal(fields)
	if err != nil {
		return message, false
	}
	return out, true
}

// stripContentParts 把分片数组里的图片分片换成提示文本分片。
func stripContentParts(parts []json.RawMessage) ([]json.RawMessage, bool) {
	changed := false
	out := make([]json.RawMessage, 0, len(parts))
	for _, part := range parts {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(part, &probe); err != nil {
			out = append(out, part)
			continue
		}
		if isImagePartType(probe.Type) {
			out = append(out, mustJSON(map[string]any{"type": "text", "text": strippedImageNotice}))
			changed = true
			continue
		}
		out = append(out, part)
	}
	return out, changed
}

// isImagePartType 覆盖 Chat Completions 的图片分片类型。
func isImagePartType(partType string) bool {
	switch partType {
	case "image_url", "image", "input_image":
		return true
	default:
		return false
	}
}

// ContainsChatImages 判断请求体里是否带图片分片。
func ContainsChatImages(body []byte) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return false
	}
	raw, ok := fields["messages"]
	if !ok {
		return false
	}
	return bytes.Contains(raw, []byte(`"image_url"`)) || bytes.Contains(raw, []byte(`"image"`)) ||
		bytes.Contains(raw, []byte(`"input_image"`))
}

// RewriteMaxTokensKey 按上游声明的参数名改写最大输出 token 参数。
//
// 有的模型只认 max_completion_tokens，名字写错会被上游静默忽略、请求照常返回但不受限。
// csc 从 /models 读 maxTokensKey 决定参数名；为空时保持客户端原本的写法。
// 改写只换参数名，值原样保留；客户端没带任何上限参数时不补，避免改变上游的默认行为。
func RewriteMaxTokensKey(body []byte, key string) ([]byte, bool) {
	if key == "" || key == "max_tokens" {
		return body, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body, false
	}
	raw, ok := fields["max_tokens"]
	if !ok {
		// 客户端用了别的名字（如 max_completion_tokens）或没带：没有需要改写的东西。
		return body, false
	}
	if _, exists := fields[key]; exists {
		// 目标参数已存在，保留客户端显式给的值，不覆盖。
		delete(fields, "max_tokens")
	} else {
		fields[key] = raw
		delete(fields, "max_tokens")
	}
	out, err := jsonMarshal(fields)
	if err != nil {
		return body, false
	}
	return out, true
}

// maxTokensFieldName 返回请求体里实际使用的上限参数名，供日志与测试断言。
func maxTokensFieldName(body []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if _, ok := fields[key]; ok {
			return key
		}
	}
	return ""
}

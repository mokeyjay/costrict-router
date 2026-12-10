package compat

import (
	"testing"

	"costrict-router/internal/testutil"
)

func TestValidateChatImages(t *testing.T) {
	remote := `{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"x"},
		{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`
	if err := ValidateChatImages([]byte(remote)); err == nil {
		t.Fatal("远程图片 URL 应被拒绝")
	} else if apiErr := AsAPIError(err); apiErr == nil || apiErr.Status != 400 {
		t.Fatalf("应返回 400 APIError，实际 %v", err)
	}

	dataURL := `{"model":"m","messages":[{"role":"user","content":[
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	if err := ValidateChatImages([]byte(dataURL)); err != nil {
		t.Fatalf("data URL 应放行: %v", err)
	}

	// content 是普通字符串、body 无法解析、无 messages 时都放行，交给上游判断。
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"m"}`,
		`not json`,
		``,
	} {
		if err := ValidateChatImages([]byte(body)); err != nil {
			t.Errorf("应放行 %q: %v", body, err)
		}
	}
}

// 用合法 PNG 确认本地校验放行 data URL；测试图由 testutil 生成，避免手写损坏的 base64。
func TestValidateChatImagesAcceptsGeneratedPNG(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"` + testutil.ValidPNGDataURL(1) + `"}}]}]}`
	if err := ValidateChatImages([]byte(body)); err != nil {
		t.Fatalf("合法的 data URL 应放行: %v", err)
	}
}

package compat

import (
	"io"
	"strings"
	"testing"
)

func TestIsGatewayError(t *testing.T) {
	cases := map[string]bool{
		`{"error":[{"ApiError":"channel_error"}]}`: true,
		`  {"error":[{"ApiError":"x"}]}`:           true,
		`{"error":[]}`:                             false,
		`{"error":[{"message":"x"}]}`:              false,
		`{"error":{"message":"x"}}`:                false,
		`{"choices":[]}`:                           false,
		`not json`:                                 false,
		``:                                         false,
	}
	for body, want := range cases {
		if got := IsGatewayError([]byte(body)); got != want {
			t.Errorf("IsGatewayError(%q) = %v, want %v", body, got, want)
		}
	}
}

func TestPeekGatewayErrorDetectsFirstFrame(t *testing.T) {
	stream := "data: {\"error\":[{\"ApiError\":\"upstream down\"}]}\n\ndata: [DONE]\n\n"
	consumed, message, isGateway := PeekGatewayError(strings.NewReader(stream))
	if !isGateway || message != "upstream down" {
		t.Fatalf("isGateway = %v message = %q", isGateway, message)
	}
	if len(consumed) == 0 {
		t.Fatal("consumed 不应为空")
	}
}

func TestPeekGatewayErrorDoesNotConsumeWholeStream(t *testing.T) {
	// 窥探必须把已读字节全部交还，否则后续事件会丢。
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n" +
		"data: [DONE]\n\n"
	// 用同一个 reader 验证不变量：consumed + 源里剩下的字节 == 原始流。
	// 一次 Read 可能多读后续事件，所以 consumed 允许超过首帧，但必须能完整接回。
	source := strings.NewReader(stream)
	consumed, _, isGateway := PeekGatewayError(source)
	if isGateway {
		t.Fatal("普通增量不应被判为网关错误")
	}
	got, err := io.ReadAll(ReplayReader(consumed, source))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != stream {
		t.Fatalf("接回后与原流不一致:\n%q\nwant\n%q", got, stream)
	}
}

func TestPeekGatewayErrorIgnoresLaterGatewayFrame(t *testing.T) {
	// 只看首帧：网关错误出现在中途时不改写，交给客户端正常消费。
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"error\":[{\"ApiError\":\"late\"}]}\n\n"
	_, _, isGateway := PeekGatewayError(strings.NewReader(stream))
	if isGateway {
		t.Fatal("非首帧的网关错误不应被判定")
	}
}

package compat

import (
	"encoding/json"
	"testing"
)

func TestApplyUpstreamModelPolicy(t *testing.T) {
	tests := []struct {
		name               string
		body               string
		wantChoice         any
		wantResponseFormat bool
		wantTemperature    bool
	}{
		{
			name:               "DeepSeek 强制工具降级并移除结构约束",
			body:               `{"model":"Tencent-deepseek-v4-pro","messages":[],"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required","response_format":{"type":"json_object"}}`,
			wantChoice:         "auto",
			wantResponseFormat: false,
		},
		{
			name:               "Kimi 流式强制工具降级并移除非法温度",
			body:               `{"model":"Tencent-kimi-k2.6","messages":[],"stream":true,"temperature":0,"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required","response_format":{"type":"json_object"}}`,
			wantChoice:         "auto",
			wantResponseFormat: false,
			wantTemperature:    false,
		},
		{
			name:               "MiniMax 保留工具与结构约束",
			body:               `{"model":"Tencent-minimax-m2.7","messages":[],"temperature":0,"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required","response_format":{"type":"json_object"}}`,
			wantChoice:         "required",
			wantResponseFormat: true,
			wantTemperature:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, err := ApplyUpstreamModelPolicy([]byte(test.body), nil)
			if err != nil {
				t.Fatal(err)
			}
			var request map[string]any
			if err := json.Unmarshal(out, &request); err != nil {
				t.Fatal(err)
			}
			if request["tool_choice"] != test.wantChoice {
				t.Fatalf("tool_choice = %v", request["tool_choice"])
			}
			_, hasFormat := request["response_format"]
			if hasFormat != test.wantResponseFormat {
				t.Fatalf("response_format exists = %t: %s", hasFormat, out)
			}
			_, hasTemperature := request["temperature"]
			if hasTemperature != test.wantTemperature {
				t.Fatalf("temperature exists = %t: %s", hasTemperature, out)
			}
		})
	}
}

func TestChatParallelToolCallsDefaultAndExplicit(t *testing.T) {
	if !ChatParallelToolCalls([]byte(`{"model":"m"}`)) {
		t.Fatal("未设置时应使用默认值 true")
	}
	if ChatParallelToolCalls([]byte(`{"parallel_tool_calls":false}`)) {
		t.Fatal("显式 false 应被保留")
	}
}

func TestApplyUpstreamModelPolicyPreservesUnknownChatFields(t *testing.T) {
	body := []byte(`{"model":"Tencent-deepseek-v4-pro","messages":[],"tool_choice":"required","seed":42,"frequency_penalty":0.5,"vendor_extension":{"x":1}}`)
	out, err := ApplyUpstreamModelPolicy(body, nil)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"seed", "frequency_penalty", "vendor_extension"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("字段 %s 被错误丢弃: %s", name, out)
		}
	}
}

// 回归：model_policy_overrides 按模型关闭默认降级（不区分大小写匹配），上游修复后无需等发版。
func TestApplyUpstreamModelPolicyOverrides(t *testing.T) {
	body := []byte(`{"model":"Tencent-kimi-k2.6","messages":[],"stream":true,"temperature":0,"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required","response_format":{"type":"json_object"}}`)
	overrides := map[string]ModelPolicyOverride{
		"tencent-KIMI-k2.6": {KeepToolChoice: true, KeepResponseFormat: true, KeepTemperature: true},
	}
	out, err := ApplyUpstreamModelPolicy(body, overrides)
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(out, &request); err != nil {
		t.Fatal(err)
	}
	if request["tool_choice"] != "required" {
		t.Fatalf("tool_choice = %v", request["tool_choice"])
	}
	if _, ok := request["response_format"]; !ok {
		t.Fatalf("response_format 被移除: %s", out)
	}
	if _, ok := request["temperature"]; !ok {
		t.Fatalf("temperature 被移除: %s", out)
	}
	// 覆盖只对命中的模型生效
	other := []byte(`{"model":"Tencent-deepseek-v4-pro","messages":[],"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"required"}`)
	out, err = ApplyUpstreamModelPolicy(other, overrides)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &request); err != nil {
		t.Fatal(err)
	}
	if request["tool_choice"] != "auto" {
		t.Fatalf("未命中的模型不应受覆盖影响: %v", request["tool_choice"])
	}
}

func TestApplyUpstreamModelPolicyDisableThinking(t *testing.T) {
	overrides := map[string]ModelPolicyOverride{
		"tencent-kimi-k2.6": {DisableThinking: true},
	}

	tests := []struct {
		name      string
		body      string
		overrides map[string]ModelPolicyOverride
		want      any
	}{
		{
			name:      "配置 disable_thinking 后注入关闭字段",
			body:      `{"model":"Tencent-kimi-k2.6","messages":[]}`,
			overrides: overrides,
			want:      map[string]any{"type": "disabled"},
		},
		{
			name:      "未配置时不注入",
			body:      `{"model":"Tencent-kimi-k2.6","messages":[]}`,
			overrides: nil,
			want:      nil,
		},
		{
			name:      "覆盖请求里已有的 thinking 字段",
			body:      `{"model":"Tencent-kimi-k2.6","messages":[],"thinking":{"type":"enabled","budget_tokens":2048}}`,
			overrides: overrides,
			want:      map[string]any{"type": "disabled"},
		},
		{
			name:      "未命中的模型不受影响",
			body:      `{"model":"Baidu-glm-5.3","messages":[]}`,
			overrides: overrides,
			want:      nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, err := ApplyUpstreamModelPolicy([]byte(test.body), test.overrides)
			if err != nil {
				t.Fatal(err)
			}
			var request map[string]any
			if err := json.Unmarshal(out, &request); err != nil {
				t.Fatal(err)
			}
			got := request["thinking"]
			if test.want == nil {
				if got != nil {
					t.Fatalf("thinking 应不存在: %v", got)
				}
				return
			}
			wantJSON, _ := json.Marshal(test.want)
			gotJSON, _ := json.Marshal(got)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("thinking = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

// thinking 默认行为对齐 csc 的 isOpenAIThinkingEnabled：deepseek 注入三件套。
func TestApplyUpstreamModelPolicyThinkingTriple(t *testing.T) {
	out, err := ApplyUpstreamModelPolicy([]byte(`{"model":"Tencent-deepseek-v4-pro","messages":[]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(out, &request); err != nil {
		t.Fatal(err)
	}
	thinking, _ := request["thinking"].(map[string]any)
	if thinking["type"] != "enabled" {
		t.Fatalf("thinking = %v, want type=enabled", request["thinking"])
	}
	if request["enable_thinking"] != true {
		t.Fatalf("enable_thinking = %v", request["enable_thinking"])
	}
	kwargs, _ := request["chat_template_kwargs"].(map[string]any)
	if kwargs["thinking"] != true {
		t.Fatalf("chat_template_kwargs = %v", request["chat_template_kwargs"])
	}
}

// 非 deepseek 模型不注入。
func TestApplyUpstreamModelPolicyNoThinkingForOtherModels(t *testing.T) {
	for _, model := range []string{"Tencent-kimi-k2.6", "Baidu-glm-5.1", "Auto"} {
		out, err := ApplyUpstreamModelPolicy([]byte(`{"model":"`+model+`","messages":[]}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		var request map[string]any
		if err := json.Unmarshal(out, &request); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"thinking", "enable_thinking", "chat_template_kwargs"} {
			if _, ok := request[key]; ok {
				t.Fatalf("模型 %s 不应注入 %s: %s", model, key, out)
			}
		}
	}
}

// 客户端显式带 thinking 时不覆盖：Router 是代理，客户端意图优先。
func TestApplyUpstreamModelPolicyRespectsClientThinking(t *testing.T) {
	cases := map[string]string{
		"thinking":             `{"model":"Tencent-deepseek-v4-pro","messages":[],"thinking":{"type":"disabled"}}`,
		"enable_thinking":      `{"model":"Tencent-deepseek-v4-pro","messages":[],"enable_thinking":false}`,
		"chat_template_kwargs": `{"model":"Tencent-deepseek-v4-pro","messages":[],"chat_template_kwargs":{"thinking":false}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := ApplyUpstreamModelPolicy([]byte(body), nil)
			if err != nil {
				t.Fatal(err)
			}
			var request map[string]any
			if err := json.Unmarshal(out, &request); err != nil {
				t.Fatal(err)
			}
			if thinking, ok := request["thinking"].(map[string]any); ok && thinking["type"] == "enabled" {
				t.Fatalf("客户端已指定 %s 时不应注入 enabled: %s", name, out)
			}
			if request["enable_thinking"] == true {
				t.Fatalf("客户端已指定 %s 时不应注入 enable_thinking=true: %s", name, out)
			}
		})
	}
}

// disable_thinking 必须清掉三件套的其余两项，否则自相矛盾。
func TestApplyUpstreamModelPolicyDisableThinkingClearsTriple(t *testing.T) {
	overrides := map[string]ModelPolicyOverride{
		"tencent-deepseek-v4-pro": {DisableThinking: true},
	}
	out, err := ApplyUpstreamModelPolicy(
		[]byte(`{"model":"Tencent-deepseek-v4-pro","messages":[],"enable_thinking":true,"chat_template_kwargs":{"thinking":true}}`),
		overrides)
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(out, &request); err != nil {
		t.Fatal(err)
	}
	thinking, _ := request["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("thinking = %v, want disabled", request["thinking"])
	}
	if _, ok := request["enable_thinking"]; ok {
		t.Fatalf("enable_thinking 应被清除: %s", out)
	}
	if _, ok := request["chat_template_kwargs"]; ok {
		t.Fatalf("chat_template_kwargs 应被清除: %s", out)
	}
}

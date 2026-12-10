package compat

import (
	"encoding/json"
	"strings"
)

// ModelPolicyOverride 允许用户按模型关闭 Router 的某项默认兼容降级，或强制关闭上游内置思考。
// 上游修复限制的速度快于本工具的发版节奏，用户复查确认后改配置即可生效，无需等新版本。
type ModelPolicyOverride struct {
	// KeepToolChoice 为 true 时不再把 tool_choice=required/指定函数降级为 auto。
	KeepToolChoice bool `json:"keep_tool_choice,omitempty"`
	// KeepResponseFormat 为 true 时不再在带工具时移除 response_format。
	KeepResponseFormat bool `json:"keep_response_format,omitempty"`
	// KeepTemperature 为 true 时不再在结构化输出时省略显式温度。
	KeepTemperature bool `json:"keep_temperature,omitempty"`
	// DisableThinking 为 true 时强制注入 thinking.type=disabled，关闭该模型的内置思考。
	// 并非所有模型都支持：2026-10-22 实测 Tencent-glm-5.1 会直接 400，Baidu-glm-5.3
	// 会把思考混进正文；各模型结论见 docs/configuration.md。未配置时 thinking 字段原样透传。
	DisableThinking bool `json:"disable_thinking,omitempty"`
}

// ApplyUpstreamModelPolicy 在模型兜底替换完成后应用 CoStrict 当前各模型的兼容策略。
// 这些差异来自真实上游验证，需与项目根目录 AGENTS.md 的复查清单保持同步。
// overrides 按模型名（不区分大小写）覆盖默认策略，键来自配置文件 model_policy_overrides。
func ApplyUpstreamModelPolicy(chatBody []byte, overrides map[string]ModelPolicyOverride) ([]byte, error) {
	// 使用 RawMessage map 只改必要字段，保持原生 /chat/completions 的未知扩展参数透明透传。
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(chatBody, &fields); err != nil {
		return nil, err
	}
	var requestedModel string
	_ = json.Unmarshal(fields["model"], &requestedModel)
	var tools []json.RawMessage
	_ = json.Unmarshal(fields["tools"], &tools)
	var stream bool
	_ = json.Unmarshal(fields["stream"], &stream)

	model := strings.ToLower(requestedModel)
	hasTools := len(tools) > 0
	responseFormat, hasResponseFormat := fields["response_format"]
	hasResponseFormat = hasResponseFormat && len(responseFormat) > 0 && string(responseFormat) != "null"
	ov := lookupPolicyOverride(overrides, requestedModel)

	switch {
	case strings.Contains(model, "deepseek"):
		// DeepSeek thinking 模式拒绝 required 和指定函数对象。
		if !ov.KeepToolChoice {
			forceCompatibleAutoToolChoice(fields)
		}
		if hasTools && !ov.KeepResponseFormat {
			delete(fields, "response_format")
		}
	case strings.Contains(model, "kimi"):
		// Kimi 非流式可接受 required，但流式 thinking 模式会拒绝；指定函数同样降级。
		if stream && !ov.KeepToolChoice {
			forceCompatibleAutoToolChoice(fields)
		}
		if hasTools && !ov.KeepResponseFormat {
			delete(fields, "response_format")
		}
		// Kimi 的结构化输出通道只接受固定温度；省略后交给上游使用合法默认值。
		if hasResponseFormat && !ov.KeepTemperature {
			var temperature float64
			if raw, ok := fields["temperature"]; ok && json.Unmarshal(raw, &temperature) == nil && temperature != 1 {
				delete(fields, "temperature")
			}
		}
	case model == "auto":
		// Auto 可能路由到 Kimi/DeepSeek，优先保证工具链不会被上游直接拒绝。
		if !ov.KeepToolChoice {
			forceCompatibleAutoToolChoice(fields)
		}
		if hasTools && !ov.KeepResponseFormat {
			delete(fields, "response_format")
		}
		if hasResponseFormat && !ov.KeepTemperature {
			delete(fields, "temperature")
		}
	}

	// 思考开关与上面的兼容降级正交：任何模型都可能被配置，因此在模型分支之外统一处理。
	//
	// 默认行为对齐 csc 的 isOpenAIThinkingEnabled：模型名含 deepseek 时注入 csc 的三件套
	// （thinking / enable_thinking / chat_template_kwargs），让上游与 csc 直连时行为一致。
	// 客户端显式带了 thinking 时不覆盖——Router 是代理，客户端的意图优先于 csc 的默认值。
	//
	// 配置了 disable_thinking 时改为注入 disabled 并清掉三件套的其余两项：只把 thinking
	// 改成 disabled 而留着 enable_thinking=true 会自相矛盾，上游可能直接拒绝。
	switch {
	case ov.DisableThinking:
		fields["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		delete(fields, "enable_thinking")
		delete(fields, "chat_template_kwargs")
	case !clientSpecifiedThinking(fields) && isThinkingEnabledModel(requestedModel):
		fields["thinking"] = json.RawMessage(`{"type":"enabled"}`)
		fields["enable_thinking"] = json.RawMessage(`true`)
		fields["chat_template_kwargs"] = json.RawMessage(`{"thinking":true}`)
	}

	return jsonMarshal(fields)
}

// clientSpecifiedThinking 判断客户端是否显式带了思考相关字段。
// 任一字段存在即视为客户端已表达意图，Router 不再注入默认值。
func clientSpecifiedThinking(fields map[string]json.RawMessage) bool {
	for _, key := range []string{"thinking", "enable_thinking", "chat_template_kwargs"} {
		if raw, ok := fields[key]; ok && len(raw) > 0 && string(raw) != "null" {
			return true
		}
	}
	return false
}

// isThinkingEnabledModel 对齐 csc 的 isOpenAIThinkingEnabled：模型名含 deepseek 即视为开启思考。
func isThinkingEnabledModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "deepseek")
}

// lookupPolicyOverride 按模型名不区分大小写地查找用户覆盖。
func lookupPolicyOverride(overrides map[string]ModelPolicyOverride, model string) ModelPolicyOverride {
	for name, ov := range overrides {
		if strings.EqualFold(name, model) {
			return ov
		}
	}
	return ModelPolicyOverride{}
}

// ChatParallelToolCalls 返回请求最终允许的并行工具设置；未显式设置时按 OpenAI 默认值 true。
func ChatParallelToolCalls(chatBody []byte) bool {
	var req struct {
		ParallelToolCalls *bool `json:"parallel_tool_calls"`
	}
	if err := json.Unmarshal(chatBody, &req); err != nil || req.ParallelToolCalls == nil {
		return true
	}
	return *req.ParallelToolCalls
}

func forceCompatibleAutoToolChoice(fields map[string]json.RawMessage) {
	raw, ok := fields["tool_choice"]
	if !ok {
		return
	}
	var choice string
	if err := json.Unmarshal(raw, &choice); err == nil {
		if choice == "required" {
			fields["tool_choice"] = json.RawMessage(`"auto"`)
		}
		return
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err == nil && len(object) > 0 {
		fields["tool_choice"] = json.RawMessage(`"auto"`)
	}
}

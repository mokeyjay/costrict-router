package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestModelResolverResolve(t *testing.T) {
	m := NewModelResolver()
	// 缓存为空：fail-safe，不替换。
	if got, changed := m.Resolve("gpt-5.4", ""); got != "gpt-5.4" || changed {
		t.Fatalf("空缓存应原样透传，got=%q changed=%v", got, changed)
	}
	m.update(idsFrom("Auto", "Tencent-glm-5.1", "Tencent-kimi-k2.6"))
	// 已知模型原样返回。
	if got, changed := m.Resolve("Tencent-kimi-k2.6", ""); got != "Tencent-kimi-k2.6" || changed {
		t.Fatalf("已知模型不应替换，got=%q changed=%v", got, changed)
	}
	// 未知模型且无配置兜底：替换为第一个可用模型。
	if got, changed := m.Resolve("gpt-5.4", ""); got != "Auto" || !changed {
		t.Fatalf("未知模型应替换为首项 Auto，got=%q changed=%v", got, changed)
	}
	// 空模型名不替换。
	if got, changed := m.Resolve("", ""); got != "" || changed {
		t.Fatalf("空模型名不应替换，got=%q changed=%v", got, changed)
	}
}

func TestModelResolverPreferredFallback(t *testing.T) {
	m := NewModelResolver()
	m.update(idsFrom("Auto", "Tencent-glm-5.1", "Tencent-kimi-k2.6"))
	// 配置的兜底模型在可用列表里：未知模型替换为它（而非第一个）。
	if got, changed := m.Resolve("gpt-5.4", "Tencent-glm-5.1"); got != "Tencent-glm-5.1" || !changed {
		t.Fatalf("应替换为配置的兜底模型 Tencent-glm-5.1，got=%q changed=%v", got, changed)
	}
	// 配置的兜底模型不在列表里：退回第一个可用模型，避免替换成无效模型。
	if got, changed := m.Resolve("gpt-5.4", "no-such-model"); got != "Auto" || !changed {
		t.Fatalf("无效兜底应退回首项 Auto，got=%q changed=%v", got, changed)
	}
	// 已知模型即使配了兜底也不替换。
	if got, changed := m.Resolve("Tencent-kimi-k2.6", "Tencent-glm-5.1"); got != "Tencent-kimi-k2.6" || changed {
		t.Fatalf("已知模型不应替换，got=%q changed=%v", got, changed)
	}
}

func TestApplyModelSubstitutionPreservesContent(t *testing.T) {
	h := &Handler{Models: NewModelResolver()}
	h.Models.update(idsFrom("Auto", "Tencent-glm-5.1"))

	// 含 < > & 的内容必须原样保留（不被 HTML 转义），且仅 model 字段被替换。
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"a < b && c > d"}],"stream":true}`)
	out := h.applyModelSubstitution(body, "")

	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("替换后不是合法 JSON: %v\n%s", err, out)
	}
	var model string
	_ = json.Unmarshal(got["model"], &model)
	if model != "Auto" {
		t.Fatalf("model 应替换为 Auto, got=%q (%s)", model, out)
	}
	if !strings.Contains(string(out), "a < b && c > d") {
		t.Fatalf("内容里的 <、>、& 被错误转义了: %s", out)
	}
	// stream 等其它字段保留。
	if !strings.Contains(string(out), `"stream":true`) {
		t.Fatalf("其它字段丢失: %s", out)
	}
}

func TestApplyModelSubstitutionUsesConfiguredFallback(t *testing.T) {
	h := &Handler{Models: NewModelResolver()}
	h.Models.update(idsFrom("Auto", "Tencent-glm-5.1", "Tencent-kimi-k2.6"))
	body := []byte(`{"model":"claude-opus-4-5","messages":[]}`)
	out := h.applyModelSubstitution(body, "Tencent-kimi-k2.6")
	var got map[string]json.RawMessage
	_ = json.Unmarshal(out, &got)
	var model string
	_ = json.Unmarshal(got["model"], &model)
	if model != "Tencent-kimi-k2.6" {
		t.Fatalf("应替换为配置的兜底模型 Tencent-kimi-k2.6, got=%q (%s)", model, out)
	}
}

func TestApplyModelSubstitutionKnownModelUnchanged(t *testing.T) {
	h := &Handler{Models: NewModelResolver()}
	h.Models.update(idsFrom("Auto", "Tencent-glm-5.1"))
	body := []byte(`{"model":"Tencent-glm-5.1","messages":[]}`)
	out := h.applyModelSubstitution(body, "")
	if string(out) != string(body) {
		t.Fatalf("已知模型请求体不应被改写\n原: %s\n新: %s", body, out)
	}
}

func TestApplyModelSubstitutionNilResolver(t *testing.T) {
	// Models 为 nil 时（如测试构造的 Handler）原样透传，不 panic。
	h := &Handler{}
	body := []byte(`{"model":"whatever"}`)
	if out := h.applyModelSubstitution(body, ""); string(out) != string(body) {
		t.Fatalf("nil resolver 应原样返回, got %s", out)
	}
}

func TestStripClaudeAlias(t *testing.T) {
	m := NewModelResolver()
	m.update(idsFrom("Auto", "Tencent-glm-5.1", "Tencent-kimi-k2.6"))
	// claude- 前缀 + 还原后是已知模型 → 剥离。
	if got := m.stripClaudeAlias("claude-Tencent-kimi-k2.6"); got != "Tencent-kimi-k2.6" {
		t.Fatalf("应剥离为 Tencent-kimi-k2.6, got=%q", got)
	}
	// claude- 前缀但还原后不是已知模型（真正的 claude 名）→ 原样保留，后续走兜底。
	if got := m.stripClaudeAlias("claude-3-5-sonnet"); got != "claude-3-5-sonnet" {
		t.Fatalf("非上游模型的 claude- 名不应剥离, got=%q", got)
	}
	// 无前缀 → 原样。
	if got := m.stripClaudeAlias("Tencent-glm-5.1"); got != "Tencent-glm-5.1" {
		t.Fatalf("无前缀不应改动, got=%q", got)
	}
}

func TestApplyModelSubstitutionStripsClaudeAlias(t *testing.T) {
	h := &Handler{Models: NewModelResolver()}
	h.Models.update(idsFrom("Auto", "Tencent-glm-5.1", "Tencent-kimi-k2.6"))
	// Claude Code 选了别名模型：应还原成真实上游模型，且不触发兜底。
	body := []byte(`{"model":"claude-Tencent-kimi-k2.6","messages":[]}`)
	out := h.applyModelSubstitution(body, "Tencent-glm-5.1")
	var got map[string]json.RawMessage
	_ = json.Unmarshal(out, &got)
	var model string
	_ = json.Unmarshal(got["model"], &model)
	if model != "Tencent-kimi-k2.6" {
		t.Fatalf("别名应还原为 Tencent-kimi-k2.6（而非兜底）, got=%q (%s)", model, out)
	}
}

func TestAddClaudeModelAlias(t *testing.T) {
	body := []byte(`{"object":"list","data":[{"id":"Tencent-kimi-k2.6","contextWindow":200000,"supportsImages":true},{"id":"Auto"}]}`)
	out, ok := addClaudeModelAlias(body)
	if !ok {
		t.Fatal("改写应成功")
	}
	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID             string `json:"id"`
			DisplayName    string `json:"display_name"`
			ContextWindow  int    `json:"contextWindow"`
			SupportsImages bool   `json:"supportsImages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v\n%s", err, out)
	}
	if payload.Object != "list" {
		t.Fatalf("顶层其它字段应保留, got object=%q", payload.Object)
	}
	if len(payload.Data) != 2 {
		t.Fatalf("模型数应为 2, got=%d", len(payload.Data))
	}
	// id 加前缀，display_name 补成原始 id，其它字段保留。
	if payload.Data[0].ID != "claude-Tencent-kimi-k2.6" || payload.Data[0].DisplayName != "Tencent-kimi-k2.6" {
		t.Fatalf("首项改写不对: %+v", payload.Data[0])
	}
	if payload.Data[0].ContextWindow != 200000 || !payload.Data[0].SupportsImages {
		t.Fatalf("原有字段应保留: %+v", payload.Data[0])
	}
	if payload.Data[1].ID != "claude-Auto" || payload.Data[1].DisplayName != "Auto" {
		t.Fatalf("次项改写不对: %+v", payload.Data[1])
	}
}

func TestConvertToAnthropicModelsFormat(t *testing.T) {
	// 模拟 addClaudeModelAlias 之后的输出（OpenAI 风格 + claude- 前缀）
	input := `{"object":"list","data":[{"id":"claude-Auto","object":"model","created":1781070586,"owned_by":"unknown","contextWindow":200000,"maxTokens":32768,"display_name":"Auto","description":"auto模式","supportsImages":false,"supportsComputerUse":false,"supportsPromptCache":true,"creditConsumption":-1},{"id":"claude-Tencent-kimi-k2.6","object":"model","created":1781070586,"contextWindow":200000,"maxTokens":32000,"display_name":"Tencent-kimi-k2.6","supportsImages":true}]}`
	out, ok := convertToAnthropicModelsFormat([]byte(input))
	if !ok {
		t.Fatal("转换应成功")
	}

	var payload struct {
		HasMore *bool  `json:"has_more"`
		FirstID string `json:"first_id"`
		LastID  string `json:"last_id"`
		Data    []struct {
			ID             string `json:"id"`
			Type           string `json:"type"`
			DisplayName    string `json:"display_name"`
			CreatedAt      string `json:"created_at"`
			MaxInputTokens int    `json:"max_input_tokens"`
			MaxTokens      int    `json:"max_tokens"`
			// 以下字段不应出现
			Object        string `json:"object,omitempty"`
			OwnedBy       string `json:"owned_by,omitempty"`
			ContextWindow int    `json:"contextWindow,omitempty"`
		} `json:"data"`
		// 不应有 object 字段
		Object string `json:"object,omitempty"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("转换后不是合法 JSON: %v\n%s", err, out)
	}

	// 顶层：Anthropic 风格分页字段
	if payload.HasMore == nil || *payload.HasMore != false {
		t.Fatalf("has_more 应为 false, got %v", payload.HasMore)
	}
	if payload.FirstID != "claude-Auto" {
		t.Fatalf("first_id 应为 claude-Auto, got %q", payload.FirstID)
	}
	if payload.LastID != "claude-Tencent-kimi-k2.6" {
		t.Fatalf("last_id 应为 claude-Tencent-kimi-k2.6, got %q", payload.LastID)
	}
	if payload.Object != "" {
		t.Fatalf("不应有顶层 object 字段, got %q", payload.Object)
	}

	// 模型项数
	if len(payload.Data) != 2 {
		t.Fatalf("模型数应为 2, got=%d", len(payload.Data))
	}

	// 第一个模型
	m0 := payload.Data[0]
	if m0.ID != "claude-Auto" {
		t.Fatalf("id 应为 claude-Auto, got %q", m0.ID)
	}
	if m0.Type != "model" {
		t.Fatalf("type 应为 model, got %q", m0.Type)
	}
	if m0.DisplayName != "Auto" {
		t.Fatalf("display_name 应为 Auto, got %q", m0.DisplayName)
	}
	if m0.CreatedAt == "" {
		t.Fatal("created_at 不应为空")
	}
	if m0.MaxInputTokens != 200000 {
		t.Fatalf("max_input_tokens 应为 200000, got %d", m0.MaxInputTokens)
	}
	if m0.MaxTokens != 32768 {
		t.Fatalf("max_tokens 应为 32768, got %d", m0.MaxTokens)
	}
	// OpenAI 风格字段不应出现
	if m0.Object != "" {
		t.Fatalf("不应有 object 字段, got %q", m0.Object)
	}
	if m0.OwnedBy != "" {
		t.Fatalf("不应有 owned_by 字段, got %q", m0.OwnedBy)
	}
	if m0.ContextWindow != 0 {
		t.Fatalf("不应有 contextWindow 字段, got %d", m0.ContextWindow)
	}

	// created_at 是合法的 RFC 3339
	if !strings.Contains(m0.CreatedAt, "T") || !strings.Contains(m0.CreatedAt, "Z") {
		t.Fatalf("created_at 应为 RFC 3339 格式, got %q", m0.CreatedAt)
	}
}

func TestConvertToAnthropicModelsFormatEmptyList(t *testing.T) {
	input := `{"object":"list","data":[]}`
	out, ok := convertToAnthropicModelsFormat([]byte(input))
	if !ok {
		t.Fatal("空列表转换应成功")
	}
	var payload struct {
		HasMore *bool `json:"has_more"`
		Data    []any `json:"data"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("转换后不是合法 JSON: %v", err)
	}
	if payload.HasMore == nil || *payload.HasMore != false {
		t.Fatal("空列表 has_more 应为 false")
	}
	if len(payload.Data) != 0 {
		t.Fatalf("空列表 data 应为 [], got %d items", len(payload.Data))
	}
}

func TestConvertToAnthropicModelsFormatMissingCreated(t *testing.T) {
	// 没有 created 字段的模型项：created_at 应使用当前时间（不会是空）
	input := `{"data":[{"id":"claude-test","contextWindow":100000,"maxTokens":4096}]}`
	out, ok := convertToAnthropicModelsFormat([]byte(input))
	if !ok {
		t.Fatal("缺少 created 字段转换应成功")
	}
	var payload struct {
		Data []struct {
			ID        string `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("转换后不是合法 JSON: %v", err)
	}
	if len(payload.Data) != 1 {
		t.Fatalf("应有 1 个模型, got %d", len(payload.Data))
	}
	if payload.Data[0].CreatedAt == "" {
		t.Fatal("缺少 created 时 created_at 不应为空")
	}
}

func TestConvertToAnthropicModelsFormatInvalidInput(t *testing.T) {
	// 非法 JSON
	if _, ok := convertToAnthropicModelsFormat([]byte(`not json`)); ok {
		t.Fatal("非法 JSON 应返回 false")
	}
	// 缺少 data 字段
	if _, ok := convertToAnthropicModelsFormat([]byte(`{"object":"list"}`)); ok {
		t.Fatal("缺少 data 字段应返回 false")
	}
}

// idsFrom 把模型 ID 列表转成只带 ID 的上游模型项，供只看名称的测试用。
func idsFrom(ids ...string) []upstreamModel {
	out := make([]upstreamModel, 0, len(ids))
	for _, id := range ids {
		out = append(out, upstreamModel{ID: id})
	}
	return out
}

func TestRewriteMaxTokensKey(t *testing.T) {
	m := NewModelResolver()
	key := "max_completion_tokens"
	m.update([]upstreamModel{{ID: "m1", MaxTokensKey: key}, {ID: "m2"}})

	// 上游声明了别的参数名：把 max_tokens 改名，值原样保留。
	body := h_applyMeta(t, m, `{"model":"m1","max_tokens":1024,"messages":[]}`)
	if !strings.Contains(body, `"max_completion_tokens":1024`) || strings.Contains(body, `"max_tokens"`) {
		t.Fatalf("未按上游参数名改写: %s", body)
	}
	// 上游没声明：保持客户端原本的写法。
	body = h_applyMeta(t, m, `{"model":"m2","max_tokens":1024,"messages":[]}`)
	if !strings.Contains(body, `"max_tokens":1024`) {
		t.Fatalf("未声明参数名时不应改写: %s", body)
	}
	// 客户端没带上限参数：不补。
	body = h_applyMeta(t, m, `{"model":"m1","messages":[]}`)
	if strings.Contains(body, "max_") {
		t.Fatalf("客户端未带上限参数时不应补: %s", body)
	}
	// 未知模型：不做任何改写。
	body = h_applyMeta(t, m, `{"model":"unknown","max_tokens":1024,"messages":[]}`)
	if !strings.Contains(body, `"max_tokens":1024`) {
		t.Fatalf("未知模型不应改写: %s", body)
	}
}

func TestStripImagesForNonVisionModel(t *testing.T) {
	m := NewModelResolver()
	no := false
	yes := true
	m.update([]upstreamModel{
		{ID: "text-only", SupportsImages: &no},
		{ID: "vision", SupportsImages: &yes},
		{ID: "undeclared"},
	})

	withImage := `{"model":"text-only","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`

	// 上游显式声明不支持图片：剥离并换成 csc 的提示文本。
	body := h_applyMeta(t, m, withImage)
	if strings.Contains(body, "image_url") || strings.Contains(body, "base64,AAA") {
		t.Fatalf("图片未被剥离: %s", body)
	}
	if !strings.Contains(body, "An image was removed") {
		t.Fatalf("缺少 csc 的提示文本: %s", body)
	}
	if !strings.Contains(body, "看图") {
		t.Fatalf("文本分片不应丢失: %s", body)
	}

	// 支持图片：原样保留。
	body = h_applyMeta(t, m, strings.Replace(withImage, "text-only", "vision", 1))
	if !strings.Contains(body, "image_url") {
		t.Fatalf("支持图片的模型不应剥离: %s", body)
	}

	// 上游没声明 supportsImages：不做剥离（csc 只在显式 false 时才剥离）。
	body = h_applyMeta(t, m, strings.Replace(withImage, "text-only", "undeclared", 1))
	if !strings.Contains(body, "image_url") {
		t.Fatalf("上游未声明时不应剥离: %s", body)
	}
}

// h_applyMeta 走一遍 Handler.applyUpstreamModelMeta 并返回改写后的 JSON 字符串。
func h_applyMeta(t *testing.T, m *ModelResolver, body string) string {
	t.Helper()
	h := &Handler{Models: m}
	out := h.applyUpstreamModelMeta([]byte(body))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatalf("改写后的请求体不是合法 JSON: %v (%s)", err, out)
	}
	return string(out)
}

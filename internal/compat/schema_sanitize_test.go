package compat

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizeJSONSchemaConstToEnum(t *testing.T) {
	got := string(SanitizeJSONSchema(json.RawMessage(`{"type":"string","const":"fixed"}`)))
	if strings.Contains(got, `"const"`) {
		t.Fatalf("const 应被移除: %s", got)
	}
	if !strings.Contains(got, `"enum":["fixed"]`) {
		t.Fatalf("const 应改写成单元素 enum: %s", got)
	}
}

func TestSanitizeJSONSchemaRequired(t *testing.T) {
	// object 缺 required：补空数组。
	got := string(SanitizeJSONSchema(json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)))
	if !strings.Contains(got, `"required":[]`) {
		t.Fatalf("object 应补空 required: %s", got)
	}
	// required 不是数组：置空数组。
	got = string(SanitizeJSONSchema(json.RawMessage(`{"type":"object","required":"a"}`)))
	if !strings.Contains(got, `"required":[]`) {
		t.Fatalf("非数组 required 应置空: %s", got)
	}
	// required 已是数组：保持原样。
	got = string(SanitizeJSONSchema(json.RawMessage(`{"type":"object","required":["a"]}`)))
	if !strings.Contains(got, `"required":["a"]`) {
		t.Fatalf("数组 required 应保持: %s", got)
	}
	// 非 object 类型不补 required。
	got = string(SanitizeJSONSchema(json.RawMessage(`{"type":"string"}`)))
	if strings.Contains(got, "required") {
		t.Fatalf("非 object 不应补 required: %s", got)
	}
}

func TestSanitizeJSONSchemaRecurses(t *testing.T) {
	input := `{
		"type":"object",
		"properties":{"a":{"const":1}},
		"definitions":{"d":{"const":2}},
		"$defs":{"e":{"const":3}},
		"patternProperties":{"^x":{"const":4}},
		"items":{"const":5},
		"additionalProperties":{"const":6},
		"not":{"const":7},
		"if":{"const":8},
		"then":{"const":9},
		"else":{"const":10},
		"contains":{"const":11},
		"propertyNames":{"const":12},
		"anyOf":[{"const":13}],
		"oneOf":[{"const":14}],
		"allOf":[{"const":15}]
	}`
	got := string(SanitizeJSONSchema(json.RawMessage(input)))
	if strings.Contains(got, `"const"`) {
		t.Fatalf("所有层级的 const 都应被改写: %s", got)
	}
	for _, want := range []string{
		`"enum":[1]`, `"enum":[2]`, `"enum":[3]`, `"enum":[4]`, `"enum":[5]`,
		`"enum":[6]`, `"enum":[7]`, `"enum":[8]`, `"enum":[9]`, `"enum":[10]`,
		`"enum":[11]`, `"enum":[12]`, `"enum":[13]`, `"enum":[14]`, `"enum":[15]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %s: %s", want, got)
		}
	}
}

func TestSanitizeJSONSchemaPreservesUnknownKeys(t *testing.T) {
	input := `{"type":"object","description":"d","x-vendor":{"k":1},"properties":{"a":{"type":"string","minLength":2}}}`
	got := string(SanitizeJSONSchema(json.RawMessage(input)))
	for _, want := range []string{`"description":"d"`, `"x-vendor"`, `"minLength":2`} {
		if !strings.Contains(got, want) {
			t.Errorf("未知字段应保留，缺少 %s: %s", want, got)
		}
	}
}

func TestSanitizeJSONSchemaNonObjectPassthrough(t *testing.T) {
	// 非对象 schema（如 true / 数组）原样返回，不破坏请求。
	for _, input := range []string{`true`, `false`, `[]`, `"str"`, `not json`} {
		got := string(SanitizeJSONSchema(json.RawMessage(input)))
		if got != input {
			t.Errorf("非对象应原样返回: %q -> %q", input, got)
		}
	}
}

func TestSanitizeChatToolsNormalizesSchema(t *testing.T) {
	body := `{"model":"m","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"a":{"const":"x"}}}}}]}`
	out, err := SanitizeChatTools([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if strings.Contains(got, `"const"`) {
		t.Fatalf("原生入口也应规范化 schema: %s", got)
	}
	if !strings.Contains(got, `"enum":["x"]`) {
		t.Fatalf("const 应改写成 enum: %s", got)
	}
}

func TestSanitizeChatToolsKeepsDroppedToolBehavior(t *testing.T) {
	// 内置工具仍应被剔除，全部剔除时仍报错。
	body := `{"model":"m","tools":[{"type":"web_search"}]}`
	if _, err := SanitizeChatTools([]byte(body)); err == nil {
		t.Fatal("工具全部被剔除时应报错")
	}
}

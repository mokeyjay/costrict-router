package compat

import (
	"encoding/json"
)

// 本文件实现 csc 的 sanitizeJsonSchema：把客户端带来的工具参数 schema 规范化成上游
// 能稳定接受的形式。csc 在 anthropicToolsToOpenAI 里对每个工具的 parameters 调用它，
// Router 作为协议转换器同样需要对客户端带来的 schema 做这一步。
//
// 规则逐条对齐 csc：
//   - required 存在但不是数组时置为空数组；object 类型缺 required 时补空数组
//   - const 改写成单元素 enum（部分上游不认 const）
//   - 递归处理 properties / definitions / $defs / patternProperties 下的每个子 schema
//   - 递归处理 items / additionalProperties / not / if / then / else / contains / propertyNames
//   - 递归处理 anyOf / oneOf / allOf 数组里的每个元素

// schemaObjectKeys 是值为「schema 映射表」的键，值本身要逐项递归。
var schemaObjectKeys = []string{"properties", "definitions", "$defs", "patternProperties"}

// schemaSingleKeys 是值为「单个子 schema」的键。
var schemaSingleKeys = []string{
	"items", "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames",
}

// schemaArrayKeys 是值为「子 schema 数组」的键。
var schemaArrayKeys = []string{"anyOf", "oneOf", "allOf"}

// SanitizeJSONSchema 规范化工具参数 schema；输入不是对象时原样返回。
func SanitizeJSONSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var node any
	if err := json.Unmarshal(raw, &node); err != nil {
		return raw
	}
	object, ok := node.(map[string]any)
	if !ok {
		return raw
	}
	sanitized := sanitizeSchemaNode(object)
	out, err := jsonMarshal(sanitized)
	if err != nil {
		return raw
	}
	return out
}

// sanitizeSchemaNode 对单个 schema 节点做规范化并递归处理子 schema。
func sanitizeSchemaNode(node map[string]any) map[string]any {
	result := make(map[string]any, len(node))
	for key, value := range node {
		result[key] = value
	}

	// required 必须是数组：上游遇到非数组会直接拒绝整个工具。
	// 缺失且 type 为 object 时补空数组；存在但不是数组时置空数组。
	required, hasRequired := result["required"]
	if !hasRequired {
		if result["type"] == "object" {
			result["required"] = []any{}
		}
	} else if _, isArray := required.([]any); !isArray {
		result["required"] = []any{}
	}

	// const 改写成单元素 enum。
	if constant, ok := result["const"]; ok {
		result["enum"] = []any{constant}
		delete(result, "const")
	}

	for _, key := range schemaObjectKeys {
		nested, ok := result[key].(map[string]any)
		if !ok {
			continue
		}
		sanitized := make(map[string]any, len(nested))
		for name, value := range nested {
			if child, ok := value.(map[string]any); ok {
				sanitized[name] = sanitizeSchemaNode(child)
				continue
			}
			sanitized[name] = value
		}
		result[key] = sanitized
	}

	for _, key := range schemaSingleKeys {
		nested, ok := result[key].(map[string]any)
		if !ok {
			continue
		}
		result[key] = sanitizeSchemaNode(nested)
	}

	for _, key := range schemaArrayKeys {
		nested, ok := result[key].([]any)
		if !ok {
			continue
		}
		sanitized := make([]any, 0, len(nested))
		for _, value := range nested {
			if child, ok := value.(map[string]any); ok {
				sanitized = append(sanitized, sanitizeSchemaNode(child))
				continue
			}
			sanitized = append(sanitized, value)
		}
		result[key] = sanitized
	}

	return result
}

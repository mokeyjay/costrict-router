package auth

import (
	"net/http"
	"strings"
)

// 以下常量对齐 CoStrict CLI（@costrict/csc）的客户端身份，以它为唯一真理。
// 上游通过登录参数和请求头识别客户端，跟进 csc 发版时需同步更新 DefaultClientVersion。
//
// 取值来源（csc 4.2.51）：
//   - src/constants/branding.ts     —— URI_SCHEME
//   - src/utils/clientVersion.ts    —— 版本号来自包 version
//   - src/costrict/provider/oauth-params.ts —— 登录参数 plugin_version / vscode_version
//   - src/costrict/provider/fetch.ts        —— 对话请求头
const (
	// DefaultClientVersion 是对外声明的 csc 版本，用于 User-Agent / X-Costrict-Version / 登录参数。
	//
	// 必须人工跟进 csc 发版：它与 Router 自身版本（internal/version）无关，Router 是 v1.x
	// 而 csc 是 4.x，派生会让上游看到不存在的 csc 版本。格式由 TestClientVersionFormat 校验。
	DefaultClientVersion = "4.2.51"
	// DefaultURIScheme 对应 csc 登录参数 uri_scheme。
	DefaultURIScheme = "costrict-cli"
	// RefererURL 对应 csc fetch.ts 的 HTTP-Referer。
	//
	// 这是 csc 写死并上报给上游的头值，不是可访问的仓库地址（csc 未开源）：
	// 上游按它识别客户端，改动会让 Router 在上游眼里不再像 csc。
	RefererURL = "https://github.com/zgsm-ai/costrict-cli"
	// Title 对应 csc fetch.ts 的 X-Title。
	Title = "CoStrict-CLI"
	// ClientIDE 对应 csc fetch.ts 的 zgsm-client-ide。
	ClientIDE = "cli"
	// DefaultAgentType 是 csc 的 agent-type 缺省值（toKebabCase(undefined) || "build"）。
	DefaultAgentType = "build"
)

// ClientVersion 是本次运行对外声明的 csc 版本。
// 与 DefaultClientVersion 相同；单独保留一个变量便于未来按构建注入。
var ClientVersion = DefaultClientVersion

// PluginVersion 返回登录参数 plugin_version / vscode_version 的值，形如 "costrict-cli-4.2.51"。
// csc 对这两个参数传同一个值（COSTRICT_PLUGIN_VERSION）。
func PluginVersion() string {
	return "costrict-cli-" + ClientVersion
}

// UserAgent 返回 csc 对话请求的 User-Agent，形如 "csc/4.2.51"。
func UserAgent() string {
	return "csc/" + ClientVersion
}

// ApplyDefaultHeaders 写入 csc fetch.ts 注入的身份头（对话与模型列表请求共用）。
// 调用方随后需自行设置 Authorization。
func ApplyDefaultHeaders(h http.Header) {
	h.Set("User-Agent", UserAgent())
	h.Set("HTTP-Referer", RefererURL)
	h.Set("X-Title", Title)
	h.Set("X-Costrict-Version", PluginVersion())
	h.Set("zgsm-client-ide", ClientIDE)
}

// toKebabCase 把 CamelCase 标识转成 csc 的 agent-type 形式：连续大写视为一组，
// 数字与大小写交界处插连字符，最后转小写。与 csc fetch.ts 的 toKebabCase 等价。
func toKebabCase(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		prevIsUpper := i > 0 && isUpper(runes[i-1])
		nextIsLower := i+1 < len(runes) && isLower(runes[i+1])
		// 大写接小写（如 "HTMLParser" 的 P）：在当前字符前断开。
		if isUpper(r) && prevIsUpper && nextIsLower {
			b.WriteRune('-')
		}
		// 小写或数字接大写（如 "buildAgent" 的 A）：在当前字符前断开。
		if isUpper(r) && i > 0 && !prevIsUpper {
			b.WriteRune('-')
		}
		b.WriteRune(toLower(r))
	}
	return b.String()
}

// AgentType 把 agent 名规整成 csc 的 agent-type 头取值；空值返回 DefaultAgentType。
func AgentType(name string) string {
	if v := toKebabCase(strings.TrimSpace(name)); v != "" {
		return v
	}
	return DefaultAgentType
}

func isUpper(r rune) bool { return r >= 'A' && r <= 'Z' }
func isLower(r rune) bool { return r >= 'a' && r <= 'z' }

func toLower(r rune) rune {
	if isUpper(r) {
		return r + ('a' - 'A')
	}
	return r
}

package auth

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"
)

func TestParseLoginURL(t *testing.T) {
	params, err := ParseLoginURL("https://www.abc.com/oidc-auth/api/v1/plugin/login?machine_code=m1&state=s1&provider=casdoor&plugin_version=costrict-cli-4.2.51&vscode_version=costrict-cli-4.2.51&uri_scheme=costrict-cli")
	if err != nil {
		t.Fatal(err)
	}
	if params.BaseURL != "https://www.abc.com" {
		t.Fatalf("BaseURL = %q", params.BaseURL)
	}
	if params.MachineCode != "m1" || params.State != "s1" {
		t.Fatalf("unexpected params: %+v", params)
	}
}

func TestBuildLoginURL(t *testing.T) {
	// 校验登录 URL 的路径和核心查询参数，防止 csc 登录协议被改坏。
	client := NewClient(LoginParams{
		BaseURL:     "https://www.abc.com",
		MachineCode: "m1",
		State:       "s1",
	}.WithDefaults())
	raw, err := client.BuildLoginURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != LoginPath {
		t.Fatalf("path = %s", u.Path)
	}
	q := u.Query()
	if q.Get("machine_code") != "m1" || q.Get("state") != "s1" {
		t.Fatalf("query = %s", u.RawQuery)
	}
	// csc 对 plugin_version / vscode_version 传同一个值，uri_scheme 固定为 costrict-cli。
	want := "costrict-cli-" + DefaultClientVersion
	if q.Get("plugin_version") != want || q.Get("vscode_version") != want {
		t.Fatalf("version 参数 = %q / %q, want %q", q.Get("plugin_version"), q.Get("vscode_version"), want)
	}
	if q.Get("uri_scheme") != DefaultURIScheme {
		t.Fatalf("uri_scheme = %q", q.Get("uri_scheme"))
	}
	if q.Get("provider") != "casdoor" {
		t.Fatalf("provider = %q", q.Get("provider"))
	}
}

func TestBuildLoginURLWithGeneratedValuesMatchesCSCShape(t *testing.T) {
	// 生成值必须符合 csc 的形态：machine_code 是 64 位十六进制，state 是两段 hex 用 . 连接。
	client := NewClient(LoginParams{
		BaseURL:     "https://www.abc.com",
		MachineCode: GenerateMachineCode(),
		State:       GenerateState(),
	}.WithDefaults())
	raw, err := client.BuildLoginURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidMachineCode(u.Query().Get("machine_code")) {
		t.Fatalf("machine_code = %q", u.Query().Get("machine_code"))
	}
	if got := u.Query().Get("state"); !regexp.MustCompile(`^[0-9a-f]{12}\.[0-9a-f]{12}$`).MatchString(got) {
		t.Fatalf("state = %q", got)
	}
}

func TestRefreshTokenURLOmitsMachineCode(t *testing.T) {
	// csc 刷新 token 时不带 machine_code（buildOAuthParams(false, ...)）。
	client := NewClient(LoginParams{BaseURL: "https://www.abc.com", MachineCode: "m1", State: "s1"}.WithDefaults())
	raw, err := client.buildURL(TokenPath, false)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("machine_code"); got != "" {
		t.Fatalf("machine_code 不应出现 = %q", got)
	}
}

func TestApplyDefaultHeadersMatchesCSC(t *testing.T) {
	h := http.Header{}
	ApplyDefaultHeaders(h)
	if got, want := h.Get("User-Agent"), "csc/"+DefaultClientVersion; got != want {
		t.Fatalf("User-Agent = %q, want %q", got, want)
	}
	if got, want := h.Get("X-Costrict-Version"), "costrict-cli-"+DefaultClientVersion; got != want {
		t.Fatalf("X-Costrict-Version = %q, want %q", got, want)
	}
	if got := h.Get("HTTP-Referer"); got != RefererURL {
		t.Fatalf("HTTP-Referer = %q", got)
	}
	if got := h.Get("X-Title"); got != Title {
		t.Fatalf("X-Title = %q", got)
	}
	if got := h.Get("zgsm-client-ide"); got != ClientIDE {
		t.Fatalf("zgsm-client-ide = %q", got)
	}
}

func TestAgentTypeKebabCase(t *testing.T) {
	// 对齐 csc fetch.ts 的 toKebabCase + "build" 兜底。
	cases := map[string]string{
		"":               "build",
		"build":          "build",
		"subCoding":      "sub-coding",
		"strictPlan":     "strict-plan",
		"quickExplore":   "quick-explore",
		"HTMLParser":     "html-parser",
		"task2Plan":      "task2-plan",
		"tddRunAndFix":   "tdd-run-and-fix",
		"  strictSpec  ": "strict-spec",
	}
	for in, want := range cases {
		if got := AgentType(in); got != want {
			t.Errorf("AgentType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUnwrapTokenResponse(t *testing.T) {
	// 刷新响应的 token 可能平铺或包在 data 下，两种形状都要认。
	cases := map[string]bool{
		`{"access_token":"a","refresh_token":"r"}`:          true,
		`{"data":{"access_token":"a","refresh_token":"r"}}`: true,
		`{"success":false,"message":"expired"}`:             false,
		`{"data":{"access_token":"","refresh_token":"r"}}`:  false,
		`not json`: false,
	}
	for raw, wantOK := range cases {
		tokens, ok := unwrapTokenResponse([]byte(raw))
		if ok != wantOK {
			t.Errorf("unwrapTokenResponse(%s) ok = %v, want %v", raw, ok, wantOK)
			continue
		}
		if ok && (tokens.AccessToken != "a" || tokens.RefreshToken != "r") {
			t.Errorf("unwrapTokenResponse(%s) = %+v", raw, tokens)
		}
	}
}

// csc 版本号与 Router 自身版本无关（Router 是 v1.x，csc 是 4.x），
// 只能人工跟进 csc 发版。这里校验格式，防止同步时写错。
func TestClientVersionFormat(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(DefaultClientVersion) {
		t.Fatalf("DefaultClientVersion 应是 x.y.z 形式: %q", DefaultClientVersion)
	}
	if got := UserAgent(); got != "csc/"+DefaultClientVersion {
		t.Fatalf("UserAgent = %q", got)
	}
	if got := PluginVersion(); got != "costrict-cli-"+DefaultClientVersion {
		t.Fatalf("PluginVersion = %q", got)
	}
}

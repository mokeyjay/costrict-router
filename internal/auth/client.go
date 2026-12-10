package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	LoginPath = "/oidc-auth/api/v1/plugin/login"
	TokenPath = "/oidc-auth/api/v1/plugin/login/token"
	// PollInterval 与 MaxPollAttempts 对齐 csc 的 pollLoginToken 默认值（120 次 × 5 秒）。
	PollInterval    = 5 * time.Second
	MaxPollAttempts = 120
)

// LoginParams 是 csc 登录与刷新请求的查询参数。
// plugin_version 与 vscode_version 在 csc 里是同一个值（COSTRICT_PLUGIN_VERSION）。
type LoginParams struct {
	BaseURL       string `json:"base_url"`
	MachineCode   string `json:"machine_code"`
	State         string `json:"state"`
	Provider      string `json:"provider"`
	PluginVersion string `json:"plugin_version"`
	VSCodeVersion string `json:"vscode_version"`
	URIScheme     string `json:"uri_scheme"`
}

type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	State        string `json:"state"`
}

type Client struct {
	HTTPClient *http.Client
	Params     LoginParams
}

func NewClient(params LoginParams) *Client {
	return &Client{
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
		Params:     params.WithDefaults(),
	}
}

// WithDefaults 补齐 csc oauth-params.ts 里 buildOAuthParams 固定带上的参数。
// 登录与刷新都走同一组取值，保证上游看到的客户端身份一致。
func (p LoginParams) WithDefaults() LoginParams {
	if p.Provider == "" {
		p.Provider = "casdoor"
	}
	version := PluginVersion()
	p.PluginVersion = version
	p.VSCodeVersion = version
	p.URIScheme = DefaultURIScheme
	return p
}

func ParseLoginURL(raw string) (LoginParams, error) {
	// 从插件登录链接中还原服务地址和 OIDC 轮询所需的关键参数。
	u, err := url.Parse(raw)
	if err != nil {
		return LoginParams{}, err
	}
	if u.Scheme == "" || u.Host == "" {
		return LoginParams{}, errors.New("登录 URL 缺少 scheme 或 host")
	}
	q := u.Query()
	params := LoginParams{
		BaseURL:       (&url.URL{Scheme: u.Scheme, Host: u.Host}).String(),
		MachineCode:   q.Get("machine_code"),
		State:         q.Get("state"),
		Provider:      q.Get("provider"),
		PluginVersion: q.Get("plugin_version"),
		VSCodeVersion: q.Get("vscode_version"),
		URIScheme:     q.Get("uri_scheme"),
	}.WithDefaults()
	if params.MachineCode == "" || params.State == "" {
		return LoginParams{}, errors.New("登录 URL 缺少 machine_code 或 state")
	}
	return params, nil
}

func (c *Client) BuildLoginURL() (string, error) {
	return c.buildURL(LoginPath, true)
}

// PollToken 轮询登录结果，对齐 csc 的 pollLoginToken：每次尝试前先等一个间隔，
// 最多 maxAttempts 次；只认 data 下的 token 且要求 state 与本次登录一致。
func (c *Client) PollToken(ctx context.Context) (Tokens, error) {
	ticker := time.NewTicker(PollInterval)
	defer ticker.Stop()

	for attempt := 0; attempt < MaxPollAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return Tokens{}, ctx.Err()
		case <-ticker.C:
		}
		tokens, err := c.pollOnce(ctx)
		if err != nil {
			// csc 遇到「state 无效/已过期/登录失败」会立刻终止，其余情况继续轮询。
			if errors.Is(err, errLoginRejected) {
				return Tokens{}, err
			}
			continue
		}
		return tokens, nil
	}
	return Tokens{}, fmt.Errorf("登录超时（%s），请重试", PollInterval*MaxPollAttempts)
}

// errLoginRejected 标记上游明确拒绝本次登录（而非尚未登录），轮询不应继续。
var errLoginRejected = errors.New("login rejected")

// pollOnce 发一次登录轮询请求，按 csc 的规则判定结果：
// 非 2xx、success 为假、token 缺失或 state 不匹配都返回错误，交给调用方决定是否继续。
func (c *Client) pollOnce(ctx context.Context) (Tokens, error) {
	raw, status, err := c.requestToken(ctx, "", true)
	if err != nil {
		return Tokens{}, err
	}
	if status < 200 || status >= 300 {
		return Tokens{}, fmt.Errorf("token 请求失败: HTTP %d", status)
	}
	var out struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Error   string `json:"error"`
		Data    Tokens `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Tokens{}, err
	}
	if !out.Success {
		message := firstNonEmpty(out.Message, out.Error, "Unknown error")
		if strings.Contains(message, "invalid") || strings.Contains(message, "expired") || strings.Contains(message, "failed") {
			return Tokens{}, fmt.Errorf("%w: %s", errLoginRejected, message)
		}
		return Tokens{}, errors.New(message)
	}
	if out.Data.AccessToken == "" || out.Data.RefreshToken == "" {
		return Tokens{}, errors.New("响应缺少 access_token 或 refresh_token")
	}
	if out.Data.State != c.Params.State {
		return Tokens{}, fmt.Errorf("state 不匹配: %s", out.Data.State)
	}
	return out.Data, nil
}

func (c *Client) GetLoginToken(ctx context.Context) (Tokens, error) {
	return c.pollOnce(ctx)
}

// RefreshToken 用 refresh_token 换取新 token，对齐 csc 的 refreshCoStrictToken：
// token 可能平铺或包在 data 下，只要两个 token 都在即视为成功。
func (c *Client) RefreshToken(ctx context.Context, refreshToken string) (Tokens, error) {
	raw, status, err := c.requestToken(ctx, refreshToken, false)
	if err != nil {
		return Tokens{}, err
	}
	tokens, ok := unwrapTokenResponse(raw)
	if !ok {
		return Tokens{}, fmt.Errorf("token 刷新失败: HTTP %d %s", status, strings.TrimSpace(string(raw)))
	}
	if status < 200 || status >= 300 {
		return Tokens{}, fmt.Errorf("token 刷新失败: HTTP %d", status)
	}
	if tokens.State == "" {
		tokens.State = c.Params.State
	}
	return tokens, nil
}

// requestToken 发出 token 请求并返回原始响应体与状态码，由调用方按各自协议判定结果。
func (c *Client) requestToken(ctx context.Context, bearer string, includeMachine bool) ([]byte, int, error) {
	rawURL, err := c.buildURL(TokenPath, includeMachine)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// unwrapTokenResponse 从响应体里取出 access_token / refresh_token，兼容 data 包裹与平铺两种形状。
func unwrapTokenResponse(raw []byte) (Tokens, bool) {
	var envelope struct {
		Tokens
		Data Tokens `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Tokens{}, false
	}
	for _, candidate := range []Tokens{envelope.Data, envelope.Tokens} {
		if candidate.AccessToken != "" && candidate.RefreshToken != "" {
			return candidate, true
		}
	}
	return Tokens{}, false
}

func (c *Client) buildURL(path string, includeMachine bool) (string, error) {
	// 按 CoStrict 插件接口约定拼接查询参数，machine_code 仅在需要时携带。
	base, err := url.Parse(strings.TrimRight(c.Params.BaseURL, "/"))
	if err != nil {
		return "", err
	}
	if base.Scheme == "" || base.Host == "" {
		return "", errors.New("base URL 无效")
	}
	base.Path = path
	q := base.Query()
	if includeMachine {
		q.Set("machine_code", c.Params.MachineCode)
	}
	q.Set("state", c.Params.State)
	q.Set("provider", c.Params.Provider)
	q.Set("plugin_version", c.Params.PluginVersion)
	q.Set("vscode_version", c.Params.VSCodeVersion)
	q.Set("uri_scheme", c.Params.URIScheme)
	base.RawQuery = q.Encode()
	return base.String(), nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"costrict-router/internal/config"
	"costrict-router/internal/logx"
)

func TestValidShutdownToken(t *testing.T) {
	cases := []struct {
		name     string
		expected string
		got      string
		want     bool
	}{
		{"match", "secret-token", "secret-token", true},
		{"mismatch", "secret-token", "wrong", false},
		{"empty got", "secret-token", "", false},
		// expected 为空（前台 serve 未启用关停 token）时必须一律拒绝，避免无鉴权关停。
		{"expected disabled rejects empty", "", "", false},
		{"expected disabled rejects any", "", "anything", false},
	}
	for _, c := range cases {
		if got := validShutdownToken(c.expected, c.got); got != c.want {
			t.Fatalf("%s: validShutdownToken(%q,%q)=%v want=%v", c.name, c.expected, c.got, got, c.want)
		}
	}
}

// jwtWithExp 造一个只带 exp 的假 JWT，expiresIn 为距离现在的秒数。
func jwtWithExp(expiresIn int64) string {
	header := base64URL(`{"alg":"none"}`)
	payload := base64URL(`{"exp":` + itoa(expiresIn) + `}`)
	return header + "." + payload + ".sig"
}

func base64URL(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var b strings.Builder
	data := []byte(s)
	for i := 0; i < len(data); i += 3 {
		var chunk [3]byte
		n := copy(chunk[:], data[i:])
		b.WriteByte(alphabet[chunk[0]>>2])
		b.WriteByte(alphabet[(chunk[0]&0x03)<<4|chunk[1]>>4])
		if n > 1 {
			b.WriteByte(alphabet[(chunk[1]&0x0f)<<2|chunk[2]>>6])
		}
		if n > 2 {
			b.WriteByte(alphabet[chunk[2]&0x3f])
		}
	}
	return b.String()
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf []byte
	for v > 0 {
		buf = append([]byte{byte('0' + v%10)}, buf...)
		v /= 10
	}
	return string(buf)
}

// refreshServer 起一个假的 OIDC token 接口，返回访问次数指针。
func refreshServer(t *testing.T, delay time.Duration, counter *int64) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt64(counter, 1)
		if delay > 0 {
			time.Sleep(delay)
		}
		body, _ := json.Marshal(map[string]any{
			"success": true,
			"data": map[string]any{
				"access_token":  jwtWithExp(int64(time.Now().Add(24 * time.Hour).Unix())),
				"refresh_token": jwtWithExp(int64(time.Now().Add(24 * time.Hour).Unix())),
			},
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func newTestService(t *testing.T, client *http.Client, accessToken string) *Service {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := config.Config{
		BaseURL:      "https://example.com",
		AccessToken:  accessToken,
		RefreshToken: jwtWithExp(int64(time.Now().Add(24 * time.Hour).Unix())),
	}
	svc := New(path, cfg, logx.New(io.Discard, false))
	svc.httpClient = client
	return svc
}

// 上游 refresh_token 是一次性轮换的：并发各自刷新会让后到的请求拿已失效的
// refresh_token 全部失败。这里验证并发只真正刷新一次，其余复用结果。
func TestConcurrentRecoverFrom401RefreshesOnce(t *testing.T) {
	var refreshes int64
	client := refreshServer(t, 80*time.Millisecond, &refreshes)
	svc := newTestService(t, client, "stale-token")

	const n = 8
	var wg sync.WaitGroup
	tokens := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tokens[i], errs[i] = svc.RecoverFrom401(context.Background(), "stale-token")
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt64(&refreshes); got != 1 {
		t.Fatalf("上游刷新次数 = %d, want 1（并发应复用同一次刷新）", got)
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("第 %d 个请求失败: %v", i, errs[i])
		}
		if tokens[i] == "" || tokens[i] == "stale-token" {
			t.Fatalf("第 %d 个请求拿到的是 %q，应为刷新后的 token", i, tokens[i])
		}
	}
}

// token 已经被别的请求换过时，直接复用，不再消耗一次性的 refresh_token。
func TestRecoverFrom401ReusesAlreadyRefreshedToken(t *testing.T) {
	var refreshes int64
	client := refreshServer(t, 0, &refreshes)
	// 配置里的 token 必须是一个未过期的合法 JWT：auth.ExpiresWithin 无法解析时
	// 一律视为已过期，那样会被误判成需要刷新。
	current := jwtWithExp(int64(time.Now().Add(24 * time.Hour).Unix()))
	svc := newTestService(t, client, current)

	token, err := svc.RecoverFrom401(context.Background(), "stale-token")
	if err != nil {
		t.Fatal(err)
	}
	if token != current {
		t.Fatalf("应复用已刷新的 token，实际 = %q", token)
	}
	if got := atomic.LoadInt64(&refreshes); got != 0 {
		t.Fatalf("不应再向上游刷新，实际刷新 %d 次", got)
	}
}

// 换不到 token 时返回空串，调用方据此放弃重放。
func TestRecoverFrom401ReturnsEmptyOnFailure(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"success":false,"message":"refresh token expired"}`)),
		}, nil
	})}
	svc := newTestService(t, client, "stale-token")

	token, err := svc.RecoverFrom401(context.Background(), "stale-token")
	if token != "" {
		t.Fatalf("刷新失败时应返回空串，实际 = %q", token)
	}
	if err == nil {
		t.Fatal("刷新失败应返回错误，供调用方记录原因")
	}
}

// 常规预刷新在 token 尚未过期时不应触发上游请求。
func TestEnsureFreshTokenSkipsWhenNotExpiring(t *testing.T) {
	var refreshes int64
	client := refreshServer(t, 0, &refreshes)
	svc := newTestService(t, client, jwtWithExp(int64(time.Now().Add(24*time.Hour).Unix())))

	if err := svc.EnsureFreshToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&refreshes); got != 0 {
		t.Fatalf("token 未临近过期不应刷新，实际 %d 次", got)
	}
}

// 临近过期（30 分钟内）时触发刷新，并把新 token 写回配置文件。
func TestEnsureFreshTokenRefreshesNearExpiry(t *testing.T) {
	var refreshes int64
	client := refreshServer(t, 0, &refreshes)
	svc := newTestService(t, client, jwtWithExp(int64(time.Now().Add(10*time.Minute).Unix())))

	if err := svc.EnsureFreshToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&refreshes); got != 1 {
		t.Fatalf("应刷新一次，实际 %d 次", got)
	}
	if svc.Config().AccessToken == "" {
		t.Fatal("刷新后配置里应有新 token")
	}
	if _, err := os.Stat(svc.configPath); err != nil {
		t.Fatalf("刷新后应写回配置文件: %v", err)
	}
}

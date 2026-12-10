package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"costrict-router/internal/auth"
	"costrict-router/internal/config"
	"costrict-router/internal/gitctx"
	"costrict-router/internal/i18n"
	"costrict-router/internal/ids"
	"costrict-router/internal/logx"
	"costrict-router/internal/proxy"
)

type Service struct {
	configPath string
	cfg        config.Config
	mu         sync.RWMutex
	logger     *logx.Logger

	// inflight 让并发请求复用同一次刷新，对齐 csc tokenManager 的 inflightRefresh。
	// 上游 refresh_token 是一次性轮换的：并发各自刷新会让后到的请求拿已失效的
	// refresh_token 去换 token，全部失败并引发 401 风暴。
	inflightMu sync.Mutex
	inflight   *refreshCall

	// httpClient 仅供测试注入；为 nil 时 auth.NewClient 用自己的默认客户端。
	httpClient *http.Client
}

// refreshCall 是一次进行中的刷新；done 关闭时等待的调用方读取结果。
type refreshCall struct {
	done chan struct{}
	err  error
}

func New(configPath string, cfg config.Config, logger *logx.Logger) *Service {
	cfg.ApplyDefaults()
	return &Service{
		configPath: configPath,
		cfg:        cfg,
		logger:     logger,
	}
}

func (s *Service) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// refreshBuffer 对齐 csc 的 ACCESS_TOKEN_REFRESH_BUFFER_MS：距离过期不足 30 分钟就刷新。
const refreshBuffer = 30 * time.Minute

func (s *Service) EnsureFreshToken(ctx context.Context) error {
	return s.refresh(ctx, false, "")
}

// RecoverFrom401 在上游返回 401 时自愈，对齐 csc 的 recoverFrom401。
//
// staleAccessToken 是刚才被上游拒绝的那个 token：若配置里的 token 已经换过且仍然有效，
// 说明别的请求已经刷新成功，直接用它重放，不必再刷新一次。返回的 token 为空表示
// 无法恢复，调用方应放弃重放并把原始 401 返回给客户端。
func (s *Service) RecoverFrom401(ctx context.Context, staleAccessToken string) (string, error) {
	if latest := s.Config(); latest.AccessToken != staleAccessToken && !auth.ExpiresWithin(latest.AccessToken, 0) {
		return latest.AccessToken, nil
	}
	err := s.refresh(ctx, true, staleAccessToken)
	if err != nil {
		// 刷新失败后再看一眼：可能并发的另一个请求刚好刷新成功。
		if latest := s.Config(); latest.AccessToken != staleAccessToken && !auth.ExpiresWithin(latest.AccessToken, 0) {
			return latest.AccessToken, nil
		}
		return "", err
	}
	return s.Config().AccessToken, nil
}

// refresh 执行刷新。force 为真时跳过有效期判断；staleAccessToken 非空时，
// 若配置里的 token 已经不同于它（别的请求已刷新）就直接复用，不再发起刷新。
func (s *Service) refresh(ctx context.Context, force bool, staleAccessToken string) error {
	if !force && !s.needsRefresh() {
		return nil
	}
	// 串行化：同一个 stale token 只让第一个调用方真正去刷新，其余复用结果。
	s.inflightMu.Lock()
	if s.inflight != nil {
		call := s.inflight
		s.inflightMu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	s.inflight = call
	s.inflightMu.Unlock()

	err := s.doRefresh(ctx, force, staleAccessToken)
	call.err = err
	close(call.done)

	s.inflightMu.Lock()
	s.inflight = nil
	s.inflightMu.Unlock()
	return err
}

// needsRefresh 判断当前 token 是否临近过期。
func (s *Service) needsRefresh() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.LoggedIn() && auth.ExpiresWithin(s.cfg.AccessToken, refreshBuffer)
}

// doRefresh 真正向 OIDC 接口换 token 并把结果写回配置。
func (s *Service) doRefresh(ctx context.Context, force bool, staleAccessToken string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.cfg.LoggedIn() {
		return errors.New(i18n.T("not logged in; run costrict-router login first", "未登录，请先执行 costrict-router login"))
	}
	// 并发的另一个请求已经把 token 换掉了：复用它，不再消耗一次性的 refresh_token。
	if staleAccessToken != "" && s.cfg.AccessToken != staleAccessToken && !auth.ExpiresWithin(s.cfg.AccessToken, 0) {
		return nil
	}
	if !force && !auth.ExpiresWithin(s.cfg.AccessToken, refreshBuffer) {
		return nil
	}
	if s.logger != nil {
		s.logger.Infof(i18n.T("access token expires soon; refreshing", "access token 即将过期，开始刷新"))
	}
	client := auth.NewClient(s.cfg.AuthParams())
	if s.httpClient != nil {
		client.HTTPClient = s.httpClient
	}
	tokens, err := client.RefreshToken(ctx, s.cfg.RefreshToken)
	if err != nil {
		if auth.IsExpired(s.cfg.AccessToken) {
			return fmt.Errorf(i18n.T("access token expired and refresh failed: %w", "access token 已过期且刷新失败: %w"), err)
		}
		// 强制刷新（401 自愈）时刷新失败必须上报：调用方据此放弃重放。
		// 常规预刷新失败则可以继续用尚未过期的 token。
		if force {
			return fmt.Errorf(i18n.T("token refresh failed: %w", "token 刷新失败: %w"), err)
		}
		if s.logger != nil {
			s.logger.Warnf(i18n.T("token refresh failed; continuing with unexpired access token: %v", "token 刷新失败，继续使用尚未过期的 access token: %v"), err)
		}
		return nil
	}
	if err := s.cfg.ApplyTokens(tokens); err != nil {
		return err
	}
	if err := s.cfg.Save(s.configPath); err != nil {
		return err
	}
	if s.logger != nil {
		s.logger.Infof(i18n.T("token refreshed; access token expires at: %s", "token 刷新成功，access token 过期时间: %s"), s.cfg.AccessTokenExpiresAt.Format(time.RFC3339))
	}
	return nil
}

func (s *Service) StartRefreshLoop(ctx context.Context) {
	go func() {
		for {
			delay := s.nextRefreshDelay()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				_ = s.EnsureFreshToken(ctx)
			}
		}
	}()
}

func (s *Service) nextRefreshDelay() time.Duration {
	// 根据 access/refresh token 过期时间选择下一次后台刷新检查的等待时间。
	cfg := s.Config()
	if !cfg.LoggedIn() {
		return 24 * time.Hour
	}
	delay := 24 * time.Hour
	if !cfg.AccessTokenExpiresAt.IsZero() {
		accessDelay := time.Until(cfg.AccessTokenExpiresAt.Add(-refreshBuffer))
		if accessDelay < delay {
			delay = accessDelay
		}
	}
	if !cfg.RefreshTokenExpiresAt.IsZero() {
		refreshDelay := time.Until(cfg.RefreshTokenExpiresAt.Add(-30 * time.Minute))
		if refreshDelay < delay {
			delay = refreshDelay
		}
	}
	if delay < time.Minute {
		return time.Minute
	}
	return delay
}

// ShutdownTokenHeader 是 /-/shutdown 鉴权头名；stop 命令从 PID 文件读取 token 后用它请求关停。
const ShutdownTokenHeader = "X-Shutdown-Token"

func Run(ctx context.Context, configPath string, cfg config.Config, addr string, logger *logx.Logger, debugFullRequest bool, shutdownToken string) error {
	// 组装本地 HTTP 服务、代理 handler 和优雅关闭入口，是 serve/start 的公共运行核心。
	if addr != "" {
		cfg.ListenAddr = addr
	}
	svc := New(configPath, cfg, logger)
	if err := svc.EnsureFreshToken(ctx); err != nil {
		return err
	}
	svc.StartRefreshLoop(ctx)

	handler := &proxy.Handler{
		Tokens:           svc,
		Client:           &http.Client{},
		Logger:           logger,
		DebugFullRequest: debugFullRequest,
		StatusToken:      shutdownToken,
		Models:           proxy.NewModelResolver(),
		Git:              gitctx.NewCollector(0),
		SessionID:        ids.UUID(),
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	mux.HandleFunc("/-/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// 关停接口需鉴权：必须携带与本进程匹配的 shutdown token（从本地 0600 PID 文件读取）。
		// 未配置 token（如前台 serve）时一律拒绝，避免出现无鉴权的关停入口。
		if !validShutdownToken(shutdownToken, r.Header.Get(ShutdownTokenHeader)) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if logger != nil {
			logger.Infof(i18n.T("shutdown requested; stopping local service", "收到关闭请求，准备停止本地服务"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		go cancel()
	})
	srv := &http.Server{
		Addr:              svc.Config().ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if logger != nil {
			logger.Infof(i18n.T("local service started: http://%s/v1", "本地服务启动: http://%s/v1"), srv.Addr)
		}
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-runCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// validShutdownToken 用常量时间比较校验 shutdown token；expected 为空（未启用）时一律拒绝。
func validShutdownToken(expected, got string) bool {
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// Package intranet implements Win7 Harness intranet authorization against the
// platform OAuth endpoints (feat-063 §2.1): loopback authorize page + device code.
// AGENT Key is kept in memory and persisted only to PluginIndexToken; never logged.
package intranet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"win7harness/internal/core"
)

const (
	DefaultBaseURL = "https://192.168.6.233:8443"
	maxResponse    = 1 << 20
	httpTimeout    = 15 * time.Second
)

// ValidateBaseURL 只允许内网 8443（或本机测试 loopback），禁止公网源（D-064-18）。
func ValidateBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = DefaultBaseURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", errors.New("内网授权地址不合法")
	}
	host := strings.ToLower(u.Hostname())
	loopback := host == "127.0.0.1" || host == "localhost" || host == "[::1]"
	intranet := host == "192.168.6.233" && u.Port() == "8443"
	if !(intranet || loopback) || (u.Scheme != "https" && !(loopback && u.Scheme == "http")) {
		return "", errors.New("只允许内网 8443 授权地址（禁止公网回退）")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host, "/"), nil
}

func randomState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("授权接口 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// ExchangeCode 消费 loopback 回调的 code，换取 AGENT Key（/ai/oauth/token，匿名）。
func ExchangeCode(ctx context.Context, baseURL, code, redirectURI string) (string, error) {
	base, err := ValidateBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(code) == "" || strings.TrimSpace(redirectURI) == "" {
		return "", errors.New("回调缺少 code 或 redirect_uri")
	}
	raw, err := postJSON(ctx, &http.Client{Timeout: httpTimeout}, base+"/ai/oauth/token",
		map[string]string{"code": code, "redirect_uri": redirectURI})
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("授权接口未返回 accessToken")
	}
	return out.AccessToken, nil
}

// LoginLoopback 启动 127.0.0.1 临时回调端口，打开 8443 授权页，等待回调并换 Key。
// openBrowser 注入以便测试；生产传 nil 使用系统默认浏览器。
func LoginLoopback(ctx context.Context, baseURL string, openBrowser func(string) error, timeout time.Duration) (string, error) {
	base, err := ValidateBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	state, err := randomState()
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	authorizeURL := base + "/ai/oauth/authorize?redirect_uri=" + url.QueryEscape(redirectURI) +
		"&state=" + url.QueryEscape(state) + "&client=win7harness"

	type result struct {
		code string
		err  error
	}
	ch := make(chan result, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" || r.URL.Query().Get("state") != state {
			http.Error(w, "invalid state", http.StatusBadRequest)
			return
		}
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		// 063 契约：回调必须 200 HTML，禁止 302。
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>登录成功，可关闭此窗口。</body></html>")
		select {
		case ch <- result{code: code}:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if openBrowser != nil {
		if err := openBrowser(authorizeURL); err != nil {
			return "", err
		}
	} else {
		if err := openSystemBrowser(authorizeURL); err != nil {
			return "", err
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		return ExchangeCode(waitCtx, base, res.code, redirectURI)
	case <-waitCtx.Done():
		return "", errors.New("内网授权超时")
	}
}

// DeviceSession 设备码模式：用户在浏览器打开 AuthorizeURL 并输入 UserCode。
type DeviceSession struct {
	DeviceCode   string
	UserCode     string
	AuthorizeURL string
	Interval     time.Duration
	ExpiresIn    time.Duration
}

// StartDevice 调 /ai/oauth/device/start 获取设备码。
func StartDevice(ctx context.Context, baseURL string) (*DeviceSession, error) {
	base, err := ValidateBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	raw, err := postJSON(ctx, &http.Client{Timeout: httpTimeout}, base+"/ai/oauth/device/start", map[string]string{})
	if err != nil {
		return nil, err
	}
	var out struct {
		DeviceCode string `json:"deviceCode"`
		UserCode   string `json:"userCode"`
		ExpiresIn  int    `json:"expiresIn"`
		Interval   int    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.DeviceCode == "" || out.UserCode == "" {
		return nil, errors.New("设备码接口返回无效")
	}
	interval := time.Duration(out.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &DeviceSession{
		DeviceCode:   out.DeviceCode,
		UserCode:     out.UserCode,
		AuthorizeURL: base + "/ai/oauth/authorize?mode=device",
		Interval:     interval,
		ExpiresIn:    time.Duration(out.ExpiresIn) * time.Second,
	}, nil
}

// WaitDevice 轮询 /ai/oauth/device/token 直到确认、拒绝或超时。
func WaitDevice(ctx context.Context, baseURL string, session *DeviceSession) (string, error) {
	base, err := ValidateBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	if session == nil || session.DeviceCode == "" {
		return "", errors.New("缺少设备码会话")
	}
	deadline := time.Now().Add(session.ExpiresIn)
	if session.ExpiresIn <= 0 {
		deadline = time.Now().Add(5 * time.Minute)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	client := &http.Client{Timeout: httpTimeout}
	for {
		raw, err := postJSON(ctx, client, base+"/ai/oauth/device/token",
			map[string]string{"deviceCode": session.DeviceCode})
		if err == nil {
			var out struct {
				AccessToken string `json:"accessToken"`
			}
			if json.Unmarshal(raw, &out) == nil && strings.TrimSpace(out.AccessToken) != "" {
				return out.AccessToken, nil
			}
			return "", errors.New("设备码接口未返回 accessToken")
		}
		if strings.Contains(err.Error(), "authorization_pending") {
			select {
			case <-time.After(session.Interval):
				continue
			case <-ctx.Done():
				return "", errors.New("设备码授权超时")
			}
		}
		return "", err
	}
}

// ApplyConfig 把内网授权结果写入客户端配置；只落 PluginIndexToken，不写日志。
func ApplyConfig(cfg *core.Config, baseURL, token string) error {
	base, err := ValidateBaseURL(baseURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("缺少 AGENT Key")
	}
	if cfg == nil {
		return errors.New("配置未加载")
	}
	cfg.UpdateSource = core.UpdateSourceManifest
	cfg.UpdateURL = base + "/ai/client/win7/latest.json"
	cfg.PluginIndexURL = base + "/ai/market/win7/index.json"
	cfg.PluginIndexToken = token
	cfg.OfflineMode = false
	cfg.Normalize()
	return cfg.Save()
}

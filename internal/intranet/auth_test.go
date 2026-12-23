package intranet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"win7harness/internal/core"
)

func TestValidateBaseURLFailClosed(t *testing.T) {
	if _, err := ValidateBaseURL("https://dshdesktop.com"); err == nil {
		t.Fatal("公网源必须拒绝")
	}
	if _, err := ValidateBaseURL("https://github.com/o/r"); err == nil {
		t.Fatal("GitHub 源必须拒绝")
	}
	if _, err := ValidateBaseURL("https://192.168.6.233:8443"); err != nil {
		t.Fatalf("内网 8443 应通过：%v", err)
	}
	if _, err := ValidateBaseURL("http://127.0.0.1:8080"); err != nil {
		t.Fatalf("本机测试地址应通过：%v", err)
	}
}

func oauthServer(t *testing.T) *httptest.Server {
	t.Helper()
	devicePolls := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ai/oauth/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["code"] == "abc" && strings.HasPrefix(body["redirect_uri"], "http://127.0.0.1:") {
				_, _ = io.WriteString(w, `{"accessToken":"sk-intranet","tokenType":"Bearer"}`)
				return
			}
			http.Error(w, "invalid code", http.StatusBadRequest)
		case "/ai/oauth/device/start":
			_, _ = io.WriteString(w, `{"deviceCode":"dc-1","userCode":"AB12CD34","expiresIn":300,"interval":1}`)
		case "/ai/oauth/device/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["deviceCode"] != "dc-1" {
				http.Error(w, "invalid", http.StatusBadRequest)
				return
			}
			devicePolls++
			if devicePolls == 1 {
				http.Error(w, `{"error":"authorization_pending"}`, http.StatusConflict)
				return
			}
			_, _ = io.WriteString(w, `{"accessToken":"sk-intranet"}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestLoopbackLoginAndApplyConfig(t *testing.T) {
	srv := oauthServer(t)
	defer srv.Close()
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())

	token, err := LoginLoopback(context.Background(), srv.URL, func(authorizeURL string) error {
		u, err := url.Parse(authorizeURL)
		if err != nil {
			return err
		}
		redirect := u.Query().Get("redirect_uri")
		state := u.Query().Get("state")
		if !strings.HasPrefix(redirect, "http://127.0.0.1:") || state == "" {
			t.Errorf("authorizeURL 不含 loopback 或 state：%s", authorizeURL)
		}
		go func() {
			resp, err := http.Get(redirect + "?code=abc&state=" + url.QueryEscape(state))
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("loopback 回调应 200 HTML，实际 %d", resp.StatusCode)
				}
				if loc := resp.Header.Get("Location"); loc != "" {
					t.Errorf("loopback 回调禁止 302：%s", loc)
				}
			}
		}()
		return nil
	}, 10*time.Second)
	if err != nil || token != "sk-intranet" {
		t.Fatalf("loopback 登录失败：token=%q err=%v", token, err)
	}

	cfg := core.DefaultConfig()
	if err := ApplyConfig(cfg, srv.URL, token); err != nil {
		t.Fatalf("写配置失败：%v", err)
	}
	if cfg.UpdateSource != core.UpdateSourceManifest ||
		cfg.UpdateURL != srv.URL+"/ai/client/win7/latest.json" ||
		cfg.PluginIndexURL != srv.URL+"/ai/market/win7/index.json" ||
		cfg.PluginIndexToken != "sk-intranet" || cfg.OfflineMode {
		t.Fatalf("配置字段不符：%+v", cfg)
	}
	data, err := os.ReadFile(filepath.Join(core.DataDir(), "config.json"))
	if err != nil || !strings.Contains(string(data), "sk-intranet") {
		t.Fatalf("配置未落盘：%v", err)
	}
}

func TestDeviceLogin(t *testing.T) {
	srv := oauthServer(t)
	defer srv.Close()
	session, err := StartDevice(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if session.UserCode != "AB12CD34" || !strings.Contains(session.AuthorizeURL, "mode=device") {
		t.Fatalf("设备码会话异常：%+v", session)
	}
	session.Interval = 10 * time.Millisecond
	token, err := WaitDevice(context.Background(), srv.URL, session)
	if err != nil || token != "sk-intranet" {
		t.Fatalf("设备码轮询失败：token=%q err=%v", token, err)
	}
}

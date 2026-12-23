package webchat

import (
	"context"
	"fmt"
	"strings"
	"time"

	"win7harness/internal/core"
	"win7harness/internal/intranet"
)

// intranetLogin 供 webchat 前端调用：mode=loopback（同步）或 device（返回设备码后异步轮询）。
// 不把 AGENT Key 写入日志或 dispatch 事件。
func (b *Backend) intranetLogin(baseURL string, mode string) (map[string]interface{}, error) {
	if b == nil || b.cfg == nil {
		return nil, fmt.Errorf("配置未加载")
	}
	if _, err := intranet.ValidateBaseURL(baseURL); err != nil {
		return nil, err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "device" {
		session, err := intranet.StartDevice(context.Background(), baseURL)
		if err != nil {
			return nil, err
		}
		go func() {
			token, err := intranet.WaitDevice(context.Background(), baseURL, session)
			if err != nil {
				b.dispatch("intranetLoginError", map[string]interface{}{"message": err.Error()})
				return
			}
			if err := b.applyIntranetConfig(baseURL, token); err != nil {
				b.dispatch("intranetLoginError", map[string]interface{}{"message": err.Error()})
				return
			}
			b.dispatch("intranetLoginDone", map[string]interface{}{"ok": true})
		}()
		return map[string]interface{}{
			"mode":         "device",
			"deviceCode":   session.DeviceCode,
			"userCode":     session.UserCode,
			"authorizeURL": session.AuthorizeURL,
			"interval":     int(session.Interval.Seconds()),
			"expiresIn":    int(session.ExpiresIn.Seconds()),
		}, nil
	}
	if mode != "" && mode != "loopback" {
		return nil, fmt.Errorf("未知内网登录模式：%s", mode)
	}
	token, err := intranet.LoginLoopback(context.Background(), baseURL, nil, 3*time.Minute)
	if err != nil {
		return nil, err
	}
	if err := b.applyIntranetConfig(baseURL, token); err != nil {
		return nil, err
	}
	return map[string]interface{}{"ok": true, "mode": "loopback"}, nil
}

func (b *Backend) applyIntranetConfig(baseURL, token string) error {
	b.pluginMu.Lock()
	defer b.pluginMu.Unlock()
	if err := intranet.ApplyConfig(b.cfg, baseURL, token); err != nil {
		return err
	}
	core.PublishConfig(b.cfg)
	return nil
}

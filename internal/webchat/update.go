//go:build windows

package webchat

import (
	"archive/zip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"win7harness/internal/core"
	"win7harness/internal/update"
	"win7harness/internal/win32"
)

// scheduleUpdateHealth 在新进程启动后写入更新健康标记。
// 替换脚本会在启动新版本前删掉旧标记；这里延迟几秒再写，
// 让“窗口已创建、页面已加载、引擎已初始化”成为健康条件。
func scheduleUpdateHealth(delay time.Duration) {
	time.AfterFunc(delay, func() {
		if err := update.MarkUpdateHealthy(); err != nil {
			core.Logf("webchat: 更新健康标记写入失败: %v", err)
		}
	})
}

func (b *Backend) loadUpdate() (*update.UpdateCheck, bool, error) {
	if b.cfg == nil {
		return nil, false, errors.New("配置未加载")
	}
	return update.CheckUpdateAny(core.Version, b.cfg.UpdateSource, b.cfg.UpdateRepo, b.cfg.UpdateURL, update.HTTPFetcher)
}

func (b *Backend) stagedUpdatePath() string {
	b.updateMu.Lock()
	defer b.updateMu.Unlock()
	if strings.TrimSpace(b.stagedUpdate) != "" {
		if _, err := os.Stat(b.stagedUpdate); err == nil {
			return b.stagedUpdate
		}
	}
	if p := update.PendingUpdateExe(update.UpdatesDir()); p != "" {
		if _, err := os.Stat(p); err == nil {
			b.stagedUpdate = p
			return p
		}
	}
	return ""
}

func (b *Backend) checkUpdate() map[string]interface{} {
	if b.cfg != nil && b.cfg.OfflineMode {
		return map[string]interface{}{
			"newer":                false,
			"offline":              true,
			"error":                "当前处于纯内网/离线模式，已跳过联网检查更新；可导入本地更新包手动升级",
			"version":              "",
			"notes":                "",
			"page_url":             "",
			"staged":               b.stagedUpdatePath() != "",
			"install_dir_writable": update.InstallDirWritable(),
		}
	}
	uc, newer, err := b.loadUpdate()
	out := map[string]interface{}{
		"newer":                newer,
		"error":                "",
		"version":              "",
		"notes":                "",
		"page_url":             "",
		"staged":               false,
		"install_dir_writable": update.InstallDirWritable(),
	}
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	b.updateMu.Lock()
	b.lastUpdate = uc
	b.updateMu.Unlock()
	if uc != nil {
		out["version"] = uc.Version
		out["notes"] = uc.Notes
		out["page_url"] = uc.PageURL
	}
	out["staged"] = b.stagedUpdatePath() != ""
	return out
}

func (b *Backend) downloadUpdate() (map[string]interface{}, error) {
	uc, newer, err := b.loadUpdate()
	if err != nil {
		return nil, err
	}
	if !newer || uc == nil {
		return nil, errors.New("当前已经是最新版本")
	}
	if !update.InstallDirWritable() {
		return nil, errors.New("当前程序目录不可写（通常是“所有用户”安装或只读介质）；请使用新版安装包升级")
	}
	f := uc.File
	if strings.TrimSpace(f.URL) == "" || strings.TrimSpace(f.SHA256) == "" {
		return nil, errors.New("更新源没有当前架构的安装包或 SHA256")
	}
	dir := update.UpdatesDir()
	if err := update.PrepareUpdate(dir); err != nil {
		return nil, err
	}
	// 清单用 HTTPFetcher（1MB/30s）不能下真安装包；传 nil 使用 DownloadUpdate 默认抓取（5 分钟/200MB）。
	newExe, err := update.DownloadUpdate(f, core.RuntimeArch(), nil)
	if err != nil {
		return nil, err
	}
	if want := update.ExeArchOfSelf(); want != "" {
		if err := update.CheckUpdateArch(newExe, want); err != nil {
			return nil, err
		}
	}
	if err := update.StageUpdate(dir, newExe); err != nil {
		return nil, err
	}
	b.updateMu.Lock()
	b.lastUpdate = uc
	b.stagedUpdate = newExe
	b.updateMu.Unlock()
	core.Logf("webchat: update staged version=%s path=%s", uc.Version, newExe)
	return map[string]interface{}{
		"ready":   true,
		"version": uc.Version,
		"path":    newExe,
		"notes":   uc.Notes,
	}, nil
}

func (b *Backend) installUpdate() (map[string]interface{}, error) {
	if b.eng != nil && b.eng.Running() {
		return nil, errors.New("正在生成，先停止当前任务再安装更新")
	}
	if !update.InstallDirWritable() {
		return nil, errors.New("当前程序目录不可写；请使用新版安装包升级")
	}
	newExe := b.stagedUpdatePath()
	if newExe == "" {
		return nil, errors.New("没有已下载的更新包，请先下载更新")
	}
	want := update.ExeArchOfSelf()
	if want == "" {
		want = core.RuntimeArch()
	}
	if err := update.CheckUpdateArch(newExe, want); err != nil {
		return nil, err
	}
	exe, err := update.SelfExePath()
	if err != nil {
		return nil, err
	}
	script, err := update.WriteApplyScript(update.UpdatesDir(), update.ApplyScript(exe, newExe, true))
	if err != nil {
		return nil, err
	}
	if err := update.LaunchApply(script); err != nil {
		return nil, err
	}
	core.Logf("webchat: update installer launched: %s", script)
	// Let the binding return before closing the WebView window. The apply
	// script waits for this process to exit, replaces the exe and relaunches.
	core.SafeGo("webchat:update-quit", func() {
		time.Sleep(700 * time.Millisecond)
		b.requestExit()
	})
	return map[string]interface{}{"installing": true, "script": script}, nil
}

// importLocalUpdate lets intranet/offline users select a local .exe or .zip release package and stages it for installUpdate.
func (b *Backend) importLocalUpdate() (map[string]interface{}, error) {
	var hwnd win32.HWND
	if b.w != nil {
		hwnd = win32.HWND(uintptr(b.w.Window()))
	}
	picked := strings.TrimSpace(win32.OpenUpdatePackageDialog(hwnd, "选择本地更新包 (.exe 或 .zip)"))
	if picked == "" {
		return map[string]interface{}{"canceled": true}, nil
	}
	want := update.ExeArchOfSelf()
	if want == "" {
		want = core.RuntimeArch()
	}
	dir := update.UpdatesDir()
	if err := update.PrepareUpdate(dir); err != nil {
		return nil, err
	}
	candidate := picked
	ext := strings.ToLower(filepath.Ext(picked))
	switch ext {
	case ".exe":
		// use directly
	case ".zip":
		extracted, err := extractExeFromUpdateZip(picked, dir, want)
		if err != nil {
			return nil, err
		}
		candidate = extracted
	default:
		return nil, errors.New("仅支持 .exe 或 .zip 格式的更新包")
	}
	if err := update.CheckUpdateArch(candidate, want); err != nil {
		return nil, err
	}
	if err := update.StageUpdate(dir, candidate); err != nil {
		return nil, err
	}
	staged := update.PendingUpdateExe(dir)
	if staged == "" {
		staged = filepath.Join(dir, "WIN7Harness.exe.new")
	}
	b.updateMu.Lock()
	b.stagedUpdate = staged
	b.updateMu.Unlock()
	return map[string]interface{}{
		"staged": true,
		"path":   staged,
		"file":   filepath.Base(picked),
	}, nil
}

func extractExeFromUpdateZip(zipPath, outDir, wantArch string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	wantName := "win7harness-" + strings.ToLower(wantArch) + ".exe"
	var chosen *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := strings.ToLower(filepath.Base(f.Name))
		if base == wantName {
			chosen = f
			break
		}
		if chosen == nil && strings.HasSuffix(base, ".exe") && strings.Contains(base, "win7harness") {
			chosen = f
		}
	}
	if chosen == nil {
		return "", errors.New("压缩包中未找到匹配的 WIN7Harness 可执行文件")
	}
	rc, err := chosen.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	dstPath := filepath.Join(outDir, "local-import-"+filepath.Base(chosen.Name))
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(out, io.LimitReader(rc, 256<<20))
	closeErr := out.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return dstPath, nil
}

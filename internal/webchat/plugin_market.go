//go:build windows

package webchat

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"win7harness/internal/core"
	"win7harness/pkg/plugin"
)

const (
	pluginMarketDownloadMax     = plugin.MaxZipTotalBytes
	pluginMarketDownloadTimeout = 10 * time.Minute
)

// pluginMarketCached 返回缓存索引的只读视图，不发起网络请求。
func (b *Backend) pluginMarketCached() map[string]interface{} {
	if b == nil || b.cfg == nil {
		return b.pluginMarketView(nil, plugin.IndexStatus{}, nil, "")
	}
	keys := plugin.TrustedIndexKeys(b.cfg)
	c, err := plugin.LoadVerifiedCachedIndex(keys, false)
	if err != nil {
		st := plugin.IndexStatus{}
		if c != nil {
			st = plugin.IndexStatusFromCached(c)
		}
		return b.pluginMarketView(nil, st, []string{err.Error()}, "")
	}
	if c == nil {
		return b.pluginMarketView(nil, plugin.IndexStatus{}, nil, "")
	}
	return b.pluginMarketView(c.Index, plugin.IndexStatusFromCached(c), c.Warnings, c.Meta.URL)
}

// pluginMarketView 把索引条目与已安装状态合并成前端视图。
func (b *Backend) pluginMarketView(idx *plugin.Index, st plugin.IndexStatus, warnings []string, sourceURL string) map[string]interface{} {
	var installed []core.PluginConfig
	var rawURL, keysText string
	if b != nil && b.cfg != nil {
		b.pluginMu.RLock()
		installed = append([]core.PluginConfig(nil), b.cfg.Plugins...)
		b.pluginMu.RUnlock()
		rawURL = strings.TrimSpace(b.cfg.PluginIndexURL)
		keysText = formatIndexKeysText(b.cfg.PluginIndexKeys)
	}
	if rawURL == "" {
		rawURL = strings.TrimSpace(plugin.DefaultIndexURL)
	}

	items := make([]map[string]interface{}, 0)
	if idx != nil {
		for _, p := range idx.Plugins {
			item := map[string]interface{}{
				"id": p.ID, "name": p.Name, "summary": p.Summary,
				"author": p.Author, "homepage": p.Homepage, "tags": p.Tags,
				"installed": false, "installed_version": "", "enabled": false,
				"update": false, "compatible": false,
			}
			if e, ok := b.pluginErrorFor(p.ID); ok {
				item["last_error"] = e.Message
				item["last_error_stage"] = e.Stage
				item["last_error_at"] = e.At
			}
			compatible := false
			var selected plugin.IndexVersion
			if latest, ok := plugin.SelectCompatibleVersion(idx, p.ID, "*"); ok {
				compatible = true
				selected = latest
				item["latest"] = latest.Version
				item["min_app"] = latest.MinAppVersion
				item["size"] = latest.Size
				item["permissions"] = latest.Permissions
				item["permission_summary"] = plugin.PermissionSummary(latest.Permissions)
				item["permission_details"] = plugin.PermissionInfos(latest.Permissions)
				item["dependency_summary"] = dependencySummary(latest.Dependencies)
			} else if any, ok := plugin.SelectVersion(idx, p.ID, "*"); ok {
				selected = any
				item["latest"] = any.Version
				item["min_app"] = any.MinAppVersion
				item["permissions"] = any.Permissions
				item["permission_summary"] = plugin.PermissionSummary(any.Permissions)
				item["permission_details"] = plugin.PermissionInfos(any.Permissions)
				item["dependency_summary"] = dependencySummary(any.Dependencies)
			}
			// 全部版本都被 yank 的插件不再出现在市场里。
			if selected.Version == "" {
				continue
			}
			item["compatible"] = compatible
			if selected.Version != "" {
				root := &plugin.Manifest{ID: p.ID, Version: selected.Version, Dependencies: selected.Dependencies}
				cfgSnapshot := &core.Config{Plugins: installed}
				depIssues := plugin.CheckManifestDependenciesFrom(cfgSnapshot, root, sourceURL)
				if _, isInstalled := findInstalledPlugin(installed, p.ID); isInstalled {
					depIssues = append(depIssues, plugin.CheckDependentsForVersion(cfgSnapshot, p.ID, selected.Version)...)
				}
				item["dependency_issues"] = depIssues
			}
			if rec, ok := findInstalledPlugin(installed, p.ID); ok {
				item["installed"] = true
				item["installed_version"] = rec.Version
				item["enabled"] = rec.Enabled
				if latest, ok := item["latest"].(string); ok && latest != "" {
					item["update"] = plugin.CompareVersions(latest, rec.Version) > 0
				}
			}
			items = append(items, item)
		}
	}

	warning := st.Warning
	for _, w := range warnings {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if warning != "" {
			warning += "；"
		}
		warning += w
	}
	status := indexStatusMap(st)
	status["warning"] = warning
	return map[string]interface{}{
		"plugins":     items,
		"status":      status,
		"url":         rawURL,
		"default_url": plugin.DefaultIndexURL,
		"keys":        keysText,
		"configured":  rawURL != "",
	}
}

func indexStatusMap(st plugin.IndexStatus) map[string]interface{} {
	fetched := ""
	if !st.FetchedAt.IsZero() {
		fetched = st.FetchedAt.Format("01-02 15:04")
	}
	return map[string]interface{}{
		"url": st.URL, "fetched_at": fetched, "from_cache": st.FromCache,
		"stale": st.Stale, "offline": st.Offline, "verified": st.Verified,
		"key_id": st.KeyID, "count": st.Count, "warning": st.Warning,
	}
}

// pluginMarketRefresh 异步检查索引；完成后通过 pluginMarketChanged 事件回传。
func (b *Backend) pluginMarketRefresh() (map[string]interface{}, error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	if !b.marketBusy.CompareAndSwap(false, true) {
		return nil, errors.New("正在检查市场，请稍候")
	}
	cfg := b.cfg.Clone()
	keys := plugin.TrustedIndexKeys(cfg)
	target := strings.TrimSpace(cfg.PluginIndexURL)
	if target == "" {
		target = strings.TrimSpace(plugin.DefaultIndexURL)
	}
	if target == "" {
		b.marketBusy.Store(false)
		return nil, errors.New("未配置插件索引地址")
	}
	core.SafeGo("webchat:plugin-market-refresh", func() {
		defer b.marketBusy.Store(false)
		opts := plugin.DefaultIndexOptions()
		opts.Keys = keys
		targets := []string{target}
		// 官方默认源走多镜像优先、直连兜底；私有源不把地址发给第三方镜像。
		if target == strings.TrimSpace(plugin.DefaultIndexURL) {
			mirrors := make([]string, 0, len(core.GitHubMirrorPrefixes))
			if mirror := strings.TrimSpace(plugin.DefaultIndexMirrorURL); mirror != "" && mirror != target {
				mirrors = append(mirrors, mirror)
			}
			for _, cand := range core.GitHubMirrorCandidates(target) {
				if cand == target {
					continue
				}
				dup := false
				for _, existing := range mirrors {
					if existing == cand {
						dup = true
						break
					}
				}
				if !dup {
					mirrors = append(mirrors, cand)
				}
			}
			if len(mirrors) > 0 {
				targets = append(mirrors, target)
			}
		}
		var idx *plugin.Index
		var st plugin.IndexStatus
		var err error
		for _, u := range targets {
			opts.URL = u
			idx, st, err = plugin.FetchIndex(context.Background(), cfg, opts)
			if err == nil {
				break
			}
		}
		if err != nil {
			err = plugin.NewError(plugin.StageDownload, "", "", "index", err)
			b.dispatch("pluginMarketChanged", map[string]interface{}{
				"ok": false, "error": err.Error(), "market": b.pluginMarketCached(),
			})
			return
		}
		b.dispatch("pluginMarketChanged", map[string]interface{}{
			"ok": true, "market": b.pluginMarketView(idx, st, nil, st.URL),
		})
	})
	return map[string]interface{}{"started": true}, nil
}

// pluginIndexSave 保存索引地址与私有源公钥。
func (b *Backend) pluginIndexSave(rawURL, keysText string) (map[string]interface{}, error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, errors.New("索引地址必须是 http(s) URL")
		}
	}
	keys, err := parseIndexKeysText(keysText)
	if err != nil {
		return nil, err
	}
	b.pluginMu.Lock()
	oldURL, oldKeys := b.cfg.PluginIndexURL, b.cfg.PluginIndexKeys
	b.cfg.PluginIndexURL = rawURL
	b.cfg.PluginIndexKeys = keys
	err = b.cfg.Save()
	if err != nil {
		b.cfg.PluginIndexURL, b.cfg.PluginIndexKeys = oldURL, oldKeys
	}
	b.pluginMu.Unlock()
	if err != nil {
		return nil, err
	}
	core.PublishConfig(b.cfg)
	return b.pluginMarketCached(), nil
}

// pluginIndexReset 恢复构建默认索引地址；私有源公钥保留。
func (b *Backend) pluginIndexReset() (map[string]interface{}, error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	b.pluginMu.Lock()
	old := b.cfg.PluginIndexURL
	b.cfg.PluginIndexURL = plugin.DefaultIndexURL
	err := b.cfg.Save()
	if err != nil {
		b.cfg.PluginIndexURL = old
	}
	b.pluginMu.Unlock()
	if err != nil {
		return nil, err
	}
	core.PublishConfig(b.cfg)
	return b.pluginMarketCached(), nil
}

// pluginMarketPreview 返回市场安装确认数据；只读，不下载。
func (b *Backend) pluginMarketPreview(id, version string) (map[string]interface{}, error) {
	c, err := b.loadMarketIndex()
	if err != nil {
		return nil, err
	}
	p, v, ok := findIndexVersion(c.Index, id, version)
	if !ok {
		return nil, errors.New("索引中没有该版本")
	}
	if !v.Compatible() {
		return nil, fmt.Errorf("需要 WIN7 Harness >= %s，当前 %s", v.MinAppVersion, core.Version)
	}
	root := &plugin.Manifest{ID: p.ID, Version: v.Version, Dependencies: v.Dependencies}
	b.pluginMu.RLock()
	rec, installed := findInstalledPlugin(b.cfg.Plugins, id)
	depIssues := plugin.CheckManifestDependenciesFrom(b.cfg, root, c.Meta.URL)
	update := false
	currentVersion := ""
	var versionErr error
	var added []string
	if installed {
		currentVersion = rec.Version
		switch cmp := plugin.CompareVersions(v.Version, rec.Version); {
		case cmp == 0:
			versionErr = errors.New("该版本已安装")
		case cmp < 0:
			versionErr = fmt.Errorf("版本未提升（当前 %s，新版本 %s）", rec.Version, v.Version)
		default:
			update = true
			depIssues = append(depIssues, plugin.CheckDependentsForVersion(b.cfg, id, v.Version)...)
			added = plugin.PermissionDiff(plugin.ConsentedFor(rec), v.Permissions)
		}
	}
	b.pluginMu.RUnlock()
	if versionErr != nil {
		return nil, versionErr
	}
	warning := "市场安装会校验整包 SHA256 与作者签名；插件仍以当前用户权限运行，不是沙箱；外部运行时将在下载后检测。"
	if update {
		warning = fmt.Sprintf("将从 %s 升级到 %s，并保留上一版用于回滚；%s", rec.Version, v.Version, warning)
	}
	view := map[string]interface{}{
		"id": p.ID, "name": p.Name, "version": v.Version, "author": p.Author,
		"summary": p.Summary, "size": v.Size, "sha256": v.SHA256, "min_app": v.MinAppVersion,
		"permissions":        plugin.PermissionInfos(v.Permissions),
		"permission_summary": plugin.PermissionSummary(v.Permissions),
		"dependency_summary": dependencySummary(v.Dependencies),
		"dependency_issues":  depIssues,
		"update":             update,
		"current_version":    currentVersion,
		"warning":            warning,
	}
	if len(added) > 0 {
		view["permission_added"] = plugin.PermissionInfos(added)
		view["permission_added_summary"] = plugin.PermissionSummary(added)
	}
	return view, nil
}

// pluginMarketInstall 异步下载、校验并安装市场插件。
func (b *Backend) pluginMarketInstall(id, version string) (map[string]interface{}, error) {
	return b.pluginMarketInstallWith(id, version, false)
}

// pluginMarketInstallConfirmed 用于用户已在预览里确认新版本新增权限的升级。
func (b *Backend) pluginMarketInstallConfirmed(id, version string) (map[string]interface{}, error) {
	return b.pluginMarketInstallWith(id, version, true)
}

func (b *Backend) pluginMarketInstallWith(id, version string, allowExpansion bool) (out map[string]interface{}, err error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	defer func() {
		if err != nil {
			b.recordPluginError(id, err)
		}
	}()
	c, err := b.loadMarketIndex()
	if err != nil {
		return nil, err
	}
	var p plugin.IndexPlugin
	var v plugin.IndexVersion
	var ok bool
	if strings.TrimSpace(version) == "" {
		p, ok = plugin.FindIndexPlugin(c.Index, id)
		if !ok {
			return nil, errors.New("索引中没有该插件")
		}
		v, ok = plugin.SelectCompatibleVersion(c.Index, id, "*")
		if !ok {
			return nil, errors.New("没有兼容当前 Harness 的版本")
		}
	} else {
		p, v, ok = plugin.FindIndexVersion(c.Index, id, version)
		if !ok {
			return nil, errors.New("索引中没有该版本")
		}
	}
	if !v.Compatible() {
		return nil, fmt.Errorf("需要 WIN7 Harness >= %s，当前 %s", v.MinAppVersion, core.Version)
	}
	root := &plugin.Manifest{ID: p.ID, Version: v.Version, Dependencies: v.Dependencies}
	upgrade := false
	b.pluginMu.RLock()
	rec, installed := findInstalledPlugin(b.cfg.Plugins, id)
	depIssues := plugin.CheckManifestDependenciesFrom(b.cfg, root, c.Meta.URL)
	var versionErr error
	if installed {
		switch cmp := plugin.CompareVersions(v.Version, rec.Version); {
		case cmp == 0:
			versionErr = errors.New("该版本已安装")
		case cmp < 0:
			versionErr = fmt.Errorf("版本未提升（当前 %s，新版本 %s）", rec.Version, v.Version)
		default:
			upgrade = true
			depIssues = append(depIssues, plugin.CheckDependentsForVersion(b.cfg, id, v.Version)...)
		}
	}
	b.pluginMu.RUnlock()
	if versionErr != nil {
		return nil, versionErr
	}
	if len(depIssues) > 0 {
		return nil, fmt.Errorf("依赖不满足：%s", strings.Join(depIssues, "；"))
	}
	if upgrade {
		if ok, reason := b.pluginLifecycleAllowed(); !ok {
			return nil, errors.New(reason)
		}
	}
	if !b.pluginInstallBusy.CompareAndSwap(false, true) {
		return nil, errors.New("已有插件正在安装")
	}
	cfg := b.cfg.Clone()
	if cfg.OfflineMode {
		b.pluginInstallBusy.Store(false)
		return nil, errors.New("离线模式：不下载插件")
	}
	core.SafeGo("webchat:plugin-market-install", func() {
		defer b.pluginInstallBusy.Store(false)
		defer func() {
			if r := recover(); r != nil {
				e := plugin.NewError(plugin.StageInstall, p.ID, v.Version, "install", fmt.Errorf("panic: %v", r))
				b.recordPluginError(p.ID, e)
				b.dispatch("pluginInstallDone", map[string]interface{}{
					"ok": false, "id": p.ID, "version": v.Version, "upgrade": upgrade, "error": e.Error(),
				})
			}
		}()
		b.dispatch("pluginInstallProgress", map[string]interface{}{
			"phase": "download", "id": p.ID, "version": v.Version, "received": 0, "total": v.Size,
		})
		inst, err := b.installMarketPackage(cfg, p, v, upgrade, c.Meta.URL, allowExpansion)
		if err != nil {
			b.recordPluginError(p.ID, err)
			b.dispatch("pluginInstallDone", map[string]interface{}{
				"ok": false, "id": p.ID, "version": v.Version, "upgrade": upgrade, "error": err.Error(),
			})
			return
		}
		b.dispatch("pluginInstallDone", map[string]interface{}{
			"ok": true, "id": p.ID, "version": inst.Manifest.Version, "upgrade": upgrade,
		})
	})
	return map[string]interface{}{"started": true}, nil
}

// pluginMarketInstallDeps 依次安装/启用目标插件缺失的依赖。
// 只做规划好的 install/enable；版本冲突、跨源、环会在规划阶段拒绝。
func (b *Backend) pluginMarketInstallDeps(id, version string) (out map[string]interface{}, err error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	c, err := b.loadMarketIndex()
	if err != nil {
		return nil, err
	}
	plan := plugin.PlanDependencyInstall(b.cfg, c.Index, id, version, c.Meta.URL)
	if len(plan.Issues) > 0 {
		return nil, fmt.Errorf("依赖无法自动安装：%s", strings.Join(plan.Issues, "；"))
	}
	if len(plan.Steps) == 0 {
		return map[string]interface{}{"started": false, "message": "依赖已满足"}, nil
	}
	if ok, reason := b.pluginLifecycleAllowed(); !ok {
		return nil, errors.New(reason)
	}
	if !b.pluginInstallBusy.CompareAndSwap(false, true) {
		return nil, errors.New("已有插件正在安装")
	}
	core.SafeGo("webchat:plugin-market-install-deps", func() {
		defer b.pluginInstallBusy.Store(false)
		installed := make([]string, 0, len(plan.Steps))
		enabled := make([]string, 0, len(plan.Steps))
		save := func(c *core.Config) error { return c.Save() }
		rollback := func(cause error) {
			for i := len(enabled) - 1; i >= 0; i-- {
				b.pluginMu.Lock()
				e := plugin.SetEnabled(b.cfg, enabled[i], false, save)
				b.pluginMu.Unlock()
				if e != nil {
					core.Logf("webchat: 依赖回滚禁用 %s 失败：%v", enabled[i], e)
				}
			}
			for i := len(installed) - 1; i >= 0; i-- {
				b.pluginMu.Lock()
				e := plugin.Uninstall(b.cfg, installed[i], save)
				b.pluginMu.Unlock()
				if e != nil {
					core.Logf("webchat: 依赖回滚卸载 %s 失败：%v", installed[i], e)
				}
			}
			core.PublishConfig(b.cfg)
			b.bootMCP(false)
			b.restartActiveEngine()
			b.dispatch("pluginInstallDone", map[string]interface{}{
				"ok": false, "deps": true, "id": id, "version": version, "error": cause.Error(),
			})
		}
		for _, step := range plan.Steps {
			switch step.Action {
			case plugin.DependencyInstallAction:
				p, v, ok := findIndexVersion(c.Index, step.ID, step.Version)
				if !ok {
					rollback(fmt.Errorf("索引中没有 %s %s", step.ID, step.Version))
					return
				}
				b.dispatch("pluginInstallProgress", map[string]interface{}{
					"phase": "deps", "id": p.ID, "version": v.Version, "received": 0, "total": v.Size,
				})
				if _, e := b.installMarketPackage(b.cfg, p, v, false, c.Meta.URL, false); e != nil {
					rollback(e)
					return
				}
				installed = append(installed, step.ID)
			case plugin.DependencyEnableAction:
				b.pluginMu.Lock()
				rec, ok := plugin.Find(b.cfg, step.ID)
				wasEnabled := ok && rec.Enabled
				var e error
				if ok && !wasEnabled {
					e = plugin.SetEnabled(b.cfg, step.ID, true, save)
				}
				b.pluginMu.Unlock()
				if e != nil {
					rollback(e)
					return
				}
				if ok && !wasEnabled {
					enabled = append(enabled, step.ID)
				}
			}
		}
		core.PublishConfig(b.cfg)
		b.bootMCP(true)
		b.restartActiveEngine()
		b.dispatch("pluginInstallDone", map[string]interface{}{
			"ok": true, "deps": true, "id": id, "version": version,
		})
	})
	return map[string]interface{}{"started": true}, nil
}

func (b *Backend) loadMarketIndex() (*plugin.CachedIndex, error) {
	if b == nil || b.cfg == nil {
		return nil, errors.New("配置未加载")
	}
	keys := plugin.TrustedIndexKeys(b.cfg)
	c, err := plugin.LoadVerifiedCachedIndex(keys, false)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("还没有索引缓存，请先检查市场")
	}
	return c, nil
}

func findIndexVersion(idx *plugin.Index, id, version string) (plugin.IndexPlugin, plugin.IndexVersion, bool) {
	id = strings.TrimSpace(id)
	version = strings.TrimSpace(version)
	if version == "" {
		p, ok := plugin.FindIndexPlugin(idx, id)
		if !ok {
			return plugin.IndexPlugin{}, plugin.IndexVersion{}, false
		}
		v, ok := plugin.SelectCompatibleVersion(idx, id, "*")
		if !ok {
			return plugin.IndexPlugin{}, plugin.IndexVersion{}, false
		}
		return p, v, true
	}
	return plugin.FindIndexVersion(idx, id, version)
}

func dependencySummary(deps []plugin.Dependency) string {
	parts := make([]string, 0, len(deps))
	for _, d := range deps {
		parts = append(parts, d.ID+" "+d.Version)
	}
	return strings.Join(parts, "、")
}

// pluginMarketFirstAttemptTimeout 是首选下载源（镜像站）的等待上限：
// 它卡住时尽快回退到原始 GitHub 地址，而不是让用户等满整个下载超时。
const pluginMarketFirstAttemptTimeout = 3 * time.Minute

// fetchMarketPackage 依次尝试多镜像地址与原始 GitHub 地址，
// 返回写入的字节数与整包 SHA256。
func (b *Backend) fetchMarketPackage(tmp *os.File, p plugin.IndexPlugin, v plugin.IndexVersion) (int64, string, error) {
	urls := plugin.MirrorDownloadURLs(v.Download)
	if len(urls) == 0 {
		urls = []string{v.Download}
	}
	var lastErr error
	for i, u := range urls {
		timeout := pluginMarketDownloadTimeout
		if i < len(urls)-1 {
			timeout = pluginMarketFirstAttemptTimeout
		}
		n, got, err := b.downloadMarketPackage(tmp, u, p, v, timeout)
		if err == nil {
			return n, got, nil
		}
		lastErr = err
		core.Logf("webchat: 下载插件 %s %s 失败（%s）：%v", p.ID, v.Version, u, err)
	}
	return 0, "", lastErr
}

// downloadMarketPackage 从一个地址下载插件包到 tmp，并计算整包哈希。
func (b *Backend) downloadMarketPackage(tmp *os.File, u string, p plugin.IndexPlugin, v plugin.IndexVersion, timeout time.Duration) (int64, string, error) {
	// 上一次尝试可能写了半包，先清空再重下。
	if err := tmp.Truncate(0); err != nil {
		return 0, "", err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	client := core.NetworkHTTPClient(timeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, "", err
	}
	// 仅制品 ZIP 下载带独立 plugin_index_token Bearer；index/sig 仍匿名（D-064-18）。
	if b.cfg != nil {
		if token := strings.TrimSpace(b.cfg.PluginIndexToken); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("下载失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	total := resp.ContentLength
	if total > pluginMarketDownloadMax {
		return 0, "", fmt.Errorf("插件包超过 %d MB 上限", pluginMarketDownloadMax>>20)
	}
	h := sha256.New()
	pw := &marketProgressWriter{
		w: io.MultiWriter(tmp, h), total: total,
		cb: func(sent, total int64) {
			b.dispatch("pluginInstallProgress", map[string]interface{}{
				"phase": "download", "id": p.ID, "version": v.Version,
				"received": sent, "total": total,
			})
		},
	}
	n, err := io.Copy(pw, io.LimitReader(resp.Body, pluginMarketDownloadMax+1))
	if err != nil {
		return n, "", fmt.Errorf("下载失败：%w", err)
	}
	if n > pluginMarketDownloadMax {
		return n, "", fmt.Errorf("插件包超过 %d MB 上限", pluginMarketDownloadMax>>20)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func findInstalledPlugin(list []core.PluginConfig, id string) (core.PluginConfig, bool) {
	id = strings.TrimSpace(id)
	for _, p := range list {
		if p.ID == id {
			return p, true
		}
	}
	return core.PluginConfig{}, false
}

func (b *Backend) installMarketPackage(cfg *core.Config, p plugin.IndexPlugin, v plugin.IndexVersion, upgrade bool, sourceURL string, allowExpansion bool) (*plugin.Installed, error) {
	if cfg != nil && cfg.OfflineMode {
		return nil, plugin.NewError(plugin.StageDownload, p.ID, v.Version, "download", errors.New("离线模式：不下载插件"))
	}
	if err := plugin.EnsureDirs(); err != nil {
		return nil, plugin.NewError(plugin.StageExtract, p.ID, v.Version, "extract", err)
	}
	tmp, err := os.CreateTemp(plugin.TmpDir(), "market-"+p.ID+"-")
	if err != nil {
		return nil, plugin.NewError(plugin.StageExtract, p.ID, v.Version, "extract", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	n, got, dlErr := b.fetchMarketPackage(tmp, p, v)
	closeErr := tmp.Close()
	if dlErr != nil {
		return nil, plugin.NewError(plugin.StageDownload, p.ID, v.Version, "download", dlErr)
	}
	if closeErr != nil {
		return nil, plugin.NewError(plugin.StageDownload, p.ID, v.Version, "download", closeErr)
	}
	if n > pluginMarketDownloadMax {
		return nil, plugin.NewError(plugin.StageDownload, p.ID, v.Version, "download",
			fmt.Errorf("插件包超过 %d MB 上限", pluginMarketDownloadMax>>20))
	}
	if !strings.EqualFold(got, v.SHA256) {
		return nil, plugin.NewError(plugin.StageVerify, p.ID, v.Version, "package-hash",
			fmt.Errorf("整包哈希不匹配：期望 %s，实际 %s", v.SHA256, got))
	}
	pv, err := plugin.PreviewArchive(tmpPath)
	if err != nil {
		return nil, plugin.NewError(plugin.StageVerify, p.ID, v.Version, "preview", err)
	}
	if pv.ID != p.ID || pv.Version != v.Version {
		return nil, plugin.NewError(plugin.StageVerify, p.ID, v.Version, "preview",
			fmt.Errorf("索引与插件包不一致：%s %s", pv.ID, pv.Version))
	}

	if upgrade {
		if ok, reason := b.pluginLifecycleAllowed(); !ok {
			return nil, plugin.NewError(plugin.StageInstall, p.ID, v.Version, "upgrade", errors.New(reason))
		}
	}
	opts := plugin.InstallOptions{
		Source: "registry", ExpectedSHA256: v.SHA256,
		ExpectedPubkey: v.AuthorPubkey, RequireSignature: true,
		IndexURL: sourceURL, AllowPermissionExpansion: allowExpansion,
	}
	b.pluginMu.Lock()
	defer b.pluginMu.Unlock()
	var inst *plugin.Installed
	var installErr error
	if upgrade {
		inst, installErr = plugin.UpgradeLocalWithOptions(tmpPath, opts, b.cfg, func(c *core.Config) error { return c.Save() })
	} else {
		inst, installErr = plugin.InstallLocalWithOptions(tmpPath, opts, b.cfg, func(c *core.Config) error { return c.Save() })
	}
	if installErr != nil {
		return nil, installErr
	}
	core.PublishConfig(b.cfg)
	return inst, nil
}

type marketProgressWriter struct {
	w     io.Writer
	total int64
	sent  int64
	last  time.Time
	cb    func(sent, total int64)
}

func (p *marketProgressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.sent += int64(n)
	if p.cb != nil && (p.last.IsZero() || time.Since(p.last) >= 300*time.Millisecond) {
		p.last = time.Now()
		p.cb(p.sent, p.total)
	}
	return n, err
}

func formatIndexKeysText(keys []core.PluginIndexKey) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if strings.TrimSpace(k.KeyID) != "" {
			parts = append(parts, k.KeyID+"="+k.Pubkey)
		}
	}
	return strings.Join(parts, "\n")
}

func parseIndexKeysText(text string) ([]core.PluginIndexKey, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var out []core.PluginIndexKey
	seen := make(map[string]bool)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, pub, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("公钥行格式应为 key_id=BASE64：%s", line)
		}
		id = strings.TrimSpace(id)
		pub = strings.TrimSpace(pub)
		if id == "" || pub == "" {
			return nil, errors.New("公钥行的 key_id/公钥不能为空")
		}
		if strings.EqualFold(id, plugin.OfficialIndexKeyID) {
			return nil, errors.New("official 为保留 key_id")
		}
		low := strings.ToLower(id)
		if seen[low] {
			return nil, fmt.Errorf("公钥 key_id 重复：%s", id)
		}
		if b, err := base64.StdEncoding.DecodeString(pub); err != nil || len(b) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("公钥 %s 必须是 base64 的 32 字节 Ed25519 公钥", id)
		}
		seen[low] = true
		out = append(out, core.PluginIndexKey{KeyID: id, Pubkey: pub})
	}
	return out, nil
}

//go:build windows

// Package webchat is the experimental WebView2 front end for WIN7 Harness.
//
// It deliberately uses the existing agent/engine layer rather than the GDI
// app package: the GDI app is tightly coupled to Canvas input and painting.
// This package is a small controller that can be migrated into a shared
// service layer once the WebView2 UI reaches feature parity.
package webchat

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"win7harness/internal/session"

	webview2 "github.com/jchv/go-webview2"

	"win7harness/internal/agent"
	"win7harness/internal/bootstrap"
	"win7harness/internal/browser"
	"win7harness/internal/core"
	"win7harness/internal/llm"
	"win7harness/internal/remote"
	"win7harness/internal/update"
	"win7harness/internal/win32"
)

const (
	runtimeVersion = "109.0.1518.78"
	appTitle       = "WIN7 Harness"
)

// Options configures the WebView2 host.
type Options struct {
	// RuntimeDir overrides the Fixed Version runtime directory.
	RuntimeDir string
	// Debug enables WebView2 developer tools and default context menus.
	// Keep it false in normal runs.
	Debug bool
}

// Available reports whether a Fixed Version runtime can be found. The main
// executable uses this to prefer the WebView2 UI when the runtime is packaged.
func Available() bool {
	_, err := resolveRuntime()
	return err == nil
}

func windowWidth() uint {
	if work, ok := win32.MonitorWorkAreaAt(0, 0); ok {
		if w := int(work.Right-work.Left) - 40; w > 0 && w < 1280 {
			return uint(w)
		}
	}
	return 1280
}

func windowHeight() uint {
	if work, ok := win32.MonitorWorkAreaAt(0, 0); ok {
		if h := int(work.Bottom-work.Top) - 40; h > 0 && h < 860 {
			return uint(h)
		}
	}
	return 860
}

// Run creates the WebView2 window and blocks until it closes.
func Run(cfg *core.Config, opt Options) int {
	runtimeDir := strings.TrimSpace(opt.RuntimeDir)
	if runtimeDir == "" {
		var err error
		runtimeDir, err = resolveRuntime()
		if err != nil {
			core.Logf("webchat: runtime not found: %v", err)
			win32.MsgBox(0, "WebView2 Fixed Version 109 运行时未找到。\n\n"+err.Error()+
				"\n\n请先运行 scripts\\fetch_webview2.ps1，或把 WebView2\\"+runtimeVersion+
				" 放到程序目录。", appTitle, win32.MB_ICONERROR|win32.MB_OK)
			return 1
		}
	}
	core.Logf("webchat: runtime=%s", runtimeDir)

	dataPath := filepath.Join(core.LocalDataDir(), "webview2")
	if err := os.MkdirAll(dataPath, 0o755); err != nil {
		dataPath = filepath.Join(os.TempDir(), "win7harness-webview2")
		_ = os.MkdirAll(dataPath, 0o755)
	}
	core.Logf("webchat: data=%s", dataPath)

	if cfg.DisableGPU || cfg.VMMode || strings.TrimSpace(os.Getenv("WIN7H_DISABLE_GPU")) == "1" {
		extra := strings.TrimSpace(os.Getenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"))
		if !strings.Contains(extra, "--disable-gpu") {
			if extra != "" {
				extra += " "
			}
			extra += "--disable-gpu"
			_ = os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", extra)
		}
	}

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:                   opt.Debug,
		AutoFocus:               true,
		DataPath:                dataPath,
		BrowserExecutableFolder: runtimeDir,
		WindowOptions: webview2.WindowOptions{
			Title:  appTitle,
			Width:  windowWidth(),
			Height: windowHeight(),
			Center: true,
		},
	})
	if w == nil {
		core.Logf("webchat: NewWithOptions returned nil")
		win32.MsgBox(0, "WebView2 窗口创建失败。\n\n运行时："+runtimeDir, appTitle, win32.MB_ICONERROR|win32.MB_OK)
		return 1
	}
	defer w.Destroy()
	applyWindowIcon(w)
	// 标题栏 X / Alt+F4 改成收进托盘；真正退出走托盘菜单或安装更新。
	mainHWND := win32.HWND(uintptr(w.Window()))
	installCloseToTray(mainHWND)
	onBeforeHide = func(h win32.HWND) { saveWindowGeometry(h, cfg) }
	// 默认普通窗口启动；WIN7H_FULLSCREEN=1 可开启启动即全屏。
	if startFullscreen() {
		if mainHWND != 0 {
			win32.SetFullscreen(mainHWND, true)
			core.Logf("webchat: 启动全屏")
		}
	} else if mainHWND != 0 && cfg.WinW >= 640 && cfg.WinH >= 480 {
		win32.RestoreWindowPlacement(mainHWND, cfg.WinX, cfg.WinY, cfg.WinW, cfg.WinH, cfg.WinMax)
	}

	b := &Backend{
		cfg:        cfg,
		w:          w,
		runtimeDir: runtimeDir,
		workDir:    workDir(cfg),
		store:      newSessionStore(),
	}
	b.autoSelectPluginServices()
	b.bind()
	startTray(win32.HWND(uintptr(w.Window())), b)
	defer stopTray()
	if reportPath := strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_TEST_REPORT")); reportPath != "" {
		_ = w.Bind("testReport", func(payload string) error {
			if err := core.WriteFileAtomic(reportPath, []byte(payload), 0o600); err != nil {
				return err
			}
			// WIN7H_WEBCHAT_PROBE_STAY 是手工验收用的“留在指定页面”开关：
			// 写完后不自动关窗，便于对错误横幅/插件页截图。
			if strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_PROBE_STAY")) == "" {
				go func() {
					time.Sleep(300 * time.Millisecond)
					w.Terminate()
				}()
			}
			return nil
		})
		if strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_PROBE_STAY")) != "" {
			_ = w.Bind("probeStay", func() map[string]string {
				return map[string]string{
					"view": strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_PROBE_VIEW")),
					"url":  strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_PROBE_MARKET_URL")),
					"keys": strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_PROBE_MARKET_KEYS")),
				}
			})
		}
		time.AfterFunc(3*time.Second, func() {
			w.Dispatch(func() { w.Eval(testProbeJS) })
		})
	}
	pages, err := startLocalPageServer(renderIndexHTML())
	if err != nil {
		core.Logf("webchat: 启动本地页面服务失败：%v", err)
		win32.MsgBox(0, "本地界面服务启动失败。\n\n"+err.Error(), appTitle, win32.MB_ICONERROR|win32.MB_OK)
		return 1
	}
	defer pages.Close()
	installNavigationGuard(w, pages.URL(), b.openExternalURL)
	w.Navigate(pages.URL())
	b.initEngine()
	b.syncRemoteSettings()
	// 更新替换脚本会等待这个标记；延迟到窗口/页面/引擎都初始化后再写。
	scheduleUpdateHealth(3 * time.Second)
	if v := strings.TrimSpace(os.Getenv("WIN7H_WEBCHAT_VIEW")); v != "" {
		time.AfterFunc(2*time.Second, func() {
			b.dispatch("showView", v)
		})
	}
	defer func() {
		b.stopStreamCoalescer()
		b.stopScheduler()
		browser.Shutdown()
		if b.eng != nil {
			b.eng.Stop()
		}
		_, _ = b.stopRemote()
		_ = b.saveCurrent()
		saveWindowGeometry(win32.HWND(uintptr(w.Window())), b.cfg)
		win32.ForgetFullscreen(win32.HWND(uintptr(w.Window())))
	}()
	w.Run()
	return 0
}

// sessionRuntime 是一个会话的独立运行时：每个会话都有自己的引擎，
// 切换会话不会 reset 正在运行的引擎，因此多个会话可以同时跑。
type sessionRuntime struct {
	eng   *agent.Engine
	rec   *sessionRecord
	model string
	note  string

	liveMu        sync.Mutex
	liveContent   strings.Builder
	liveReasoning strings.Builder
	liveStatus    string
	lastError     string
	// endSaved 表示 error/budget 事件已即时落盘，OnRunDone 不必重复保存同一份状态。
	endSaved bool

	// 插话排队与幂等（仅内存，应用重启后不保留）：steerMu 保护以下字段。
	steerMu     sync.Mutex
	steerQueue  []queuedSteer
	steerSeen   map[string]bool
	steerOrder  []string
	steerPaused bool

	// 异步落盘单飞：同一次插话只保留一个保存 goroutine，期间再次请求只置 dirty。
	saveMu      sync.Mutex
	saveRunning bool
	saveAgain   bool
}

// maxSteerQueue 是单会话排队消息上限，防止内存队列无界增长。
const maxSteerQueue = 16

// queuedSteer 是一条等待本轮结束后再消费的排队消息。
type queuedSteer struct {
	id   string
	text string
}

func (rt *sessionRuntime) seenSteerID(id string) bool {
	if rt == nil || id == "" {
		return false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	return rt.steerSeen[id]
}

func (rt *sessionRuntime) rememberSteerID(id string) {
	if rt == nil || id == "" {
		return
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	if rt.steerSeen == nil {
		rt.steerSeen = map[string]bool{}
	}
	rt.steerSeen[id] = true
	rt.steerOrder = append(rt.steerOrder, id)
	// 只保留最近 64 个幂等键，避免长期运行内存增长。
	for len(rt.steerOrder) > 64 {
		delete(rt.steerSeen, rt.steerOrder[0])
		rt.steerOrder = rt.steerOrder[1:]
	}
}

// enqueueSteer 入队一条排队消息；超过上限返回 false。
func (rt *sessionRuntime) enqueueSteer(id, text string) bool {
	if rt == nil {
		return false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	if len(rt.steerQueue) >= maxSteerQueue {
		return false
	}
	if strings.TrimSpace(id) == "" {
		id = fmt.Sprintf("q%d", time.Now().UnixNano())
	}
	rt.steerQueue = append(rt.steerQueue, queuedSteer{id: id, text: text})
	return true
}

func (rt *sessionRuntime) pushFrontSteer(item queuedSteer) {
	if rt == nil {
		return
	}
	rt.steerMu.Lock()
	rt.steerQueue = append([]queuedSteer{item}, rt.steerQueue...)
	rt.steerMu.Unlock()
}

func (rt *sessionRuntime) popSteer() (queuedSteer, bool) {
	if rt == nil {
		return queuedSteer{}, false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	if len(rt.steerQueue) == 0 {
		return queuedSteer{}, false
	}
	item := rt.steerQueue[0]
	rt.steerQueue = rt.steerQueue[1:]
	if len(rt.steerQueue) == 0 {
		rt.steerPaused = false
	}
	return item, true
}

// popSteerByID 按 id 取出指定排队消息（供“立即插话”使用）。
func (rt *sessionRuntime) popSteerByID(id string) (queuedSteer, bool) {
	if rt == nil || id == "" {
		return queuedSteer{}, false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	for i, item := range rt.steerQueue {
		if item.id == id {
			rt.steerQueue = append(rt.steerQueue[:i], rt.steerQueue[i+1:]...)
			if len(rt.steerQueue) == 0 {
				rt.steerPaused = false
			}
			return item, true
		}
	}
	return queuedSteer{}, false
}

// removeSteer 删除指定排队消息，返回是否删除成功。
func (rt *sessionRuntime) removeSteer(id string) bool {
	if rt == nil || id == "" {
		return false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	for i, item := range rt.steerQueue {
		if item.id == id {
			rt.steerQueue = append(rt.steerQueue[:i], rt.steerQueue[i+1:]...)
			if len(rt.steerQueue) == 0 {
				rt.steerPaused = false
			}
			return true
		}
	}
	return false
}

// clearSteerQueue 清空排队消息并返回清除条数。
func (rt *sessionRuntime) clearSteerQueue() int {
	if rt == nil {
		return 0
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	n := len(rt.steerQueue)
	rt.steerQueue = nil
	rt.steerPaused = false
	return n
}

// steerQueueView 返回队列快照（供前端队列条渲染）。
func (rt *sessionRuntime) steerQueueView() []map[string]interface{} {
	out := []map[string]interface{}{}
	if rt == nil {
		return out
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	for _, item := range rt.steerQueue {
		out = append(out, map[string]interface{}{"id": item.id, "text": item.text})
	}
	return out
}

func (rt *sessionRuntime) setSteerPaused(v bool) {
	if rt == nil {
		return
	}
	rt.steerMu.Lock()
	rt.steerPaused = v
	rt.steerMu.Unlock()
}

func (rt *sessionRuntime) isSteerPaused() bool {
	if rt == nil {
		return false
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	return rt.steerPaused
}

func (rt *sessionRuntime) queuedSteerCount() int {
	if rt == nil {
		return 0
	}
	rt.steerMu.Lock()
	defer rt.steerMu.Unlock()
	return len(rt.steerQueue)
}

func (e *sessionRuntime) resetLive(clearErr bool) {
	if e == nil {
		return
	}
	e.liveMu.Lock()
	e.liveContent.Reset()
	e.liveReasoning.Reset()
	e.liveStatus = ""
	e.endSaved = false
	if clearErr {
		e.lastError = ""
	}
	e.liveMu.Unlock()
}

func (rt *sessionRuntime) markEndSaved() {
	if rt == nil {
		return
	}
	rt.liveMu.Lock()
	rt.endSaved = true
	rt.liveMu.Unlock()
}

func (rt *sessionRuntime) consumeEndSaved() bool {
	if rt == nil {
		return false
	}
	rt.liveMu.Lock()
	v := rt.endSaved
	rt.endSaved = false
	rt.liveMu.Unlock()
	return v
}

func (rt *sessionRuntime) recordEvent(ev agent.Event) {
	if rt == nil {
		return
	}
	rt.liveMu.Lock()
	switch ev.Kind {
	case "content":
		rt.liveContent.WriteString(ev.Text)
	case "reasoning":
		rt.liveReasoning.WriteString(ev.Text)
	case "status":
		rt.liveStatus = ev.Text
	case "tool_start":
		// 不变量：引擎派发 tool_start 前已把 assistant（含 reasoning）写入 History()，
		// 这里只清在途缓冲，避免实时快照与 History 重复。改动事件顺序必须同步调整，
		// 回归见 TestToolStartClearsLiveReasoningButHistoryKeepsIt。
		rt.liveContent.Reset()
		rt.liveReasoning.Reset()
	case "turn_interrupted", "turn_soft_steered":
		// 截断草稿与插话已写入 History，实时缓冲清空，等新一轮重新累积。
		rt.liveContent.Reset()
		rt.liveReasoning.Reset()
		rt.liveStatus = ""
	case "turn_start":
		rt.liveContent.Reset()
		rt.liveReasoning.Reset()
		rt.liveStatus = ""
		if ev.Steer {
			rt.liveStatus = "已插话，继续生成…"
		}
	case "turn_end":
		rt.liveContent.Reset()
		rt.liveReasoning.Reset()
		rt.liveStatus = ""
		rt.lastError = ""
	case "error", "budget":
		rt.liveContent.Reset()
		rt.liveReasoning.Reset()
		rt.liveStatus = ""
		if strings.TrimSpace(ev.Text) != "" {
			rt.lastError = ev.Text
		}
	}
	rt.liveMu.Unlock()
}

func (rt *sessionRuntime) liveSnapshot(running bool) (content, reasoning, status, lastErr string) {
	if rt == nil {
		return "", "", "", ""
	}
	rt.liveMu.Lock()
	if running {
		content = rt.liveContent.String()
		reasoning = rt.liveReasoning.String()
		status = rt.liveStatus
	} else {
		lastErr = rt.lastError
	}
	rt.liveMu.Unlock()
	return content, reasoning, status, lastErr
}

// Backend bridges the WebView page and the agent engine.
type Backend struct {
	cfg        *core.Config
	w          webview2.WebView
	runtimeDir string
	workDir    string

	eng   *agent.Engine
	model string
	note  string

	store     *sessionStore
	sessionMu sync.Mutex
	session   *sessionRecord

	// 原生选图时记录“会话副本 → 原图路径”，发送时提示模型只读原图、修改副本。
	attachOriginMu sync.Mutex
	attachOrigins  map[string]string

	// 每个会话一个引擎；b.eng/b.session 只是「当前显示」的运行时。
	runtimesMu sync.Mutex
	runtimes   map[string]*sessionRuntime

	// pluginMu 串行化插件配置/目录变更（本地安装、市场安装、启停、卸载），
	// 避免后台下载安装与界面操作同时改 b.cfg.Plugins。
	pluginMu          sync.RWMutex
	pluginInstallBusy atomic.Bool
	marketBusy        atomic.Bool
	pluginErrMu       sync.Mutex
	pluginErrors      map[string]pluginErrorInfo

	confirmMu   sync.Mutex
	confirmCh   chan bool
	confirmTool string
	autoAllow   map[string]bool
	diffMu      sync.Mutex
	diffCh      chan []int

	remoteMu          sync.Mutex
	remote            *remote.Server
	remoteSig         string
	remoteStreamMu    sync.Mutex
	remoteStreamSID   string
	remoteStreamKind  string
	remoteStreamBuf   strings.Builder
	remoteStreamTimer *time.Timer

	updateMu     sync.Mutex
	lastUpdate   *update.UpdateCheck
	stagedUpdate string

	runOnce  sync.Once
	runStore *taskRunStore

	kbOnce  sync.Once
	kbStore *knowledgeStore

	researchOnce sync.Once
	researchDB   *researchStore
	researchBusy atomic.Bool

	schedMu      sync.Mutex
	schedStop    chan struct{}
	schedActive  atomic.Int32
	schedRunMu   sync.Mutex
	schedRunning map[string]bool
	runGate      sync.Mutex

	// 任务运行中保存的设置先暂存，下一次发消息/新建会话时再落地并重建引擎。
	settingsMu      sync.Mutex
	pendingSettings *settingsForm

	// 流式 reasoning/content 合并缓冲：避免逐 token 往 WebView2 发 Eval 拖垮 Win7 软渲染。
	// streamTurn 记录缓冲内容所属的 turn_id，插话时据此精确丢弃旧 turn 的残帧。
	streamMu      sync.Mutex
	streamSID     string
	streamTurn    string
	streamKind    string
	streamBuf     strings.Builder
	streamTimer   *time.Timer
	streamStopped bool
	dispatchFn    func(fn string, v interface{})

	// 插话绑定方法串行化：保证幂等键检查与状态写入原子。
	steerMu sync.Mutex

	// 持久化失败提示的节流：磁盘满/权限错误时每个保存点都弹 toast 会淹没界面。
	persistMu   sync.Mutex
	persistWarn time.Time
}

func (b *Backend) bind() {
	_ = b.bindLocalized("state", b.state)
	_ = b.bindLocalized("send", b.send)
	_ = b.bindLocalized("sendWithAttachments", b.sendWithAttachments)
	_ = b.bindLocalized("steer", b.steer)
	_ = b.bindLocalized("steerQueueRemove", b.steerQueueRemove)
	_ = b.bindLocalized("steerQueuePromote", b.steerQueuePromote)
	_ = b.bindLocalized("steerQueueClear", b.steerQueueClear)
	_ = b.bindLocalized("steerQueueDrain", b.steerQueueDrain)
	_ = b.bindLocalized("attachFiles", b.attachFiles)
	_ = b.bindLocalized("pickImageFiles", b.pickImageFiles)
	_ = b.bindLocalized("attachLocalPaths", b.attachLocalPaths)
	_ = b.bindLocalized("slash", b.slash)
	_ = b.bindLocalized("stopGeneration", b.stop)
	_ = b.bindLocalized("sessionNew", b.newSession)
	_ = b.bindLocalized("sessionNewInGroup", b.newSessionInGroup)
	_ = b.bindLocalized("sessionSelect", b.selectSession)
	_ = b.bindLocalized("sessionHistory", b.sessionHistory)
	_ = b.bindLocalized("sessionReorder", b.sessionReorder)
	_ = b.bindLocalized("sessionArchive", b.archiveSession)
	_ = b.bindLocalized("sessionRename", b.renameSession)
	_ = b.bindLocalized("sessionDelete", b.deleteSession)
	_ = b.bindLocalized("sessionIsolate", b.isolateSession)
	_ = b.bindLocalized("sessionUnisolate", b.unisolateSession)
	_ = b.bindLocalized("sessionRestoreAll", b.restoreAllArchived)
	_ = b.bindLocalized("sessionExport", b.exportSession)
	_ = b.bindLocalized("sessionGroup", b.sessionGroup)
	_ = b.bindLocalized("workGroupAdd", b.workGroupAdd)
	_ = b.bindLocalized("workGroupRemove", b.workGroupRemove)
	_ = b.bindLocalized("workGroupSwitch", b.workGroupSwitch)
	_ = b.bindLocalized("contextList", b.contextList)
	_ = b.bindLocalized("contextResolve", b.contextResolve)
	_ = b.bindLocalized("slashList", b.slashList)
	_ = b.bindLocalized("copySkill", b.copySkill)
	_ = b.bindLocalized("toggleSkill", b.toggleSkill)
	_ = b.bindLocalized("setPermMode", b.setPermMode)
	_ = b.bindLocalized("fetchModels", b.fetchModels)
	_ = b.bindLocalized("downloadUpdate", b.downloadUpdate)
	_ = b.bindLocalized("importLocalUpdate", b.importLocalUpdate)
	_ = b.bindLocalized("installUpdate", b.installUpdate)
	_ = b.bindLocalized("settings", b.settings)
	_ = b.bindLocalized("portableStatus", b.portableStatus)
	_ = b.bindLocalized("unlockPortable", b.unlockPortable)
	_ = b.bindLocalized("setPortablePassword", b.setPortablePassword)
	_ = b.bindLocalized("clearPortableSecrets", b.clearPortableSecrets)
	_ = b.bindLocalized("saveSettings", b.saveSettings)
	_ = b.bindLocalized("saveLookPrefs", b.saveLookPrefs)
	_ = b.bindLocalized("addProvider", b.addProvider)
	_ = b.bindLocalized("removeProvider", b.removeProvider)
	_ = b.bindLocalized("probeEndpoint", b.probeEndpoint)
	_ = b.bindLocalized("probeEndpointAsync", b.probeEndpointAsync)
	_ = b.bindLocalized("memoryList", b.memoryList)
	_ = b.bindLocalized("memoryAdd", b.memoryAdd)
	_ = b.bindLocalized("memoryUpdate", b.memoryUpdate)
	_ = b.bindLocalized("memoryDelete", b.memoryDelete)
	_ = b.bindLocalized("memoryClear", b.memoryClear)
	_ = b.bindLocalized("memorySetConfig", b.memorySetConfig)
	_ = b.bindLocalized("updateRuntime", b.updateRuntime)
	_ = b.bindLocalized("usage", b.usage)
	_ = b.bindLocalized("usageOverview", b.usageOverview)
	_ = b.bindLocalized("diagnostics", b.diagnostics)
	_ = b.bindLocalized("exportDiagnostics", b.exportDiagnostics)
	_ = b.bindLocalized("workspace", b.workspace)
	_ = b.bindLocalized("extensions", b.extensions)
	_ = b.bindLocalized("pluginPreview", b.pluginPreview)
	_ = b.bindLocalized("pluginEnablePreview", b.pluginEnablePreview)
	_ = b.bindLocalized("pluginInstallLocal", b.installPluginLocal)
	_ = b.bindLocalized("pluginToggle", b.togglePlugin)
	_ = b.bindLocalized("pluginCapabilityToggle", b.togglePluginCapability)
	_ = b.bindLocalized("pluginUninstall", b.uninstallPlugin)
	_ = b.bindLocalized("pluginRollback", b.rollbackPlugin)
	_ = b.bindLocalized("pluginReloadAfterUpgrade", b.reloadAfterPluginUpgrade)
	_ = b.bindLocalized("pluginMarketRefresh", b.pluginMarketRefresh)
	_ = b.bindLocalized("pluginIndexSave", b.pluginIndexSave)
	_ = b.bindLocalized("pluginIndexReset", b.pluginIndexReset)
	_ = b.bindLocalized("pluginMarketPreview", b.pluginMarketPreview)
	_ = b.bindLocalized("pluginMarketInstall", b.pluginMarketInstall)
	_ = b.bindLocalized("pluginMarketInstallConfirmed", b.pluginMarketInstallConfirmed)
	_ = b.bindLocalized("pluginMarketInstallDeps", b.pluginMarketInstallDeps)
	_ = b.bindLocalized("pluginSettingsGet", b.pluginSettingsGet)
	_ = b.bindLocalized("pluginSettingsSave", b.pluginSettingsSave)
	_ = b.bindLocalized("pluginServiceSet", b.pluginServiceSet)
	_ = b.bindLocalized("pluginServiceTest", b.pluginServiceTest)
	_ = b.bindLocalized("voiceEngine", b.voiceEngine)
	_ = b.bindLocalized("transcribeAudio", b.transcribeAudio)
	_ = b.bindLocalized("automation", b.automation)
	_ = b.bindLocalized("addSchedule", b.addSchedule)
	_ = b.bindLocalized("addWatch", b.addWatch)
	_ = b.bindLocalized("runScheduleNow", b.runScheduleNow)
	_ = b.bindLocalized("taskRun", b.taskRun)
	_ = b.bindLocalized("exportTaskRun", b.exportTaskRun)
	_ = b.bindLocalized("taskBoard", b.taskBoard)
	_ = b.bindLocalized("knowledge", b.knowledgeView)
	_ = b.bindLocalized("importKnowledge", b.importKnowledge)
	_ = b.bindLocalized("deleteKnowledge", b.deleteKnowledge)
	_ = b.bindLocalized("knowledgeDoc", b.knowledgeDoc)
	_ = b.bindLocalized("searchKnowledge", b.searchKnowledge)
	_ = b.bindLocalized("saveAgent", b.saveAgent)
	_ = b.bindLocalized("deleteAgent", b.deleteAgent)
	_ = b.bindLocalized("startResearch", b.startResearch)
	_ = b.bindLocalized("startResearchWithSource", b.startResearchWithSource)
	_ = b.bindLocalized("researchList", b.researchList)
	_ = b.bindLocalized("researchReport", b.researchReport)
	_ = b.bindLocalized("researchDelete", b.deleteResearch)
	_ = b.bindLocalized("researchExport", b.exportResearch)
	_ = b.bindLocalized("notices", b.notices)
	_ = b.bindLocalized("checkUpdate", b.checkUpdate)
	_ = b.bindLocalized("intranetLogin", b.intranetLogin)
	_ = b.bindLocalized("openKnownPath", b.openKnown)
	_ = b.bindLocalized("openPath", b.openPath)
	_ = b.bindLocalized("openExternalURL", b.openExternalURL)
	_ = b.bindLocalized("browseWorkDir", b.browseWorkDir)
	_ = b.bindLocalized("browseCA", b.browseCA)
	_ = b.bindLocalized("compareSessions", b.compare)
	_ = b.bindLocalized("remoteState", b.remoteState)
	_ = b.bindLocalized("remoteStart", b.startRemote)
	_ = b.bindLocalized("remoteStop", b.stopRemote)
	_ = b.bindLocalized("browserStatus", b.browserStatus)
	_ = b.bindLocalized("browserSave", b.browserSave)
	_ = b.bindLocalized("browserLogin", b.browserLogin)
	_ = b.bindLocalized("browserTest", b.browserTest)
	_ = b.bindLocalized("browserPreview", b.browserPreview)
	_ = b.bindLocalized("browserAddHost", b.browserAddHost)
	_ = b.bindLocalized("browserStop", b.browserStop)
	_ = b.bindLocalized("browserClearProfile", b.browserClearProfile)
	_ = b.bindLocalized("mcpTemplates", b.mcpTemplates)
	_ = b.bindLocalized("installMCP", b.installMCP)
	_ = b.bindLocalized("reloadMCP", b.reloadMCP)
	_ = b.bindLocalized("uiError", func(msg string) {
		core.Logf("webchat: UI error: %s", msg)
	})
	_ = b.bindLocalized("toggleSchedule", b.toggleSchedule)
	_ = b.bindLocalized("removeSchedule", b.removeSchedule)
	_ = b.bindLocalized("toggleWatch", b.toggleWatch)
	_ = b.bindLocalized("removeWatch", b.removeWatch)
	_ = b.bindLocalized("killBackground", b.killBackground)
	_ = b.bindLocalized("removeQueue", b.removeQueue)
	_ = b.bindLocalized("clearQueue", b.clearQueue)
	_ = b.bindLocalized("confirmResult", b.confirmResult)
	_ = b.bindLocalized("confirmChoice", b.confirmChoice)
	_ = b.bindLocalized("diffResult", b.diffResult)
	_ = b.bindLocalized("regenerate", b.regenerate)
	_ = b.bindLocalized("editResend", b.editResend)
	_ = b.bindLocalized("searchSessions", b.searchSessions)
	_ = b.bindLocalized("undoSnapshot", b.undoSnapshot)
	_ = b.bindLocalized("toggleWindowFullscreen", b.toggleFullscreen)
	_ = b.bindLocalized("windowFullscreenState", b.fullscreenState)
}

// windowHandle 返回 WebView2 主窗口句柄。
func (b *Backend) windowHandle() win32.HWND {
	if b.w == nil {
		return 0
	}
	return win32.HWND(uintptr(b.w.Window()))
}

// toggleFullscreen 在「全屏」与「进入全屏前的窗口状态」之间切换。
// 绑定回调本身就在主线程（与窗口消息循环同线程），直接改窗口即可；
// 早期版本用 Dispatch 投递，实测在绑定回调里不会被执行。
func (b *Backend) toggleFullscreen() map[string]interface{} {
	h := b.windowHandle()
	if h == 0 {
		return map[string]interface{}{"fullscreen": false, "error": "窗口句柄不可用"}
	}
	full := !win32.IsFullscreen(h)
	got := win32.SetFullscreen(h, full)
	core.Logf("webchat: fullscreen 请求=%v 实际=%v", full, got)
	return map[string]interface{}{"fullscreen": got}
}

func (b *Backend) fullscreenState() map[string]interface{} {
	return map[string]interface{}{"fullscreen": win32.IsFullscreen(b.windowHandle())}
}

func (b *Backend) initEngine() {
	b.bootMCP(false)
	b.loadInitialSession()
	// 上次打开的是哪个分组，就把工作区切回那个目录，避免跨项目改错文件。
	if rec := b.activeSession(); rec != nil && strings.TrimSpace(rec.Group) != "" {
		if g := loadWorkGroups().find(rec.Group); g != nil {
			_ = b.switchWorkDir(g.WorkDir)
		}
	}
	if b.eng == nil {
		_ = b.startEngine(b.activeSession())
	}
	b.startScheduler()
}

func (b *Backend) runtimeFor(id string) *sessionRuntime {
	b.runtimesMu.Lock()
	defer b.runtimesMu.Unlock()
	return b.runtimes[id]
}

func (b *Backend) putRuntime(rt *sessionRuntime) {
	if rt == nil || rt.rec == nil {
		return
	}
	b.runtimesMu.Lock()
	defer b.runtimesMu.Unlock()
	if b.runtimes == nil {
		b.runtimes = map[string]*sessionRuntime{}
	}
	b.runtimes[rt.rec.ID] = rt
}

func (b *Backend) dropRuntime(id string) {
	b.runtimesMu.Lock()
	defer b.runtimesMu.Unlock()
	delete(b.runtimes, id)
}

func (b *Backend) sessionRunning(id string) bool {
	rt := b.runtimeFor(id)
	return rt != nil && rt.eng != nil && rt.eng.Running()
}

// startEngine 为指定会话创建（或复用）独立引擎。已有运行时直接复用，
// 绝不 reset 正在运行的引擎；这是多会话并行的关键。
func (b *Backend) startEngine(rec *sessionRecord) error {
	if rec == nil {
		rec = b.activeSession()
	}
	sid := ""
	if rec != nil {
		sid = rec.ID
		if rt := b.runtimeFor(rec.ID); rt != nil {
			b.eng = rt.eng
			b.model = rt.model
			b.note = rt.note
			b.sessionMu.Lock()
			b.session = rt.rec
			b.sessionMu.Unlock()
			session.SetCurrentConv(rec.ID)
			return nil
		}
	}

	p := b.cfg.Provider()
	model := strings.TrimSpace(b.cfg.Model)
	if model == "" {
		model = strings.TrimSpace(p.Model)
	}
	model = core.NormalizeModelID(p.BaseURL, model)
	if strings.TrimSpace(p.BaseURL) == "" || (strings.TrimSpace(p.APIKey) == "" && !p.NoAuth) {
		b.eng = nil
		b.model = ""
		b.note = "尚未配置模型端点和 API Key。请先在设置里配置并保存，保存后会自动生效。"
		return nil
	}
	engineDir := b.workDir
	if rec != nil && strings.TrimSpace(rec.IsolatedWorkDir) != "" {
		engineDir = rec.IsolatedWorkDir
	}
	e, used, warn, err := bootstrap.NewEngineFor(b.cfg, p, model, engineDir, bootstrap.Options{
		Emit:        func(ev agent.Event) { b.emitFor(sid, ev) },
		Confirm:     b.confirm,
		ConfirmDiff: b.confirmDiff,
		PlanMode:    strings.EqualFold(strings.TrimSpace(b.cfg.PermMode), "plan"),
	})
	if err != nil {
		b.note = "模型客户端初始化失败：" + err.Error()
		return err
	}
	e.TurnLogDir = core.SessionsDir()
	e.OnRunDone = func() { b.onSessionRunDone(sid) }
	b.eng = e
	b.model = used
	b.note = warn
	if rec != nil {
		b.attachSession(e, rec)
		rt := &sessionRuntime{eng: e, rec: rec, model: used, note: b.note}
		b.putRuntime(rt)
	}
	return nil
}

// activateSession 切换到指定会话；已有运行中的运行时直接恢复指针，
// 不会打断它。没有运行时就创建新引擎。
func (b *Backend) activateSession(rec *sessionRecord) error {
	if rec == nil {
		return nil
	}
	if rt := b.runtimeFor(rec.ID); rt != nil {
		b.eng = rt.eng
		b.model = rt.model
		b.note = rt.note
		b.sessionMu.Lock()
		b.session = rt.rec
		b.sessionMu.Unlock()
		session.SetCurrentConv(rec.ID)
		return nil
	}
	return b.startEngine(rec)
}

func (b *Backend) loadInitialSession() {
	records := b.store.list()
	var rec *sessionRecord
	for _, candidate := range records {
		if candidate.Archived {
			continue
		}
		if loaded, err := b.store.load(candidate.ID); err == nil {
			rec = loaded
		}
		break
	}
	if rec == nil {
		rec = &sessionRecord{ID: newSessionID(), Title: "新会话"}
		if err := b.store.save(rec); err != nil {
			b.reportPersistError("新会话", err)
		}
	}
	b.sessionMu.Lock()
	b.session = rec
	b.sessionMu.Unlock()
	core.Logf("webchat: session=%s title=%q messages=%d", rec.ID, rec.Title, len(rec.Messages))
}

func (b *Backend) activeSession() *sessionRecord {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	return b.session
}

func (b *Backend) attachSession(e *agent.Engine, rec *sessionRecord) {
	if e == nil || rec == nil {
		return
	}
	// 运行中的引擎不能被重置：多会话并行时切换回来必须保留原状态。
	if e.Running() {
		return
	}
	e.Reset()
	e.LoadHistory(rec.Messages)
	if rec.Stats != nil {
		tools := make([]agent.ToolStat, 0, len(rec.Stats.ToolStats))
		for _, ts := range rec.Stats.ToolStats {
			tools = append(tools, agent.ToolStat{
				Name:  ts.Name,
				Calls: ts.Calls,
				Fails: ts.Fails,
				Total: time.Duration(ts.TotalMs) * time.Millisecond,
				Max:   time.Duration(ts.MaxMs) * time.Millisecond,
			})
		}
		e.RestoreUsageStats(agent.UsageRestore{
			Turns:        rec.Stats.Turns,
			TokIn:        rec.Stats.TokIn,
			TokOut:       rec.Stats.TokOut,
			Cached:       rec.Stats.Cached,
			CacheW:       rec.Stats.CacheW,
			LastHit:      rec.Stats.LastHit,
			FastTurns:    rec.Stats.FastTurns,
			FastTokIn:    rec.Stats.FastTokIn,
			FastTokOut:   rec.Stats.FastTokOut,
			SubTurns:     rec.Stats.SubTurns,
			SubTokIn:     rec.Stats.SubTokIn,
			SubTokOut:    rec.Stats.SubTokOut,
			CompactCount: rec.Stats.CompactCount,
			Timing:       rec.Stats.Timing,
			Tools:        tools,
		})
	}
	e.SetSessionID(rec.ID)
	// 快照按会话隔离；不设置的话所有会话都会落到 _none，
	// 撤销时可能恢复另一个会话的文件。
	session.SetCurrentConv(rec.ID)
	// 上次异常退出留下的 turnlog：只提示，不自动改历史；用户输入 /resume 再恢复。
	if e.TurnLogDir != "" {
		if phase, tool, ok := agent.PendingTurnLog(e.TurnLogDir, rec.ID); ok {
			msg := "上次任务在 " + phase + " 状态中断"
			if tool != "" {
				msg += "（最后工具：" + tool + "）"
			}
			msg += "；输入 /resume 继续。"
			if !strings.Contains(b.note, "输入 /resume") {
				if strings.TrimSpace(b.note) != "" {
					b.note += "\n"
				}
				b.note += msg
			}
		}
	}
}

// reportPersistError 统一处理持久化失败：写日志，并节流后给前端一条 notice。
// 会话/配置保存失败是数据丢失风险，不能像以前那样用 `_ =` 静默丢掉。
func (b *Backend) reportPersistError(what string, err error) {
	if err == nil {
		return
	}
	core.Logf("webchat: %s保存失败：%v", what, err)
	b.persistMu.Lock()
	recent := !b.persistWarn.IsZero() && time.Since(b.persistWarn) < 15*time.Second
	if !recent {
		b.persistWarn = time.Now()
	}
	b.persistMu.Unlock()
	if recent {
		return
	}
	b.dispatch("agentEvent", map[string]interface{}{
		"kind": "notice",
		"text": fmt.Sprintf("%s保存失败：%v（本次修改可能未落盘，请检查磁盘空间或权限）", what, err),
	})
}

// truncateSessionMessages 把 rec.Messages 截断到 keep 条并落盘。
// 保存失败必须回滚内存：否则内存已截断、磁盘还是旧内容，用户以为重新生成了，
// 重启后却回到旧历史。调用方必须持有 b.sessionMu。
func (b *Backend) truncateSessionMessages(rec *sessionRecord, keep int, action string) error {
	original := rec.Messages
	rec.Messages = append([]llm.Message(nil), rec.Messages[:keep]...)
	if err := b.store.save(rec); err != nil {
		rec.Messages = original
		return fmt.Errorf("保存会话失败，已取消%s：%w", action, err)
	}
	return nil
}

func (b *Backend) saveCurrent() error {
	return b.saveCurrentWithUpdated(true)
}

// saveCurrentKeepUpdated 切换会话前落盘当前状态，但不刷新 Updated：
// 单纯来回切换不应改变侧栏的“最新在前”排序。
func (b *Backend) saveCurrentKeepUpdated() error {
	return b.saveCurrentWithUpdated(false)
}

func (b *Backend) saveCurrentWithUpdated(touchUpdated bool) error {
	b.sessionMu.Lock()
	rec := b.session
	if rec == nil {
		b.sessionMu.Unlock()
		return nil
	}
	if b.eng != nil {
		rec.Messages = b.eng.History()
		rec.Stats = snapshotSessionStats(b.eng, rec.Stats, time.Now())
	}
	var err error
	if touchUpdated {
		err = b.store.save(rec)
	} else {
		err = b.store.saveKeepUpdated(rec)
	}
	b.sessionMu.Unlock()
	b.reportPersistError("会话", err)
	return err
}

// saveSessionByID 保存指定会话（后台会话 turn_end 时不能再用 saveCurrent，
// 否则会把当前显示会话的历史覆盖成后台会话的）。
func (b *Backend) saveSessionByID(id string) error {
	if strings.TrimSpace(id) == "" {
		return b.saveCurrent()
	}
	rt := b.runtimeFor(id)
	if rt == nil || rt.rec == nil {
		return nil
	}
	b.sessionMu.Lock()
	if rt.eng != nil {
		rt.rec.Messages = rt.eng.History()
		rt.rec.Stats = snapshotSessionStats(rt.eng, rt.rec.Stats, time.Now())
	}
	err := b.store.save(rt.rec)
	b.sessionMu.Unlock()
	b.reportPersistError("会话", err)
	return err
}

func (b *Backend) newSession() (map[string]interface{}, error) {
	targetGroup := ""
	if cur := b.activeSession(); cur != nil {
		targetGroup = strings.TrimSpace(cur.Group)
	} else {
		targetGroup = strings.TrimSpace(loadWorkGroups().Current)
	}
	return b.createOrReuseSession(targetGroup)
}

func (b *Backend) newSessionInGroup(group string) (map[string]interface{}, error) {
	group = strings.TrimSpace(group)
	if group == "未分组" {
		group = ""
	}
	return b.createOrReuseSession(group)
}

func (b *Backend) createOrReuseSession(targetGroup string) (map[string]interface{}, error) {
	// 允许在别的会话运行时新建会话；当前会话的历史先落盘。
	_ = b.saveCurrent()
	targetGroup = normalizeSessionGroup(targetGroup)
	if targetGroup == "未分组" {
		targetGroup = ""
	}
	cur := b.activeSession()
	if isReusableEmptySession(cur) && strings.EqualFold(strings.TrimSpace(cur.Group), targetGroup) {
		if targetGroup != "" {
			f := loadWorkGroups()
			if g := f.find(targetGroup); g != nil {
				f.Current = g.Name
				_ = saveWorkGroups(f)
				if err := b.switchWorkDir(g.WorkDir); err != nil {
					return nil, err
				}
			}
		}
		st := b.state()
		st["reused"] = true
		return st, nil
	}
	for _, c := range b.store.list() {
		cand := c
		if isReusableEmptySession(&cand) && strings.EqualFold(strings.TrimSpace(cand.Group), targetGroup) {
			st, err := b.selectSession(cand.ID)
			if err != nil {
				return nil, err
			}
			st["reused"] = true
			return st, nil
		}
	}
	var canonicalGroup string
	if targetGroup != "" {
		f := loadWorkGroups()
		g := f.find(targetGroup)
		if g == nil {
			f.Groups = append(f.Groups, workGroup{Name: targetGroup, WorkDir: b.workDir})
			canonicalGroup = targetGroup
		} else {
			canonicalGroup = g.Name
		}
		f.Current = canonicalGroup
		if err := saveWorkGroups(f); err != nil {
			return nil, err
		}
		if g != nil {
			if err := b.switchWorkDir(g.WorkDir); err != nil {
				return nil, err
			}
		}
	}
	rec := &sessionRecord{ID: newSessionID(), Title: "新会话", Group: canonicalGroup}
	if err := b.store.save(rec); err != nil {
		return nil, err
	}
	b.sessionMu.Lock()
	b.session = rec
	b.sessionMu.Unlock()
	b.clearAutoAllow()
	if err := b.activateSession(rec); err != nil {
		return nil, err
	}
	b.dispatch("sessionsChanged", b.sessionsView())
	return b.state(), nil
}

func (b *Backend) selectSession(id string) (map[string]interface{}, error) {
	// 允许多会话并行：切走正在运行的会话不会停止它。
	if strings.TrimSpace(id) == "" {
		return b.state(), nil
	}
	_ = b.saveCurrentKeepUpdated()
	rec, err := b.store.load(id)
	if err != nil {
		return nil, fmt.Errorf("读取会话失败：%v", err)
	}
	// 会话归属的分组绑定了别的工作目录时，先同步当前分组并切工作区再挂引擎。
	if g := strings.TrimSpace(rec.Group); g != "" {
		f := loadWorkGroups()
		if grp := f.find(g); grp != nil {
			f.Current = grp.Name
			_ = saveWorkGroups(f)
			if err := b.switchWorkDir(grp.WorkDir); err != nil {
				return nil, err
			}
		}
	}
	b.sessionMu.Lock()
	b.session = rec
	b.sessionMu.Unlock()
	b.clearAutoAllow()
	if err := b.activateSession(rec); err != nil {
		return nil, err
	}
	return b.state(), nil
}

func (b *Backend) clearAutoAllow() {
	b.confirmMu.Lock()
	b.autoAllow = nil
	b.confirmMu.Unlock()
}

// historyMessages 返回指定会话当前可见的完整消息列表（当前会话优先用引擎实时历史）。
func (b *Backend) historyMessages(sessionID string) ([]llm.Message, error) {
	if rec := b.activeSession(); rec != nil && rec.ID == sessionID {
		if b.eng != nil {
			running := b.eng.Running()
			if live := b.eng.History(); len(live) > 0 || running {
				return live, nil
			}
		}
		return rec.Messages, nil
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("缺少会话 ID")
	}
	if b.store == nil {
		return nil, errors.New("会话存储不可用")
	}
	rec, err := b.store.load(sessionID)
	if err != nil {
		return nil, fmt.Errorf("读取会话失败：%v", err)
	}
	return rec.Messages, nil
}

// sessionHistory 返回某会话在 beforeStart 之前的一页更早历史（供前端“加载更早消息”）。
// 分页按原始消息下标对齐，不拆散 assistant(tool_calls) 与随后的 tool 结果。
func (b *Backend) sessionHistory(sessionID string, beforeStart, limit int) (map[string]interface{}, error) {
	sessionID = strings.TrimSpace(sessionID)
	msgs, err := b.historyMessages(sessionID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = historyPageMessages
	}
	if limit > 300 {
		limit = 300
	}
	items, start, hasMore, userOffset := historyPage(msgs, beforeStart, limit)
	return map[string]interface{}{
		"session_id":          sessionID,
		"history":             items,
		"history_start":       start,
		"history_has_more":    hasMore,
		"history_user_offset": userOffset,
	}, nil
}

func (b *Backend) state() map[string]interface{} {
	running := b.eng != nil && b.eng.Running()
	note := b.note
	if b.eng == nil && note == "" {
		note = "尚未配置模型。"
	}
	rec := b.activeSession()
	// state 只下发最近一页历史，完整历史由 sessionHistory 按需分段加载。
	history := []map[string]interface{}{}
	historyStart := 0
	historyHasMore := false
	historyUserOffset := 0
	sessionID := ""
	if rec != nil {
		sessionID = rec.ID
		msgs := rec.Messages
		if b.eng != nil {
			if live := b.eng.History(); len(live) > 0 || running {
				msgs = live
			}
		}
		history, historyStart, historyHasMore, historyUserOffset = historyPage(msgs, 0, historyPageMessages)
	}
	liveContent, liveReasoning, liveStatus, lastErr := b.runtimeFor(sessionID).liveSnapshot(running)
	turnID := ""
	steerQueued := 0
	steerQueueItems := []map[string]interface{}{}
	steerPaused := false
	if rt := b.runtimeFor(sessionID); rt != nil {
		if rt.eng != nil {
			turnID = rt.eng.CurrentTurnID()
		}
		steerQueued = rt.queuedSteerCount()
		steerQueueItems = rt.steerQueueView()
		steerPaused = rt.isSteerPaused()
	}
	return map[string]interface{}{
		"ready":               b.eng != nil,
		"running":             running,
		"model":               b.model,
		"reasoning_effort":    b.cfg.ReasoningEffort,
		"workdir":             b.workDir,
		"provider":            b.cfg.Provider().Name,
		"note":                note,
		"runtime":             b.runtimeDir,
		"version":             core.Version,
		"go":                  runtime.GOOS + "/" + runtime.GOARCH,
		"session_id":          sessionID,
		"sessions":            b.sessionsView(),
		"workgroups":          b.workGroupsView(),
		"history":             history,
		"history_start":       historyStart,
		"history_has_more":    historyHasMore,
		"history_user_offset": historyUserOffset,
		"pending_settings":    b.hasPendingSettings(),
		"live_content":        liveContent,
		"live_reasoning":      liveReasoning,
		"live_status":         liveStatus,
		"last_error":          lastErr,
		"turn_id":             turnID,
		"steer_queue":         steerQueued,
		"steer_queue_items":   steerQueueItems,
		"steer_queue_paused":  steerPaused,
	}
}

func (b *Backend) sessionsView() []map[string]interface{} {
	records := b.store.list()
	out := make([]map[string]interface{}, 0, len(records))
	for _, rec := range records {
		out = append(out, map[string]interface{}{
			"id":           rec.ID,
			"title":        rec.Title,
			"group":        rec.Group,
			"archived":     rec.Archived,
			"empty":        sessionMessageCount(&rec) == 0,
			"running":      b.sessionRunning(rec.ID),
			"isolated":     strings.TrimSpace(rec.IsolatedWorkDir) != "",
			"isolated_dir": rec.IsolatedWorkDir,
			"updated":      rec.Updated.Format(time.RFC3339),
		})
	}
	return out
}

func (b *Backend) send(text string) (map[string]interface{}, error) {
	return b.sendWithAttachments(text, "[]")
}

func (b *Backend) stop() error {
	if b.eng != nil {
		b.eng.Stop()
	}
	// 用户主动停止优先于排队：保留残留队列但暂停，绝不自动续跑。
	if rec := b.activeSession(); rec != nil {
		if rt := b.runtimeFor(rec.ID); rt != nil {
			rt.setSteerPaused(rt.queuedSteerCount() > 0)
			b.dispatchSteerQueue(rec.ID, rt)
		}
	}
	_ = b.saveCurrent()
	return nil
}

func (b *Backend) regenerate() (map[string]interface{}, error) {
	if b.eng == nil {
		return nil, errors.New("引擎未就绪")
	}
	if b.eng.Running() {
		return nil, errors.New("正在生成，请先停止当前任务")
	}
	if err := b.saveCurrent(); err != nil {
		return nil, fmt.Errorf("保存当前会话失败，已取消重新生成：%w", err)
	}
	b.sessionMu.Lock()
	rec := b.session
	if rec == nil {
		b.sessionMu.Unlock()
		return nil, errors.New("当前没有活动会话")
	}
	lastIdx := -1
	lastText := ""
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		if rec.Messages[i].Role == "user" && strings.TrimSpace(rec.Messages[i].Content) != "" {
			lastIdx = i
			lastText = rec.Messages[i].Content
			break
		}
	}
	if lastIdx < 0 {
		b.sessionMu.Unlock()
		return nil, errors.New("当前会话没有可重新生成的提问")
	}
	if err := b.truncateSessionMessages(rec, lastIdx, "重新生成"); err != nil {
		b.sessionMu.Unlock()
		b.reportPersistError("会话", err)
		return nil, err
	}
	b.sessionMu.Unlock()
	b.attachSession(b.eng, rec)
	b.runtimeFor(rec.ID).resetLive(true)
	b.clearSteerQueueFor(rec.ID)
	if _, err := b.send(lastText); err != nil {
		return nil, err
	}
	// 必须返回完整 state：前端拿到 {"ok":true} 会 applyState，把 sessions 清空。
	return b.state(), nil
}

func (b *Backend) editResend(userIdx int, newText string) (map[string]interface{}, error) {
	newText = strings.TrimSpace(newText)
	if newText == "" {
		return nil, errors.New("请输入新的内容")
	}
	if b.eng == nil {
		return nil, errors.New("引擎未就绪")
	}
	if b.eng.Running() {
		return nil, errors.New("正在生成，请先停止当前任务")
	}
	if err := b.saveCurrent(); err != nil {
		return nil, fmt.Errorf("保存当前会话失败，已取消编辑重发：%w", err)
	}
	b.sessionMu.Lock()
	rec := b.session
	if rec == nil {
		b.sessionMu.Unlock()
		return nil, errors.New("当前没有活动会话")
	}
	targetMsgIdx := -1
	seen := 0
	for i, m := range rec.Messages {
		if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
			if seen == userIdx {
				targetMsgIdx = i
				break
			}
			seen++
		}
	}
	if targetMsgIdx < 0 {
		b.sessionMu.Unlock()
		return nil, errors.New("未找到对应的用户消息")
	}
	if err := b.truncateSessionMessages(rec, targetMsgIdx, "编辑重发"); err != nil {
		b.sessionMu.Unlock()
		b.reportPersistError("会话", err)
		return nil, err
	}
	b.sessionMu.Unlock()
	b.attachSession(b.eng, rec)
	b.runtimeFor(rec.ID).resetLive(true)
	b.clearSteerQueueFor(rec.ID)
	if _, err := b.send(newText); err != nil {
		return nil, err
	}
	// 同 regenerate：返回完整 state，避免前端 applyState 清空侧栏会话。
	return b.state(), nil
}

func (b *Backend) searchSessions(query string) []map[string]interface{} {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" || b.store == nil {
		return []map[string]interface{}{}
	}
	// 全文搜索需要正文，这里显式加载完整记录（list() 自身只返回摘要）。
	records := b.store.listFull()
	out := make([]map[string]interface{}, 0, 16)
	for _, rec := range records {
		msgs := rec.Messages
		hits := 0
		snippet := ""
		if strings.Contains(strings.ToLower(rec.Title), q) {
			hits++
			snippet = rec.Title
		}
		for _, m := range msgs {
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			low := strings.ToLower(m.Content)
			if idx := strings.Index(low, q); idx >= 0 {
				hits++
				if snippet == "" {
					snippet = excerptAround(m.Content, q, 60)
				}
			}
		}
		if hits == 0 {
			continue
		}
		out = append(out, map[string]interface{}{
			"id":       rec.ID,
			"title":    rec.Title,
			"group":    rec.Group,
			"archived": rec.Archived,
			"updated":  rec.Updated.Format(time.RFC3339),
			"hits":     hits,
			"snippet":  snippet,
		})
		if len(out) >= 30 {
			break
		}
	}
	return out
}

func excerptAround(text, q string, radius int) string {
	clean := strings.Join(strings.Fields(text), " ")
	r := []rune(clean)
	low := strings.ToLower(clean)
	byteIdx := strings.Index(low, q)
	if byteIdx < 0 {
		return clipRunes(clean, radius*2)
	}
	runeIdx := len([]rune(clean[:byteIdx]))
	start := runeIdx - radius/2
	if start < 0 {
		start = 0
	}
	end := start + radius*2
	if end > len(r) {
		end = len(r)
	}
	s := string(r[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(r) {
		s += "…"
	}
	return s
}

func saveWindowGeometry(h win32.HWND, cfg *core.Config) {
	if h == 0 || cfg == nil || win32.IsFullscreen(h) {
		return
	}
	max := win32.IsZoomed(h)
	cfg.WinMax = max
	if !max {
		if r, ok := win32.WindowRect(h); ok && r.Width() >= 480 && r.Height() >= 360 {
			cfg.WinX = int(r.Left)
			cfg.WinY = int(r.Top)
			cfg.WinW = int(r.Width())
			cfg.WinH = int(r.Height())
		}
	}
	if err := cfg.Save(); err != nil {
		core.Logf("webchat: 保存窗口状态失败：%v", err)
	}
}

func (b *Backend) confirmResult(ok bool) error {
	b.confirmMu.Lock()
	ch := b.confirmCh
	b.confirmCh = nil
	b.confirmTool = ""
	b.confirmMu.Unlock()
	if ch != nil {
		select {
		case ch <- ok:
		default:
		}
	}
	return nil
}

// confirmDiff asks the WebView page to review structured hunks. Selected
// indices are returned to the engine; an empty slice rejects the write.
func (b *Backend) confirmDiff(title, path string, hunks []core.DiffHunk, allowPartial bool) []int {
	b.diffMu.Lock()
	if b.diffCh != nil {
		b.diffMu.Unlock()
		return nil
	}
	ch := make(chan []int, 1)
	b.diffCh = ch
	b.diffMu.Unlock()

	payload := map[string]interface{}{
		"title":         title,
		"path":          path,
		"allow_partial": allowPartial,
		"hunks":         diffHunksView(hunks),
	}
	b.dispatch("diffRequest", payload)
	select {
	case sel := <-ch:
		return sel
	case <-time.After(10 * time.Minute):
		b.diffMu.Lock()
		if b.diffCh == ch {
			b.diffCh = nil
		}
		b.diffMu.Unlock()
		return nil
	}
}

func (b *Backend) diffResult(selected []int) error {
	b.diffMu.Lock()
	ch := b.diffCh
	b.diffCh = nil
	b.diffMu.Unlock()
	if ch != nil {
		if selected == nil {
			selected = []int{}
		}
		select {
		case ch <- selected:
		default:
		}
	}
	return nil
}

func diffHunksView(hunks []core.DiffHunk) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(hunks))
	for _, h := range hunks {
		lines := make([]map[string]interface{}, 0, len(h.Lines))
		for _, l := range h.Lines {
			lines = append(lines, map[string]interface{}{
				"old": l.OldNo, "new": l.NewNo, "prefix": string(l.Prefix), "text": l.Text,
			})
		}
		out = append(out, map[string]interface{}{"title": h.Title, "lines": lines})
	}
	return out
}

// confirm is called by the engine from its worker goroutine. It blocks until
// the page answers; the UI is asked through the WebView message loop.
func (b *Backend) confirm(title, detail string) bool {
	tool := confirmToolName(title)
	b.confirmMu.Lock()
	// 高危命令哪怕点过「本会话允许」也仍然逐次确认：记住的只是中低风险的重复打扰。
	// 高危字样在 permBanner 拼出的标题里（"需要授权：run_command（高危命令需逐次确认）"）。
	if tool != "" && b.autoAllow[tool] && !strings.Contains(title, "高危") && !strings.Contains(detail, "高危") {
		b.confirmMu.Unlock()
		core.Logf("webchat: confirm auto-allowed tool=%s", tool)
		return true
	}
	if b.confirmCh != nil {
		b.confirmMu.Unlock()
		return false
	}
	ch := make(chan bool, 1)
	b.confirmCh = ch
	b.confirmTool = tool
	b.remoteMu.Lock()
	srv := b.remote
	b.remoteMu.Unlock()
	b.confirmMu.Unlock()

	b.dispatch("confirmRequest", map[string]interface{}{
		"title":  title,
		"detail": detail,
		"tool":   tool,
	})

	// 手机审批（开启且指挥台运行中）：与电脑端弹窗同时等，谁先答复算谁的。
	var phoneCh chan bool
	if srv != nil && srv.ApprovalHub() {
		phoneCh = make(chan bool, 1)
		titleArg, detailArg := title, detail
		core.SafeGo("webchat: remote approval", func() {
			allow, answered := srv.AskApproval(titleArg, detailArg, "confirm", 10*time.Minute)
			if answered {
				phoneCh <- allow
			}
		})
	}

	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	var ok bool
	select {
	case ok = <-ch:
		if srv != nil {
			srv.AbortApprovals()
		}
	case ok = <-phoneCh:
		b.confirmMu.Lock()
		if b.confirmCh == ch {
			b.confirmCh = nil
			b.confirmTool = ""
		}
		b.confirmMu.Unlock()
		b.dispatch("confirmClosed", map[string]interface{}{"by": "remote"})
	case <-timer.C:
		b.confirmMu.Lock()
		if b.confirmCh == ch {
			b.confirmCh = nil
			b.confirmTool = ""
		}
		b.confirmMu.Unlock()
		b.dispatch("confirmClosed", map[string]interface{}{"by": "timeout"})
		if srv != nil {
			srv.AbortApprovals()
		}
	}
	return ok
}

// confirmChoice is the richer confirmation path used by the modal. It keeps
// the existing Allow/Deny contract but can also remember a tool for this
// session or persist an allow rule.
func (b *Backend) confirmChoice(choice string) error {
	switch strings.TrimSpace(choice) {
	case "allow":
		return b.confirmResult(true)
	case "deny":
		return b.confirmResult(false)
	case "session", "always":
		b.confirmMu.Lock()
		tool := b.confirmTool
		if tool != "" {
			if b.autoAllow == nil {
				b.autoAllow = map[string]bool{}
			}
			b.autoAllow[tool] = true
		}
		b.confirmMu.Unlock()
		if tool == "" {
			return errors.New("当前确认没有可记住的工具")
		}
		var perr error
		if choice == "always" {
			if perr = b.persistAllowRule(tool); perr != nil {
				core.Logf("webchat: persist allow rule failed: %v", perr)
			}
		}
		_ = b.confirmResult(true)
		return perr
	default:
		return fmt.Errorf("未知确认选项 %q", choice)
	}
}

func (b *Backend) persistAllowRule(tool string) error {
	if b.cfg == nil {
		return errors.New("配置未加载")
	}
	rule := "allow:" + tool + ":*"
	for _, existing := range b.cfg.PermRules {
		if strings.EqualFold(strings.TrimSpace(existing), rule) {
			return nil
		}
	}
	b.cfg.PermRules = append(b.cfg.PermRules, rule)
	if err := b.cfg.Save(); err != nil {
		b.cfg.PermRules = b.cfg.PermRules[:len(b.cfg.PermRules)-1]
		return fmt.Errorf("保存权限规则失败: %w", err)
	}
	core.PublishConfig(b.cfg)
	core.Logf("webchat: persisted allow rule %s", rule)
	return nil
}

// confirmToolName extracts the tool from permBanner titles such as
// "需要授权：run_command（高风险）". Non-tool confirmations return "".
func confirmToolName(title string) string {
	t := strings.TrimSpace(title)
	for _, prefix := range []string{"需要授权：", "需要授权:"} {
		i := strings.Index(t, prefix)
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(t[i+len(prefix):])
		if j := strings.IndexAny(rest, " \t\r\n（(：:"); j >= 0 {
			rest = rest[:j]
		}
		rest = strings.TrimSpace(rest)
		if rest != "" {
			return rest
		}
	}
	return ""
}

func (b *Backend) emit(ev agent.Event) {
	sid := ""
	if rec := b.activeSession(); rec != nil {
		sid = rec.ID
	}
	b.emitFor(sid, ev)
}

func (b *Backend) onSessionRunDone(sid string) {
	// error/budget 分支已在 emitFor 里即时保存并广播过 sessionsChanged，这里不重复写盘。
	if rt := b.runtimeFor(sid); rt == nil || !rt.consumeEndSaved() {
		_ = b.saveSessionByID(sid)
		b.dispatch("sessionsChanged", b.sessionsView())
	}
	// 用户主动停止：保留残留队列在暂停态，绝不自动消费；需要用户点“继续发送”。
	if rt := b.runtimeFor(sid); rt != nil {
		if rt.isSteerPaused() || (rt.eng != nil && rt.eng.WasUserStopped()) {
			if rt.queuedSteerCount() > 0 {
				rt.setSteerPaused(true)
			}
			b.dispatchSteerQueue(sid, rt)
			return
		}
	}
	// 先落盘/刷新侧栏，再消费排队消息（若有）。
	b.drainSteerQueue(sid)
}

const (
	streamCoalesceInterval = 60 * time.Millisecond
	streamCoalesceMaxBytes = 4096
)

func (b *Backend) enqueueStreamDelta(sid, turn, kind, text string) {
	if text == "" {
		return
	}
	var flushSID, flushTurn, flushKind, flushText string
	b.streamMu.Lock()
	if (b.streamSID != "" && (b.streamSID != sid || b.streamTurn != turn || b.streamKind != kind)) && b.streamBuf.Len() > 0 {
		flushSID = b.streamSID
		flushTurn = b.streamTurn
		flushKind = b.streamKind
		flushText = b.streamBuf.String()
		b.streamBuf.Reset()
	}
	b.streamSID = sid
	b.streamTurn = turn
	b.streamKind = kind
	b.streamBuf.WriteString(text)
	if b.streamBuf.Len() >= streamCoalesceMaxBytes {
		if b.streamTimer != nil {
			b.streamTimer.Stop()
			b.streamTimer = nil
		}
		curSID := b.streamSID
		curTurn := b.streamTurn
		curKind := b.streamKind
		curText := b.streamBuf.String()
		b.streamBuf.Reset()
		b.streamSID = ""
		b.streamTurn = ""
		b.streamKind = ""
		b.streamMu.Unlock()
		if flushText != "" {
			b.dispatchStreamDelta(flushSID, flushTurn, flushKind, flushText)
		}
		b.dispatchStreamDelta(curSID, curTurn, curKind, curText)
		return
	}
	if !b.streamStopped && b.streamTimer == nil {
		b.streamTimer = time.AfterFunc(streamCoalesceInterval, b.flushStreamDelta)
	}
	b.streamMu.Unlock()

	if flushText != "" {
		b.dispatchStreamDelta(flushSID, flushTurn, flushKind, flushText)
	}
}

func (b *Backend) flushStreamDelta() {
	b.streamMu.Lock()
	if b.streamTimer != nil {
		b.streamTimer.Stop()
		b.streamTimer = nil
	}
	sid := b.streamSID
	turn := b.streamTurn
	kind := b.streamKind
	text := b.streamBuf.String()
	b.streamBuf.Reset()
	b.streamSID = ""
	b.streamTurn = ""
	b.streamKind = ""
	b.streamMu.Unlock()

	if text != "" {
		b.dispatchStreamDelta(sid, turn, kind, text)
	}
}

// dropStreamDelta 丢弃指定会话/turn 还在合并缓冲里的残帧。
// 插话时旧 turn 的权威全文由 turn_interrupted.partial_text 携带，残帧不能再发，
// 否则会混进新一轮的气泡里造成双流串字。turn 为空表示不限制。
func (b *Backend) dropStreamDelta(sid, turn string) {
	b.streamMu.Lock()
	defer b.streamMu.Unlock()
	if b.streamSID != "" && b.streamSID == sid && (turn == "" || b.streamTurn == turn) {
		if b.streamTimer != nil {
			b.streamTimer.Stop()
			b.streamTimer = nil
		}
		b.streamBuf.Reset()
		b.streamSID = ""
		b.streamTurn = ""
		b.streamKind = ""
	}
}

func (b *Backend) stopStreamCoalescer() {
	b.streamMu.Lock()
	b.streamStopped = true
	if b.streamTimer != nil {
		b.streamTimer.Stop()
		b.streamTimer = nil
	}
	sid := b.streamSID
	turn := b.streamTurn
	kind := b.streamKind
	text := b.streamBuf.String()
	b.streamBuf.Reset()
	b.streamSID = ""
	b.streamTurn = ""
	b.streamKind = ""
	b.streamMu.Unlock()

	if text != "" {
		b.dispatchStreamDelta(sid, turn, kind, text)
	}
}

func (b *Backend) dispatchStreamDelta(sid, turn, kind, text string) {
	b.pushRemoteDelta(sid, kind, text)
	b.dispatch("agentEvent", map[string]interface{}{
		"kind":       kind,
		"session_id": sid,
		"turn_id":    turn,
		"text":       text,
		"id":         "",
		"name":       "",
		"args":       "",
		"err":        false,
	})
}

// emitFor 带会话 ID 的事件路由：后台会话的流式事件也会发到页面，
// UI 只渲染当前会话，其他会话只更新侧栏运行状态。
func (b *Backend) emitFor(sid string, ev agent.Event) {
	rt := b.runtimeFor(sid)
	rt.recordEvent(ev)
	if ev.Kind == "reasoning" || ev.Kind == "content" {
		b.enqueueStreamDelta(sid, ev.TurnID, ev.Kind, ev.Text)
		return
	}
	if ev.Kind == "turn_interrupted" || ev.Kind == "turn_soft_steered" {
		// 丢弃旧 turn 仍在合并缓冲里的残帧；权威草稿由 turn_interrupted 的 partial_text 携带。
		b.dropStreamDelta(sid, ev.TurnID)
	} else {
		b.flushStreamDelta()
	}
	b.flushRemoteStream()
	b.pushRemoteBoundary(sid, ev)
	core.Logf("webchat: event session=%s kind=%s turn=%s", sid, ev.Kind, ev.TurnID)
	msg := map[string]interface{}{
		"kind":       ev.Kind,
		"session_id": sid,
		"turn_id":    ev.TurnID,
		"text":       ev.Text,
		"id":         ev.ID,
		"name":       ev.Name,
		"args":       ev.Args,
		"err":        ev.Err,
	}
	if ev.Dur > 0 {
		msg["dur_ms"] = ev.Dur.Milliseconds()
	}
	if ev.Detail != "" {
		msg["detail"] = ev.Detail
	}
	switch ev.Kind {
	case "turn_start":
		msg["steer"] = ev.Steer
		if ev.SteerText != "" {
			// 仅在旧 turn 没有走 turn_interrupted（自然结束竞态/已停止）时携带，
			// 前端据此补画插话用户气泡，避免与 turn_interrupted 重复。
			msg["steer_message"] = ev.SteerText
		}
	case "turn_interrupted":
		msg["new_turn_id"] = ev.NewTurnID
		msg["partial_text"] = ev.Partial
		msg["steer_message"] = ev.SteerText
		msg["reason"] = ev.Reason
		// 截断草稿与插话消息已写入引擎历史：异步落盘，不在引擎/UI 线程上做磁盘 I/O。
		b.saveSessionAsync(sid)
	case "turn_soft_steered":
		msg["new_turn_id"] = ev.NewTurnID
		msg["steer_message"] = ev.SteerText
		msg["reason"] = ev.Reason
		b.saveSessionAsync(sid)
	case "turn_end":
		msg["usage"] = map[string]interface{}{
			"prompt_tokens":     ev.Usage.PromptTokens,
			"completion_tokens": ev.Usage.CompletionTokens,
			"total_tokens":      ev.Usage.TotalTokens,
			"cached_tokens":     ev.Usage.CachedTokens,
		}
		// The LLM client clears its effort after a reasoning-only fallback.
		// Persist that capability downgrade so the next launch does not pay
		// for the same failed effort on every turn.
		if b.cfg != nil && rt != nil && rt.eng != nil && rt.eng.Client != nil &&
			strings.TrimSpace(b.cfg.ReasoningEffort) != "" &&
			strings.TrimSpace(b.cfg.ReasoningEffort) != "auto" &&
			strings.TrimSpace(rt.eng.Client.ReasoningEffort) == "" {
			b.cfg.ReasoningEffort = "auto"
			if err := b.cfg.Save(); err != nil {
				b.reportPersistError("配置", err)
			}
			core.PublishConfig(b.cfg)
			msg["effort_fallback"] = true
			core.Logf("webchat: reasoning effort downgraded to auto after fallback")
		}
		// turn_end 在引擎循环退出前即时保存一次并标记 endSaved，
		// onSessionRunDone 看到标记后不再重复整份保存（此前同一轮会连存两次）。
		if err := b.saveSessionByID(sid); err == nil {
			if rt != nil {
				rt.markEndSaved()
			}
			b.dispatch("sessionsChanged", b.sessionsView())
		}
	case "error", "budget":
		if err := b.saveSessionByID(sid); err == nil {
			if rt != nil {
				rt.markEndSaved()
			}
			b.dispatch("sessionsChanged", b.sessionsView())
		}
	}
	b.dispatch("agentEvent", msg)
}

// saveSessionAsync 异步单飞保存会话：同一次插话只保留一个保存 goroutine，
// 期间再次触发只置 dirty，由该 goroutine 循环补写，避免在机械硬盘上堆并发写。
func (b *Backend) saveSessionAsync(sid string) {
	rt := b.runtimeFor(sid)
	if rt == nil {
		return
	}
	rt.saveMu.Lock()
	if rt.saveRunning {
		rt.saveAgain = true
		rt.saveMu.Unlock()
		return
	}
	rt.saveRunning = true
	rt.saveMu.Unlock()
	core.SafeGo("webchat:steer-save", func() {
		for {
			if err := b.saveSessionByID(sid); err == nil {
				b.dispatch("sessionsChanged", b.sessionsView())
			}
			rt.saveMu.Lock()
			if rt.saveAgain {
				rt.saveAgain = false
				rt.saveMu.Unlock()
				continue
			}
			rt.saveRunning = false
			rt.saveMu.Unlock()
			return
		}
	})
}

func (b *Backend) dispatch(fn string, v interface{}) {
	if b.dispatchFn != nil {
		b.dispatchFn(fn, v)
		return
	}
	if b.w == nil {
		return
	}
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	script := "window." + fn + "(" + string(data) + ")"
	b.w.Dispatch(func() {
		b.w.Eval(script)
	})
}

func workDir(cfg *core.Config) string {
	if strings.TrimSpace(cfg.WorkDir) != "" {
		return cfg.WorkDir
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

// startFullscreen 决定启动时是否直接全屏。默认关闭（普通窗口启动）；
// WIN7H_FULLSCREEN=1/true/on/yes 时开启启动即全屏。
func startFullscreen() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("WIN7H_FULLSCREEN")))
	switch v {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

func resolveRuntime() (string, error) {
	if v := strings.TrimSpace(os.Getenv("WIN7H_WEBVIEW2_RUNTIME")); v != "" {
		if abs, err := filepath.Abs(v); err == nil && hasRuntime(abs) {
			return abs, nil
		}
		return "", fmt.Errorf("WIN7H_WEBVIEW2_RUNTIME 指向的目录没有 msedgewebview2.exe：%s", v)
	}
	arch := "x64"
	if runtime.GOARCH == "386" {
		arch = "x86"
	}
	exeDir := "."
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	candidates := []string{
		filepath.Join(exeDir, "WebView2", runtimeVersion, arch),
		filepath.Join("third_party", "webview2", "runtime", runtimeVersion, arch),
		filepath.Join(exeDir, "..", "third_party", "webview2", "runtime", runtimeVersion, arch),
	}
	for _, p := range candidates {
		if abs, err := filepath.Abs(p); err == nil && hasRuntime(abs) {
			return abs, nil
		}
	}
	return "", fmt.Errorf("查找路径：\n%s", strings.Join(candidates, "\n"))
}

func hasRuntime(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "msedgewebview2.exe"))
	return err == nil && !st.IsDir()
}

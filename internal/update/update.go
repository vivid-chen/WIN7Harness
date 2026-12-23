package update

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"win7harness/internal/core"
)

// —— 更新检查 ——
//
// 只做三件事：读清单、比版本、下载并校验。**不自动替换正在运行的 exe**。
// 原因很实际：正在运行的 exe 被系统锁着，任何"自动升级"都得先退出自己、
// 再靠外部进程换文件，中途断电就剩一个坏包，用户下不来也回不去。
// 这里把新版本下载到 updates 目录并校验 SHA256，然后告诉用户路径，
// 由用户决定什么时候替换——比替他冒险划算。

// UpdateFile 一个可下载的构建产物。
type UpdateFile struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// UpdateManifest 发布清单（放在任意 HTTP 可达位置，JSON）。
type UpdateManifest struct {
	Version     string `json:"version"`
	Notes       string `json:"notes,omitempty"`
	PageURL     string `json:"page_url,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	// TUF-lite 元数据：过期时间、最低可升级版本、单调序号。
	// 老客户端不认识这些字段，会忽略；正式发布同时签 v1/v2 两份签名。
	NotAfter   string                `json:"not_after,omitempty"`   // RFC3339
	MinVersion string                `json:"min_version,omitempty"` // 当前版本低于它时拒绝升级
	Sequence   int64                 `json:"sequence,omitempty"`    // 单调递增，防重放
	Files      map[string]UpdateFile `json:"files"`
	// SignatureV2 是对包含 TUF-lite 字段的 v2 payload 的签名。
	// P3 起只接受 signature_v2；v1 signature 兼容分支已移除。
	SignatureV2 string `json:"signature_v2,omitempty"`
}

// UpdatePublicKey 是发布公钥（base64，32 字节 Ed25519）。
// 为空表示开发构建，跳过验签并写一条日志；正式构建应由 build.sh 注入。
var UpdatePublicKey string

// ReleaseBuild 由发布构建注入（prod / dev）；prod 时强制 fail-closed：
// 禁止 GitHub 更新源与默认公网清单，必须显式配置内网更新源（D-064-18）。
var ReleaseBuild = "dev"

// IsReleaseBuild 是否为正式（内网）构建。
func IsReleaseBuild() bool { return strings.TrimSpace(ReleaseBuild) == "prod" }

var updateKeyWarnOnce sync.Once

// DefaultManifestURL 默认清单地址（可在配置里覆盖）。
// 指向本仓库 Release 的固定 asset 链接：latest 会随最新 Release 滚动，
// 且 github.com 的连通性优于 raw.githubusercontent.com。
const DefaultManifestURL = "https://github.com/MC5lan/WIN7Harness/releases/latest/download/latest.json"

// canonicalManifestPayloadV2 序列化被签名保护的字段：版本、说明、页面、
// 发布时间、TUF-lite 元数据与各架构文件（URL/SHA256/大小）。
// 不包含签名本身，避免自引用；json.Marshal 对 map key 排序，
// 因此发布端与客户端得到完全一致的字节。
func canonicalManifestPayloadV2(m *UpdateManifest) ([]byte, error) {
	if m == nil {
		return nil, errors.New("更新清单为空")
	}
	type payload struct {
		Version     string                `json:"version"`
		Notes       string                `json:"notes,omitempty"`
		PageURL     string                `json:"page_url,omitempty"`
		PublishedAt string                `json:"published_at,omitempty"`
		NotAfter    string                `json:"not_after,omitempty"`
		MinVersion  string                `json:"min_version,omitempty"`
		Sequence    int64                 `json:"sequence,omitempty"`
		Files       map[string]UpdateFile `json:"files"`
	}
	return json.Marshal(payload{
		Version:     m.Version,
		Notes:       m.Notes,
		PageURL:     m.PageURL,
		PublishedAt: m.PublishedAt,
		NotAfter:    m.NotAfter,
		MinVersion:  m.MinVersion,
		Sequence:    m.Sequence,
		Files:       m.Files,
	})
}

// SignUpdateManifest 用发布私钥给清单签名。发布工具 cmd/updatesign 使用。
// 只生成 v2（含 TUF-lite 字段）签名；v1 signature 兼容分支已移除。
func SignUpdateManifest(m *UpdateManifest, priv ed25519.PrivateKey) error {
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("Ed25519 私钥长度不正确")
	}
	payload, err := canonicalManifestPayloadV2(m)
	if err != nil {
		return err
	}
	m.SignatureV2 = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload))
	return nil
}

// VerifyUpdateManifest 用公钥验证清单签名。
// P3 起只接受 signature_v2；缺失时直接拒绝，不再回退到 v1 signature。
func VerifyUpdateManifest(m *UpdateManifest, pubKey string) error {
	pubKey = strings.TrimSpace(pubKey)
	if pubKey == "" {
		return errors.New("没有配置更新公钥")
	}
	if m == nil {
		return errors.New("更新清单为空")
	}
	pub, err := base64.StdEncoding.DecodeString(pubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("更新公钥不是合法的 Ed25519 base64（应为 32 字节）")
	}

	sigText := strings.TrimSpace(m.SignatureV2)
	if sigText == "" {
		return errors.New("更新清单缺少 signature_v2（v1 signature 兼容已移除）")
	}
	payload, err := canonicalManifestPayloadV2(m)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(sigText)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("更新清单签名不是合法的 Ed25519 base64（应为 64 字节）")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), payload, sig) {
		return errors.New("更新清单签名不匹配（可能被篡改或清单已过期）")
	}
	return nil
}

// ParseUpdateManifest 解析清单 JSON；缺版本号视为坏清单。
func ParseUpdateManifest(b []byte) (*UpdateManifest, error) {
	var m UpdateManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("清单不是合法 JSON：%v", err)
	}
	m.Version = strings.TrimSpace(m.Version)
	if m.Version == "" {
		return nil, errors.New("清单缺少 version 字段")
	}
	if _, _, _, _, err := core.ParseVersion(m.Version); err != nil {
		return nil, fmt.Errorf("清单版本号不可解析：%q", m.Version)
	}
	if strings.TrimSpace(m.NotAfter) != "" {
		if _, err := time.Parse(time.RFC3339, strings.TrimSpace(m.NotAfter)); err != nil {
			return nil, fmt.Errorf("清单 not_after 不是 RFC3339 时间：%q", m.NotAfter)
		}
	}
	if strings.TrimSpace(m.MinVersion) != "" {
		if _, _, _, _, err := core.ParseVersion(m.MinVersion); err != nil {
			return nil, fmt.Errorf("清单 min_version 不可解析：%q", m.MinVersion)
		}
	}
	if m.Sequence < 0 {
		return nil, errors.New("清单 sequence 不能为负数")
	}
	return &m, nil
}

// UpdateFetcher 取清单的函数，注入以便测试与复用代理/TLS 设置。
type UpdateFetcher func(url string) ([]byte, error)

// HTTPFetcher 用内置 http 客户端取清单；超时 30 秒，失败不重试
// （更新检查是后台小事，卡住主流程才叫问题；镜像站冷启动可能超过 15 秒）。
func HTTPFetcher(url string) ([]byte, error) {
	client := core.NetworkHTTPClient(30 * time.Second)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Win7Harness/"+core.Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("清单请求失败：HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return body, nil
}

// fetchCandidates 依次尝试候选地址（镜像优先、直连兜底），返回首个成功结果。
func fetchCandidates(urls []string, fetch UpdateFetcher) ([]byte, error) {
	if fetch == nil {
		fetch = HTTPFetcher
	}
	var lastErr error
	for _, u := range urls {
		if strings.TrimSpace(u) == "" {
			continue
		}
		b, err := fetch(u)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载地址")
	}
	return nil, lastErr
}

// fetchWithMirror 对 GitHub 地址走镜像站优先、直连兜底；其它地址原样请求。
func fetchWithMirror(u string, fetch UpdateFetcher) ([]byte, error) {
	return fetchCandidates(core.GitHubMirrorCandidates(u), fetch)
}

// CheckUpdate 拉清单并与当前版本比较，返回清单与"是否有更新"。
func CheckUpdate(currentVersion, manifestURL string, fetch UpdateFetcher) (*UpdateManifest, bool, error) {
	if fetch == nil {
		fetch = HTTPFetcher
	}
	if strings.TrimSpace(manifestURL) == "" {
		if IsReleaseBuild() {
			return nil, false, errors.New("正式包未配置 update_url，已禁止回退公网更新源")
		}
		manifestURL = DefaultManifestURL
	}
	body, err := fetchWithMirror(manifestURL, fetch)
	if err != nil {
		return nil, false, err
	}
	m, err := ParseUpdateManifest(body)
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(UpdatePublicKey) == "" {
		updateKeyWarnOnce.Do(func() {
			core.Logf("update: 未配置 UpdatePublicKey，跳过清单验签（仅开发构建；正式发布请注入公钥）")
		})
	} else if err := VerifyUpdateManifest(m, UpdatePublicKey); err != nil {
		return nil, false, fmt.Errorf("更新清单验签失败：%w", err)
	}
	if IsLegacyCandidate(currentVersion, m.Version) {
		return m, false, nil
	}
	cmp, err := core.CompareVersion(m.Version, currentVersion)
	if err != nil {
		return nil, false, err
	}
	if cmp <= 0 {
		return m, false, nil
	}
	if err := checkUpdatePolicy(m, currentVersion); err != nil {
		return nil, false, err
	}
	return m, true, nil
}

type updateState struct {
	Sequence int64  `json:"sequence"`
	Version  string `json:"version"`
}

func updateStatePath() string { return filepath.Join(core.LocalDataDir(), "update-state.json") }

func loadUpdateState() (updateState, error) {
	b, err := os.ReadFile(updateStatePath())
	if os.IsNotExist(err) {
		return updateState{}, nil
	}
	if err != nil {
		return updateState{}, err
	}
	if strings.TrimSpace(string(b)) == "" {
		return updateState{}, nil
	}
	var st updateState
	if err := json.Unmarshal(b, &st); err != nil {
		return updateState{}, fmt.Errorf("更新状态损坏：%w", err)
	}
	return st, nil
}

func saveUpdateState(st updateState) error {
	p := updateStatePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return core.WriteFileAtomic(p, b, 0o644)
}

// checkUpdatePolicy 执行 TUF-lite 策略：过期时间、最低可升级版本、单调序号。
// 只在确认"这是一个更新版本"之后调用，避免旧清单干扰已升级用户。
func checkUpdatePolicy(m *UpdateManifest, currentVersion string) error {
	if m == nil {
		return errors.New("更新清单为空")
	}
	// 正式构建（注入了公钥）的 v2.1+ 客户端只接受带 signature_v2 的清单。
	// 旧客户端（v2.0.x）没有这段代码，仍用 v1 完成第一次升级；删除字段降级
	// 只对旧客户端成立，不能成为新客户端的回退路径。开发构建没有公钥，
	// 跳过签名要求（由 internal/update/sign_test.go 覆盖签名路径）。
	if strings.TrimSpace(UpdatePublicKey) != "" && strings.TrimSpace(m.SignatureV2) == "" {
		return errors.New("当前客户端要求更新清单带 signature_v2；v1-only 清单可能被删除保护字段后降级/重放")
	}
	if na := strings.TrimSpace(m.NotAfter); na != "" {
		t, err := time.Parse(time.RFC3339, na)
		if err != nil {
			return fmt.Errorf("更新清单 not_after 不可解析：%w", err)
		}
		if time.Now().After(t) {
			return fmt.Errorf("更新清单已过期（not_after=%s），拒绝升级", na)
		}
	}
	if mv := strings.TrimSpace(m.MinVersion); mv != "" {
		cmp, err := core.CompareVersion(currentVersion, mv)
		if err != nil {
			return err
		}
		if cmp < 0 {
			return fmt.Errorf("当前版本 %s 低于最低升级版本 %s，请先手动升级到该版本", currentVersion, mv)
		}
	}
	st, err := loadUpdateState()
	if err != nil {
		return fmt.Errorf("读取更新状态失败：%w", err)
	}
	if m.Sequence > 0 {
		if m.Sequence < st.Sequence {
			return fmt.Errorf("更新清单序号回退（%d < %d），可能被重放", m.Sequence, st.Sequence)
		}
		if m.Sequence == st.Sequence && st.Version != "" && m.Version != st.Version {
			return fmt.Errorf("更新清单序号相同但版本不同（%s vs %s），拒绝", m.Version, st.Version)
		}
		if m.Sequence > st.Sequence {
			if err := saveUpdateState(updateState{Sequence: m.Sequence, Version: m.Version}); err != nil {
				return fmt.Errorf("记录更新序号失败：%w", err)
			}
		}
	}
	return nil
}

// FileFor 取对应架构的下载项。
func (m *UpdateManifest) FileFor(arch string) (UpdateFile, bool) {
	if m == nil || len(m.Files) == 0 {
		return UpdateFile{}, false
	}
	if f, ok := m.Files[arch]; ok && f.URL != "" {
		return f, true
	}
	// 用户机器是 386 但发布只提供 amd64 时，不要"善意"降级下载——
	// 装上去会直接启动失败，返回 false 让上层说清楚，比错装好。
	return UpdateFile{}, false
}

// UpdatesDir 更新包下载目录。
func UpdatesDir() string { return filepath.Join(core.LocalDataDir(), "updates") }

// DownloadUpdate 下载并校验一个更新包，返回本地绝对路径。
// 校验失败会删掉半个文件，避免用户拿一个坏 exe 去覆盖正在用的版本。
func DownloadUpdate(f UpdateFile, arch string, fetch UpdateFetcher) (string, error) {
	if f.URL == "" {
		return "", errors.New("清单里没有这个架构的下载地址")
	}
	if fetch == nil {
		fetch = func(u string) ([]byte, error) {
			client := core.NetworkHTTPClient(5 * time.Minute)
			req, err := http.NewRequest("GET", u, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "Win7Harness/"+core.Version)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				return nil, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
			}
			// 多读 1 字节：刚好 200MB 是合法包，读到 200MB+1 就说明被截断/包超限，
			// 不能把半拉条 exe 当好包装上去。
			const maxSize = 200 << 20
			b, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
			if err != nil {
				return nil, err
			}
			if len(b) > maxSize {
				return nil, errors.New("更新包超过 200MB，已拒绝（文件过大或清单有误）")
			}
			return b, nil
		}
	}
	data, err := fetchCandidates(core.GitHubMirrorCandidates(f.URL), fetch)
	if err != nil {
		return "", err
	}
	if len(data) < 1024 {
		return "", fmt.Errorf("下载内容过小（%d 字节），可能不是可执行文件", len(data))
	}
	if f.Size > 0 && int64(len(data)) != f.Size {
		return "", fmt.Errorf("更新包大小不符：清单 %d 字节，实际 %d 字节", f.Size, len(data))
	}
	// SHA256 是唯一可靠的完整性防线（架构头校验兜不住“半拉条 PE”）。
	// 清单没写 sha256：fail-closed，拒绝安装——此前是静默跳过校验。
	want := strings.ToLower(strings.TrimSpace(f.SHA256))
	if want == "" {
		return "", errors.New("更新清单没有提供 SHA256，拒绝安装（无法验证完整性）；发布方需要为每个文件生成 SHA256 并写入清单")
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != want {
		return "", fmt.Errorf("SHA256 校验失败：期望 %s，实际 %s", want[:12]+"…", got[:12]+"…")
	}
	dir := UpdatesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := fmt.Sprintf("Win7Harness-%s-%s.exe", arch, time.Now().Format("20060102-150405"))
	p := filepath.Join(dir, name)
	tmp := p + ".part"
	if err := core.WriteFileAtomic(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return p, nil
}

// ShortNotes 返回清单说明的首行摘要（最多 120 字），供提示条使用。
func (m *UpdateManifest) ShortNotes() string {
	if m == nil {
		return ""
	}
	notes := strings.TrimSpace(m.Notes)
	if notes == "" {
		return ""
	}
	line := strings.SplitN(notes, "\n", 2)[0]
	r := []rune(strings.TrimSpace(line))
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return string(r)
}

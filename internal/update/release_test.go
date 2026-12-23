package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// prod 构建必须 fail-closed：禁止 GitHub 源与默认公网清单（D-064-18）。
func TestReleaseBuildFailClosed(t *testing.T) {
	old := ReleaseBuild
	ReleaseBuild = "prod"
	defer func() { ReleaseBuild = old }()

	if _, _, err := CheckUpdate("1.0.0", "", nil); err == nil {
		t.Fatal("正式包空 update_url 应失败，不得回退 DefaultManifestURL")
	}
	if _, _, err := CheckUpdateAny("1.0.0", "", "", "", nil); err == nil {
		t.Fatal("正式包空 update_source 应失败，不得回退 GitHub")
	}
	if _, _, err := CheckUpdateAny("1.0.0", "github", "", "", nil); err == nil {
		t.Fatal("正式包 github 更新源应失败")
	}
	if _, _, err := CheckUpdateAny("1.0.0", "manifest", "", "", nil); err == nil {
		t.Fatal("正式包 manifest 更新源空 URL 应失败")
	}
}

// 正式包显式配置内网 manifest 源时可正常验签更新。
func TestReleaseBuildIntranetManifestWorks(t *testing.T) {
	old := ReleaseBuild
	oldKey := UpdatePublicKey
	ReleaseBuild = "prod"
	defer func() { ReleaseBuild = old; UpdatePublicKey = oldKey }()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	UpdatePublicKey = base64.StdEncoding.EncodeToString(pub)
	m := &UpdateManifest{
		Version:  "2.0.0",
		NotAfter: time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
		Sequence: 10,
		Files: map[string]UpdateFile{"amd64": {
			URL:    "https://intranet:8443/ai/client/win7/WIN7Harness-amd64.exe",
			SHA256: strings.Repeat("a", 64),
		}},
		Notes: "修复 < > & 转义",
	}
	if err := SignUpdateManifest(m, priv); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("更新 GET 不得带 Authorization：%s", r.Header.Get("Authorization"))
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	check, newer, err := CheckUpdateAny("1.0.0", "manifest", "", srv.URL+"/latest.json", nil)
	if err != nil || !newer || check == nil {
		t.Fatalf("内网 manifest 更新失败：newer=%v err=%v", newer, err)
	}
	if check.Version != "2.0.0" || check.Source != "manifest" {
		t.Fatalf("更新检查返回异常：%+v", check)
	}
}

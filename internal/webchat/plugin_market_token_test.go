package webchat

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"win7harness/internal/core"
	"win7harness/pkg/plugin"
)

// 仅制品 ZIP 下载带 plugin_index_token Bearer；no token 时不带（index/sig 匿名）。
func TestDownloadMarketPackageCarriesToken(t *testing.T) {
	payload := []byte("intranet-plugin-zip-payload")
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	tmp, err := os.CreateTemp(t.TempDir(), "pkg")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()

	b := &Backend{cfg: &core.Config{PluginIndexToken: "  sk-intranet  "}}
	size, got, err := b.downloadMarketPackage(tmp, srv.URL+"/plugin.zip",
		plugin.IndexPlugin{ID: "csv-tools"}, plugin.IndexVersion{Version: "0.1.0"}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(payload)) || got != want {
		t.Fatalf("下载结果不符：size=%d sha=%s", size, got)
	}
	if seen != "Bearer sk-intranet" {
		t.Fatalf("制品下载应带 Bearer，实际：%q", seen)
	}

	seen = ""
	b.cfg.PluginIndexToken = ""
	if _, _, err := b.downloadMarketPackage(tmp, srv.URL+"/plugin.zip",
		plugin.IndexPlugin{ID: "csv-tools"}, plugin.IndexVersion{Version: "0.1.0"}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if seen != "" {
		t.Fatalf("未配置 token 时不应带 Authorization，实际：%q", seen)
	}
}

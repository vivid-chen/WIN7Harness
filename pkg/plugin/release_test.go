package plugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"win7harness/internal/core"
	"win7harness/internal/update"
)

// prod 构建必须拒绝 GitHub 公网插件索引；内网索引可正常读取（D-064-18）。
func TestReleaseBuildRejectsPublicIndex(t *testing.T) {
	if !isPublicIndexURL(DefaultIndexURL) {
		t.Fatalf("默认索引应被识别为公网：%s", DefaultIndexURL)
	}
}

func TestReleaseBuildAllowsIntranetIndex(t *testing.T) {
	body := `{"schema_version":1,"plugins":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("索引 GET 不得带 Authorization")
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	opts := IndexOptions{URL: srv.URL + "/index.json", AllowUnsigned: true, Force: true}
	idx, _, err := FetchIndex(context.Background(), &core.Config{}, opts)
	if err != nil || idx == nil {
		t.Fatalf("内网索引读取失败：%v", err)
	}
}

// prod 模式下 FetchIndex 走默认公网源必须失败；内网源成功。
func TestProdFetchIndexRejectsPublicAndAllowsIntranet(t *testing.T) {
	old := update.ReleaseBuild
	update.ReleaseBuild = "prod"
	defer func() { update.ReleaseBuild = old }()

	if _, _, err := FetchIndex(context.Background(), &core.Config{}, IndexOptions{}); err == nil {
		t.Fatal("prod 构建默认公网索引应被拒绝")
	}
	if _, _, err := FetchIndex(context.Background(), &core.Config{}, IndexOptions{URL: DefaultIndexURL}); err == nil {
		t.Fatal("prod 构建显式 GitHub 索引应被拒绝")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"schema_version":1,"plugins":[]}`))
	}))
	defer srv.Close()
	idx, _, err := FetchIndex(context.Background(), &core.Config{},
		IndexOptions{URL: srv.URL + "/index.json", AllowUnsigned: true, Force: true})
	if err != nil || idx == nil {
		t.Fatalf("prod 构建内网索引应成功：%v", err)
	}
}

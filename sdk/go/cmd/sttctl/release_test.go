package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newGitHubStub 伪造 GitHub API：/releases/latest 可缺失，/releases 返回列表。
func newGitHubStub(t *testing.T, latest string, list string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/o/r/releases/latest":
			if latest == "" {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			w.Write([]byte(latest))
		case r.URL.Path == "/repos/o/r/releases":
			w.Write([]byte(list))
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/releases/tags/"):
			tag := strings.TrimPrefix(r.URL.Path, "/repos/o/r/releases/tags/")
			w.Write([]byte(`{"tag_name":"` + tag + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GITHUB_API_URL", srv.URL)
}

func TestFetchReleasePrefersLatest(t *testing.T) {
	newGitHubStub(t, `{"tag_name":"v1.2.3"}`, `[]`)
	rel, err := fetchRelease(context.Background(), "o/r", "")
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v1.2.3" {
		t.Fatalf("tag = %q", rel.TagName)
	}
}

// 只有预发布版时，/releases/latest 是 404，必须回退到列表。
func TestFetchReleaseFallsBackToPrerelease(t *testing.T) {
	newGitHubStub(t, "", `[
		{"tag_name":"v0.0.1-rc1","draft":false},
		{"tag_name":"v0.0.1-rc0","draft":false}
	]`)
	rel, err := fetchRelease(context.Background(), "o/r", "")
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v0.0.1-rc1" {
		t.Fatalf("tag = %q", rel.TagName)
	}
}

func TestFetchReleaseSkipsDrafts(t *testing.T) {
	newGitHubStub(t, "", `[
		{"tag_name":"v0.0.2-rc1","draft":true},
		{"tag_name":"v0.0.1-rc1","draft":false}
	]`)
	rel, err := fetchRelease(context.Background(), "o/r", "")
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v0.0.1-rc1" {
		t.Fatalf("应跳过 draft，得到 %q", rel.TagName)
	}
}

func TestFetchReleaseEmptyRepo(t *testing.T) {
	newGitHubStub(t, "", `[]`)
	if _, err := fetchRelease(context.Background(), "o/r", ""); err == nil {
		t.Fatal("没有任何 release 时应报错")
	}
}

func TestFetchReleaseByTag(t *testing.T) {
	newGitHubStub(t, "", `[]`)
	rel, err := fetchRelease(context.Background(), "o/r", "v0.0.1-rc1")
	if err != nil {
		t.Fatal(err)
	}
	if rel.TagName != "v0.0.1-rc1" {
		t.Fatalf("tag = %q", rel.TagName)
	}
}

// 预发布版比正式版小：0.0.1-rc1 < 0.0.1
func TestPrereleaseOrdering(t *testing.T) {
	if !isNewer("v0.0.1-rc1", "v0.0.1") {
		t.Fatal("v0.0.1 应比 v0.0.1-rc1 新")
	}
	if isNewer("v0.0.1", "v0.0.1-rc1") {
		t.Fatal("v0.0.1-rc1 不应比 v0.0.1 新")
	}
}

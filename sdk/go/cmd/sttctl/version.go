package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// 由构建参数注入：-X main.version=v1.2.3 -X main.commit=abc1234 -X main.date=2026-11-30
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// defaultRepo 是发布 release 的仓库（sttctl upgrade 会从这里下载）。
const defaultRepo = "dezhishen/i-stt"

// moduleVersion 返回当前可比较的版本号；优先 ldflags，其次 go install 的模块版本。
func moduleVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

// ---------------------------------------------------------------- semver

type semver struct {
	major, minor, patch int
	pre                 string
}

func parseSemver(s string) (semver, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	pre := ""
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre, s = s[i+1:], s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return semver{}, false
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return semver{}, false
		}
		n[i] = v
	}
	return semver{major: n[0], minor: n[1], patch: n[2], pre: pre}, true
}

// compare 返回 -1 / 0 / 1：a < b、a == b、a > b。
func (a semver) compare(b semver) int {
	for _, d := range [...]int{a.major - b.major, a.minor - b.minor, a.patch - b.patch} {
		if d < 0 {
			return -1
		}
		if d > 0 {
			return 1
		}
	}
	// 同号时预发布版更低：1.2.3-rc1 < 1.2.3
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	default:
		return strings.Compare(a.pre, b.pre)
	}
}

func (a semver) String() string {
	s := fmt.Sprintf("v%d.%d.%d", a.major, a.minor, a.patch)
	if a.pre != "" {
		s += "-" + a.pre
	}
	return s
}

// isNewer 判断 latest 是否比 current 新；任一无法解析时返回 false。
func isNewer(current, latest string) bool {
	c, ok1 := parseSemver(current)
	l, ok2 := parseSemver(latest)
	if !ok1 || !ok2 {
		return false
	}
	return l.compare(c) > 0
}

// ---------------------------------------------------------------- GitHub release

type ghAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Name    string    `json:"name"`
	HTMLURL string    `json:"html_url"`
	Assets  []ghAsset `json:"assets"`
}

func githubAPIBase() string { return envOr("GITHUB_API_URL", "https://api.github.com") }

func githubToken() string {
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		return t
	}
	return os.Getenv("GH_TOKEN")
}

// fetchRelease 取最新 release（tag 为空）或指定 tag 的 release。
func fetchRelease(ctx context.Context, repo, tag string) (*ghRelease, error) {
	base := githubAPIBase()
	url := fmt.Sprintf("%s/repos/%s/releases/latest", base, repo)
	if tag != "" {
		url = fmt.Sprintf("%s/repos/%s/releases/tags/%s", base, repo, tag)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if t := githubToken(); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}

	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", url, err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		if tag == "" {
			return nil, fmt.Errorf("仓库 %s 还没有发布任何 release（打 tag 触发 release 工作流后再试）", repo)
		}
		return nil, fmt.Errorf("仓库 %s 上没有 tag %s 的 release", repo, tag)
	default:
		return nil, fmt.Errorf("GitHub API 返回 %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel ghRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("解析 release 失败: %w", err)
	}
	if rel.TagName == "" {
		return nil, fmt.Errorf("release 里没有 tag_name")
	}
	return &rel, nil
}

// ---------------------------------------------------------------- version

func cmdVersion(args []string) (int, error) {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var offline, check bool
	var repo string
	fs.BoolVar(&offline, "offline", false, "不连接服务，只打印 CLI 版本")
	fs.BoolVar(&check, "check", false, "检查 GitHub 上是否有新版本")
	fs.StringVar(&repo, "repo", envOr("STTCTL_REPO", defaultRepo), "GitHub 仓库 owner/repo")
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}

	cur := moduleVersion()
	payload := map[string]any{
		"cli_version": cur,
		"cli_commit":  commit,
		"cli_date":    date,
		"go_version":  runtime.Version(),
		"platform":    runtime.GOOS + "/" + runtime.GOARCH,
	}
	done := func(code int, err error) (int, error) {
		if c.jsonOut {
			if jerr := printJSON(payload); jerr != nil {
				return code, jerr
			}
		}
		return code, err
	}

	if !c.jsonOut {
		fmt.Printf("sttctl %s (commit %s, built %s)\n", cur, commit, date)
		fmt.Printf("平台 %s/%s · %s\n", runtime.GOOS, runtime.GOARCH, runtime.Version())
	}

	if !offline {
		h, err := c.newClient().Health(context.Background())
		if err != nil {
			return done(1, fmt.Errorf("服务端不可达: %w", err))
		}
		payload["server_version"] = h.Version
		payload["server_device"] = h.Device
		if !c.jsonOut {
			fmt.Printf("服务端 %s (device=%s)\n", orDash(h.Version), h.Device)
		}
	}

	if check {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rel, err := fetchRelease(ctx, repo, "")
		if err != nil {
			return done(1, err)
		}
		payload["latest_version"] = rel.TagName
		payload["update_available"] = isNewer(cur, rel.TagName)
		if !c.jsonOut {
			fmt.Printf("最新版本 %s\n", rel.TagName)
		}
		if isNewer(cur, rel.TagName) {
			if !c.jsonOut {
				fmt.Println("有新版本可用，运行 sttctl upgrade 升级")
			}
			return done(exitUpdate, nil)
		}
		if !c.jsonOut {
			fmt.Println("已是最新版本")
		}
	}

	return done(0, nil)
}

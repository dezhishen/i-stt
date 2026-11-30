package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	checksumAsset = "checksums.txt"
	maxBinarySize = 128 << 20 // 128MB
)

// assetName 是本仓库 release 里的二进制命名约定，必须与 release.yml 保持一致。
func assetName(goos, goarch string) string {
	name := fmt.Sprintf("sttctl-%s-%s", goos, goarch)
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

func cmdUpgrade(args []string) (int, error) {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	var (
		check, force bool
		to, repo     string
		timeout      time.Duration
	)
	fs.BoolVar(&check, "check", false, "只检查是否有新版本，不安装")
	fs.BoolVar(&force, "force", false, "当前版本无法比较时也强制安装")
	fs.StringVar(&to, "to", "", "安装指定版本（如 v1.2.3）")
	fs.StringVar(&repo, "repo", envOr("STTCTL_REPO", defaultRepo), "GitHub 仓库 owner/repo")
	fs.DurationVar(&timeout, "timeout", 5*time.Minute, "下载超时")
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	rel, err := fetchRelease(ctx, repo, to)
	if err != nil {
		return 1, err
	}

	cur := moduleVersion()
	curSV, curOK := parseSemver(cur)
	latestSV, latestOK := parseSemver(rel.TagName)
	if !latestOK {
		return 1, fmt.Errorf("无法解析 release tag %q", rel.TagName)
	}

	fmt.Printf("当前版本 %s → 目标版本 %s\n", cur, rel.TagName)

	if check {
		if curOK && curSV.compare(latestSV) >= 0 {
			fmt.Println("已是最新版本")
			return 0, nil
		}
		fmt.Printf("有新版本可用: %s\n%s\n", rel.TagName, rel.HTMLURL)
		return exitUpdate, nil
	}

	if curOK && curSV.compare(latestSV) >= 0 && !force {
		fmt.Println("已是最新版本（--force 可强制重装）")
		return 0, nil
	}
	if !curOK && to == "" && !force {
		return 1, fmt.Errorf("当前版本 %q 无法比较，确认覆盖安装请加 --force", cur)
	}

	if err := installRelease(ctx, rel); err != nil {
		return 1, err
	}
	fmt.Printf("已升级到 %s\n", rel.TagName)
	return 0, nil
}

// installRelease 下载并原子替换当前可执行文件。
func installRelease(ctx context.Context, rel *ghRelease) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位当前可执行文件: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if strings.Contains(exe, "go-build") {
		return fmt.Errorf("%s 是 go run 的临时二进制，无法自我升级；请用 go install 或下载正式 release", exe)
	}

	want := assetName(runtime.GOOS, runtime.GOARCH)
	var asset *ghAsset
	for i := range rel.Assets {
		if rel.Assets[i].Name == want {
			asset = &rel.Assets[i]
			break
		}
	}
	if asset == nil {
		return fmt.Errorf("release %s 里没有 %s（可用: %s）", rel.TagName, want, strings.Join(assetNames(rel), ", "))
	}

	data, err := download(ctx, asset.URL, asset.Size)
	if err != nil {
		return fmt.Errorf("下载 %s 失败: %w", want, err)
	}
	if err := verifyChecksum(ctx, rel, want, data); err != nil {
		return err
	}

	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".sttctl-new-*")
	if err != nil {
		return fmt.Errorf("无法在 %s 创建临时文件（需要写权限，试试 sudo）: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, exe); err == nil {
		return nil
	} else {
		// Windows 下正在运行的 exe 不能被覆盖，先把它挪开再替换。
		old := exe + ".old"
		_ = os.Remove(old)
		if mvErr := os.Rename(exe, old); mvErr != nil {
			return fmt.Errorf("替换 %s 失败: %w", exe, err)
		}
		if rnErr := os.Rename(tmpName, exe); rnErr != nil {
			_ = os.Rename(old, exe) // 尽力回滚
			return fmt.Errorf("替换 %s 失败: %w", exe, rnErr)
		}
		_ = os.Remove(old)
		return nil
	}
}

// verifyChecksum 用 release 里的 checksums.txt 校验下载内容；没有该资产时只告警。
func verifyChecksum(ctx context.Context, rel *ghRelease, name string, data []byte) error {
	var cs *ghAsset
	for i := range rel.Assets {
		if rel.Assets[i].Name == checksumAsset {
			cs = &rel.Assets[i]
			break
		}
	}
	if cs == nil {
		fmt.Fprintf(os.Stderr, "警告: release 里没有 %s，跳过校验\n", checksumAsset)
		return nil
	}

	raw, err := download(ctx, cs.URL, cs.Size)
	if err != nil {
		return fmt.Errorf("下载 %s 失败: %w", checksumAsset, err)
	}
	want := ""
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			want = strings.ToLower(fields[0])
			break
		}
	}
	if want == "" {
		return fmt.Errorf("%s 里没有 %s 的校验值", checksumAsset, name)
	}

	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != want {
		return fmt.Errorf("sha256 校验失败：期望 %s，实际 %s", want, got)
	}
	return nil
}

func download(ctx context.Context, url string, expectSize int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxBinarySize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBinarySize {
		return nil, fmt.Errorf("文件超过 %d 字节上限", maxBinarySize)
	}
	if expectSize > 0 && int64(len(data)) != expectSize {
		return nil, fmt.Errorf("下载不完整：期望 %d 字节，实际 %d", expectSize, len(data))
	}
	return data, nil
}

func assetNames(rel *ghRelease) []string {
	names := make([]string, 0, len(rel.Assets))
	for _, a := range rel.Assets {
		names = append(names, a.Name)
	}
	return names
}

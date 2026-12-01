// Command sttctl 是 i-stt 服务的命令行客户端。
//
// 它只依赖 SDK（github.com/dezhishen/i-stt/sdk/go/stt），不调用 curl 等外部工具，
// 这样 Hermes skill 与运维脚本可以用一个稳定的接口操作服务：
//
//	sttctl health
//	sttctl transcribe /data/a.silk --group home
//	sttctl dict put home --vocab 主卧,除湿 --replace 主握=主卧
//	sttctl version            # CLI + 服务端版本
//	sttctl upgrade --check    # 检查 CLI 新版本
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dezhishen/i-stt/sdk/go/stt"
)

// exitUpdate 是 --check 发现新版本时的退出码（便于脚本判断）。
const exitUpdate = 10

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "sttctl: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2, nil
	}
	switch args[0] {
	case "health":
		return cmdHealth(args[1:])
	case "transcribe", "tr":
		return cmdTranscribe(args[1:])
	case "dict":
		return cmdDict(args[1:])
	case "version", "ver":
		return cmdVersion(args[1:])
	case "upgrade":
		return cmdUpgrade(args[1:])
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0, nil
	default:
		usage(os.Stderr)
		return 2, fmt.Errorf("未知命令 %q", args[0])
	}
}

func usage(w *os.File) {
	fmt.Fprint(w, `sttctl —— 本地语音转写服务的命令行客户端

用法：
  sttctl [全局选项] <命令> [参数]

命令：
  health                       探活，打印设备 / 模型 / 服务端版本
  transcribe <path>            转写容器内可见的绝对路径音频
        --file ./a.silk          上传本地文件（- = stdin），不需要服务端能访问
        --group home,work        启用的词典分组（可重复，逗号分隔）
        --lang zh                语言码，默认由服务端决定（zh）
        --raw                    打印模型原始输出（未应用词典）
  dict                         查看所有分组摘要
  dict get <g1,g2>             查看指定分组生效内容
  dict put <group>             整体替换分组（幂等）
        --vocab 主卧,除湿          热词
        --replace 主握=主卧        确定性替换（可重复）
        --file group.json        直接给整个分组 JSON
  dict del <group>             删除分组（幂等）
  dict apply --text "..."      只对已有文本套用 replace + 去尾部标点，不跑模型
        --group home             启用的分组（缺省用服务端默认分组）
        （--text 缺省时从 stdin 读）
  version                      打印 CLI 版本 + 服务端版本
        --offline                只打印 CLI 版本，不连服务
        --check                  同时检查 GitHub 上是否有新版本
  upgrade                      升级 sttctl 到最新 release
        --check                  只检查不安装
        --to v1.2.3              安装指定版本
        --force                  无法比较当前版本时强制安装
  help                         显示本帮助

通用选项（所有命令可用）：
  --server URL                 服务地址，默认 $STT_SERVER 或 http://127.0.0.1:8788
  --timeout 60s                单次请求超时
  --json                       以 JSON 输出，便于脚本解析

退出码：
  0  成功
  1  执行失败（服务不可用 / 服务端报错）
  2  用法错误
  10 --check 发现新版本

示例：
  sttctl health
  sttctl transcribe /data/voice.silk --group home
  sttctl transcribe --file ./voice.silk --group home
  cat voice.wav | sttctl transcribe --file -
  sttctl dict put work --vocab 周报,需求评审
  sttctl version --check
  sttctl upgrade
`)
}

// ---------------------------------------------------------------- 通用选项

type commonFlags struct {
	server  string
	timeout time.Duration
	jsonOut bool
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&c.server, "server", envOr("STT_SERVER", "http://127.0.0.1:8788"), "服务地址")
	fs.DurationVar(&c.timeout, "timeout", 60*time.Second, "单次请求超时")
	fs.BoolVar(&c.jsonOut, "json", false, "以 JSON 输出")
}

func (c *commonFlags) newClient() *stt.Client {
	return stt.New(c.server, stt.WithTimeout(c.timeout))
}

// parseArgs 允许选项出现在位置参数前后（flag 包默认遇到首个位置参数就停）。
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// stringList 支持 --group a,b 与 --group a --group b 两种写法。
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

// ---------------------------------------------------------------- health

func cmdHealth(args []string) (int, error) {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}

	h, err := c.newClient().Health(context.Background())
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(h)
	}
	fmt.Println(healthLine(h))
	fmt.Printf("model=%s\n", h.Model)
	return 0, nil
}

// healthLine 拼一行摘要；commit/built 老服务端没有，不硬打空值。
func healthLine(h *stt.Health) string {
	line := fmt.Sprintf("ok=%v device=%s version=%s", h.OK, h.Device, orDash(h.Version))
	if h.Commit != "" && h.Commit != "none" {
		line += " commit=" + h.Commit
	}
	if h.Built != "" && h.Built != "unknown" {
		line += " built=" + h.Built
	}
	return line
}

// ---------------------------------------------------------------- transcribe

func cmdTranscribe(args []string) (int, error) {
	fs := flag.NewFlagSet("transcribe", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var groups stringList
	var lang string
	var raw bool
	var file string
	fs.Var(&groups, "group", "词典分组（逗号分隔，可重复）")
	fs.StringVar(&lang, "lang", "", "语言码，默认 zh")
	fs.BoolVar(&raw, "raw", false, "打印模型原始输出")
	fs.StringVar(&file, "file", "", "上传本地音频文件（- 表示从 stdin 读），不需要服务端能访问该路径")

	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}

	req := stt.TranscribeRequest{Language: lang, Groups: groups}
	switch {
	case file != "" && len(positional) > 0:
		return 2, errors.New("用法: sttctl transcribe --file <本地文件> 或 sttctl transcribe <服务端路径>，二者只能给一个")
	case file != "":
		data, name, err := readLocal(file)
		if err != nil {
			return 1, err
		}
		req.Audio = data
		req.Filename = name
	case len(positional) == 1:
		req.Path = positional[0]
	default:
		return 2, errors.New("用法: sttctl transcribe <path> | --file <本地文件> [--group home] [--lang zh]")
	}

	res, err := c.newClient().Transcribe(context.Background(), req)
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(res)
	}
	if raw {
		fmt.Println(res.Raw)
	} else {
		fmt.Println(res.Text)
	}
	return 0, nil
}

// readLocal 读本地音频；file 为 - 时从 stdin 读（便于管道）。
func readLocal(file string) (data []byte, name string, err error) {
	if file == "-" {
		data, err = io.ReadAll(os.Stdin)
		if err != nil {
			return nil, "", fmt.Errorf("读取 stdin 失败: %w", err)
		}
		return data, "stdin.bin", nil
	}
	data, err = os.ReadFile(file)
	if err != nil {
		return nil, "", fmt.Errorf("读取 %s 失败: %w", file, err)
	}
	return data, filepath.Base(file), nil
}

// ---------------------------------------------------------------- dict

func cmdDict(args []string) (int, error) {
	if len(args) > 0 {
		switch args[0] {
		case "get":
			return dictGet(args[1:])
		case "put":
			return dictPut(args[1:])
		case "add":
			return dictPatch(args[1:], true)
		case "rm", "remove":
			return dictPatch(args[1:], false)
		case "search", "find":
			return dictSearch(args[1:])
		case "rebuild":
			return dictRebuild(args[1:])
		case "export":
			return dictExport(args[1:])
		case "import":
			return dictImport(args[1:])
		case "stats":
			return dictStats(args[1:])
		case "del", "delete":
			return dictDel(args[1:])
		case "apply":
			return dictApply(args[1:])
		case "help", "-h", "--help":
			fmt.Println("用法: sttctl dict [get|put|add|rm|del|search|rebuild|export|import|stats|apply]")
			return 0, nil
		}
	}
	return dictSummary(args)
}

func dictSummary(args []string) (int, error) {
	fs := flag.NewFlagSet("dict", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var stats bool
	fs.BoolVar(&stats, "stats", false, "附带每个分组的规则数（O(分组数)）")
	groups, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(groups) > 0 {
		return dictView(c, strings.Join(groups, ","))
	}

	v, err := c.newClient().GetDict(context.Background(), nil)
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(v)
	}
	if len(v.Names) == 0 {
		fmt.Println("（没有任何分组）")
	}
	for _, n := range v.Names {
		if stats && v.Available != nil {
			if s, ok := v.Available[n]; ok {
				fmt.Printf("%-20s vocab=%d replace=%d\n", n, s.Vocab, s.Replace)
				continue
			}
		}
		fmt.Println(n)
	}
	if v.Common != nil {
		fmt.Printf("\ncommon: vocab=%d replace=%d\n", v.Common.Vocab, v.Common.Replace)
	}
	if v.Cache != nil {
		fmt.Printf("cache: loaded=%d/%d hits=%d misses=%d evictions=%d\n",
			v.Cache.Loaded, v.Cache.Total, v.Cache.Hits, v.Cache.Misses, v.Cache.Evictions)
	}
	if v.Hint != "" {
		fmt.Println(v.Hint)
	}
	return 0, nil
}

// dictPatch 对应 PATCH /dict/{group}：只动指定条目，不覆盖其他内容。
func dictPatch(args []string, add bool) (int, error) {
	verb := "add"
	if !add {
		verb = "rm"
	}
	fs := flag.NewFlagSet("dict "+verb, flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var vocab, replace stringList
	fs.Var(&vocab, "vocab", "词（逗号分隔，可重复）")
	fs.Var(&replace, "replace", "替换规则 from=to（可重复；rm 时写 from 即可删整条）")

	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(positional) != 1 {
		return 2, fmt.Errorf("用法: sttctl dict %s <group> [--vocab a,b] [--replace from=to]", verb)
	}
	group := positional[0]

	pairs := make([]stt.DictPair, 0, len(replace))
	for _, kv := range replace {
		from, to, _ := strings.Cut(kv, "=")
		if strings.TrimSpace(from) == "" {
			return 2, fmt.Errorf("--replace 需要 from=to 形式，收到 %q", kv)
		}
		pairs = append(pairs, stt.DictPair{From: strings.TrimSpace(from), To: strings.TrimSpace(to)})
	}

	patch := stt.DictPatch{}
	if add {
		patch.AddVocab = vocab
		patch.AddReplace = pairs
	} else {
		patch.RemoveVocab = vocab
		patch.RemoveReplace = pairs
	}

	if err := c.newClient().PatchDictGroup(context.Background(), group, patch); err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(map[string]any{"ok": true, "group": group, "op": verb,
			"vocab": len(vocab), "replace": len(pairs)})
	}
	fmt.Printf("ok %s group=%s vocab=%d replace=%d\n", verb, group, len(vocab), len(pairs))
	return 0, nil
}

func dictSearch(args []string) (int, error) {
	fs := flag.NewFlagSet("dict search", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var groups stringList
	var limit int
	fs.Var(&groups, "group", "限定分组（可重复）")
	fs.IntVar(&limit, "limit", 50, "最多返回条数")

	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(positional) != 1 {
		return 2, errors.New("用法: sttctl dict search <query> [--group g] [--limit n]")
	}

	hits, err := c.newClient().SearchDict(context.Background(), positional[0], groups, limit)
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(map[string]any{"query": positional[0], "count": len(hits), "hits": hits})
	}
	for _, h := range hits {
		if h.Type == "vocab" {
			fmt.Printf("%-20s vocab   %s\n", h.Group, h.Word)
			continue
		}
		fmt.Printf("%-20s replace %s -> %s (freq=%d)\n", h.Group, h.From, h.To, h.Freq)
	}
	if len(hits) == 0 {
		fmt.Println("（没有命中）")
	}
	return 0, nil
}

func dictRebuild(args []string) (int, error) {
	fs := flag.NewFlagSet("dict rebuild", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}
	rep, err := c.newClient().RebuildDict(context.Background())
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(rep)
	}
	fmt.Printf("分组 %d 个，耗时 %dms\n", rep.Groups, rep.TookMS)
	if len(rep.Invalid) > 0 {
		fmt.Printf("损坏的分组: %v\n", rep.Invalid)
	}
	if len(rep.Pruned) > 0 {
		fmt.Printf("清理的缓存项: %v\n", rep.Pruned)
	}
	return 0, nil
}

func dictExport(args []string) (int, error) {
	fs := flag.NewFlagSet("dict export", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var out string
	fs.StringVar(&out, "out", "", "写文件（默认打印到 stdout）")
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}

	snap, err := c.newClient().ExportDict(context.Background())
	if err != nil {
		return 1, err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return 1, err
	}
	data = append(data, '\n')
	if out == "" {
		fmt.Print(string(data))
		return 0, nil
	}
	if err := os.WriteFile(out, data, 0o644); err != nil {
		return 1, err
	}
	fmt.Printf("已导出到 %s\n", out)
	return 0, nil
}

func dictImport(args []string) (int, error) {
	fs := flag.NewFlagSet("dict import", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var file, mode string
	fs.StringVar(&file, "file", "", "快照 JSON 文件（- 表示 stdin）")
	fs.StringVar(&mode, "mode", "merge", "merge（只覆盖给出的分组）或 replace（删除快照外的分组）")
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}
	if file == "" {
		return 2, errors.New("用法: sttctl dict import --file snapshot.json [--mode merge|replace]")
	}

	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return 1, err
	}
	var snap stt.DictSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return 1, fmt.Errorf("解析快照失败: %w", err)
	}
	if err := c.newClient().ImportDict(context.Background(), snap, mode); err != nil {
		return 1, err
	}
	fmt.Printf("ok import mode=%s groups=%d\n", mode, len(snap.Groups))
	return 0, nil
}

func dictStats(args []string) (int, error) {
	fs := flag.NewFlagSet("dict stats", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}
	v, err := c.newClient().GetDict(context.Background(), nil)
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(v)
	}
	if v.Cache != nil {
		fmt.Printf("groups=%d loaded=%d/%d hits=%d misses=%d evictions=%d\n",
			len(v.Names), v.Cache.Loaded, v.Cache.Total, v.Cache.Hits, v.Cache.Misses, v.Cache.Evictions)
	}
	if v.Common != nil {
		fmt.Printf("common: vocab=%d replace=%d\n", v.Common.Vocab, v.Common.Replace)
	}
	return 0, nil
}

func dictGet(args []string) (int, error) {
	fs := flag.NewFlagSet("dict get", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(positional) == 0 {
		return 2, errors.New("用法: sttctl dict get <group[,group...]>")
	}
	return dictView(c, strings.Join(positional, ","))
}

func dictView(c commonFlags, groupsCSV string) (int, error) {
	v, err := c.newClient().GetDict(context.Background(), splitCSV(groupsCSV))
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(v)
	}
	fmt.Printf("groups=%v prompt_chars=%d\n", v.Groups, v.PromptChars)
	fmt.Printf("vocab: %s\n", strings.Join(v.Vocab, "、"))
	for _, p := range v.Replace {
		fmt.Printf("replace: %s -> %s\n", p.From, p.To)
	}
	return 0, nil
}

func dictPut(args []string) (int, error) {
	fs := flag.NewFlagSet("dict put", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var vocab stringList
	var replace stringList
	var file string
	fs.Var(&vocab, "vocab", "热词（逗号分隔，可重复）")
	fs.Var(&replace, "replace", "替换规则 from=to（可重复）")
	fs.StringVar(&file, "file", "", "分组 JSON 文件")

	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(positional) != 1 {
		return 2, errors.New("用法: sttctl dict put <group> [--vocab a,b] [--replace from=to] [--file f.json]")
	}
	group := positional[0]

	var body stt.DictGroup
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return 1, err
		}
		if err := json.Unmarshal(data, &body); err != nil {
			return 1, fmt.Errorf("解析 %s 失败: %w", file, err)
		}
	}
	body.Vocab = append(body.Vocab, vocab...)
	for _, kv := range replace {
		from, to, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(from) == "" {
			return 2, fmt.Errorf("--replace 需要 from=to 形式，收到 %q", kv)
		}
		body.Replace = append(body.Replace, stt.DictPair{From: strings.TrimSpace(from), To: strings.TrimSpace(to)})
	}

	if err := c.newClient().PutDictGroup(context.Background(), group, body); err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(map[string]any{"ok": true, "group": group, "vocab": len(body.Vocab), "replace": len(body.Replace)})
	}
	fmt.Printf("ok group=%s vocab=%d replace=%d\n", group, len(body.Vocab), len(body.Replace))
	return 0, nil
}

func dictDel(args []string) (int, error) {
	fs := flag.NewFlagSet("dict del", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if len(positional) != 1 {
		return 2, errors.New("用法: sttctl dict del <group>")
	}
	if err := c.newClient().DeleteDictGroup(context.Background(), positional[0]); err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(map[string]any{"ok": true, "group": positional[0]})
	}
	fmt.Printf("已删除 group=%s\n", positional[0])
	return 0, nil
}

// dictApply 对已有文本只做替换，不跑模型。
// 典型用法：先 transcribe 拿 raw，再由调用方判断场景，然后 apply 对应的分组。
func dictApply(args []string) (int, error) {
	fs := flag.NewFlagSet("dict apply", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var groups stringList
	var text string
	fs.Var(&groups, "group", "词典分组（逗号分隔，可重复）")
	fs.StringVar(&text, "text", "", "要处理的文本；缺省从 stdin 读取")

	positional, err := parseArgs(fs, args)
	if err != nil {
		return 2, err
	}
	if text == "" && len(positional) > 0 {
		text = strings.Join(positional, " ")
	}
	if text == "" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return 1, err
		}
		text = strings.TrimSpace(string(data))
	}
	if strings.TrimSpace(text) == "" {
		return 2, errors.New("用法: sttctl dict apply --text '...' [--group home]，或通过 stdin 传入文本")
	}

	res, err := c.newClient().ApplyDict(context.Background(), stt.ApplyRequest{Text: text, Groups: groups})
	if err != nil {
		return 1, err
	}
	if c.jsonOut {
		return 0, printJSON(res)
	}
	fmt.Println(res.Text)
	return 0, nil
}

// ---------------------------------------------------------------- 工具

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

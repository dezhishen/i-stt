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
	args = normalizeConfigFlag(args)
	// 全局选项允许写在命令前面（usage 里就是这么写的）：
	// sttctl -c x.json health 与 sttctl health -c x.json 等价。
	head, rest := splitGlobalFlags(args)
	if len(rest) == 0 {
		usage(os.Stderr)
		return 2, nil
	}
	// 子命令自己的参数在前、挪过来的全局选项在后，flag 包不在乎顺序。
	sub := append(append([]string{}, rest[1:]...), head...)
	switch rest[0] {
	case "health":
		return cmdHealth(sub)
	case "transcribe", "tr":
		return cmdTranscribe(sub)
	case "dict":
		return cmdDict(sub)
	case "version", "ver":
		return cmdVersion(sub)
	case "upgrade":
		return cmdUpgrade(sub)
	case "config":
		return cmdConfig(sub)
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0, nil
	default:
		usage(os.Stderr)
		return 2, fmt.Errorf("未知命令 %q", rest[0])
	}
}

// splitGlobalFlags 摘出写在命令前的全局选项。
// 只认已知的全局选项，遇到第一个非选项就停，不猜子命令的参数。
func splitGlobalFlags(args []string) (head, rest []string) {
	withValue := map[string]bool{
		"-c": true, "--config": true,
		"-server": true, "--server": true,
		"-timeout": true, "--timeout": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return head, args[i+1:]
		}
		if withValue[a] {
			if i+1 >= len(args) {
				return append(head, a), nil
			}
			head = append(head, a, args[i+1])
			i++
			continue
		}
		if isGlobalBoolOrKV(a) {
			head = append(head, a)
			continue
		}
		return head, args[i:]
	}
	return head, nil
}

func isGlobalBoolOrKV(a string) bool {
	if a == "-json" || a == "--json" {
		return true
	}
	for _, p := range []string{"-c=", "--config=", "-server=", "--server=", "-timeout=", "--timeout="} {
		if strings.HasPrefix(a, p) {
			return true
		}
	}
	return false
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
  config                       打印生效配置（文件路径 + 各字段），排查"到底连了谁"
        --path                   只打印配置文件路径
  help                         显示本帮助

通用选项（所有命令可用）：
  -c, --config FILE            配置文件（JSON），默认 $STT_CONFIG 或 ~/.config/i-stt/sttctl.json
  --server URL                 服务地址：命令行 > $STT_SERVER > 配置文件 > 默认
  --timeout 60s                单次请求超时（同样可用 $STT_TIMEOUT / 配置文件）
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
  sttctl -c ./sttctl.json health
`)
}

// ---------------------------------------------------------------- 通用选项

// defaultServer 是最终兜底：命令行、环境变量、配置文件都没有时才用它。
const defaultServer = "http://127.0.0.1:8788"

type commonFlags struct {
	server  string
	timeout time.Duration
	jsonOut bool

	configPath string // -c 显式指定
	cfg        fileConfig
	cfgPath    string
	cfgFound   bool
	resolved   bool
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	// 默认值一律留零值，parse 之后交给 resolve 按
	// 命令行 > 环境变量 > 配置文件 > 内置默认 的顺序补齐。
	// 直接在 register 里写默认值就没法区分"用户没给"和"用户给了默认值"。
	fs.StringVar(&c.configPath, "c", "", "配置文件（JSON），默认 $STT_CONFIG 或 ~/.config/i-stt/sttctl.json")
	fs.StringVar(&c.server, "server", "", "服务地址")
	fs.DurationVar(&c.timeout, "timeout", 0, "单次请求超时，如 90s")
	fs.BoolVar(&c.jsonOut, "json", false, "以 JSON 输出")
}

// resolve 必须在 parseArgs 之后调用一次：读配置文件，补齐命令行没给的字段。
func (c *commonFlags) resolve() error {
	if c.resolved {
		return nil
	}
	c.resolved = true

	cfg, path, found, err := loadConfigFile(c.configPath)
	if err != nil {
		return err
	}
	c.cfg, c.cfgPath, c.cfgFound = cfg, path, found

	if c.server == "" {
		if v := os.Getenv("STT_SERVER"); v != "" {
			c.server = v
		} else if cfg.Server != "" {
			c.server = cfg.Server
		} else {
			c.server = defaultServer
		}
	}
	if c.timeout == 0 {
		if v := os.Getenv("STT_TIMEOUT"); v != "" {
			d, perr := time.ParseDuration(v)
			if perr != nil {
				return fmt.Errorf("STT_TIMEOUT=%q 不是合法时长: %w", v, perr)
			}
			c.timeout = d
		} else if cfg.Timeout > 0 {
			c.timeout = time.Duration(cfg.Timeout)
		} else {
			c.timeout = 60 * time.Second
		}
	}
	if !c.jsonOut && cfg.JSON != nil {
		c.jsonOut = *cfg.JSON
	}
	return nil
}

// defaultGroups / defaultLang 给没显式传 --group / --lang 的命令兜底。
func (c *commonFlags) defaultGroups() []string { return c.cfg.Groups }

func (c *commonFlags) defaultLang() string { return c.cfg.Lang }

func (c *commonFlags) newClient() *stt.Client {
	return stt.New(c.server, stt.WithTimeout(c.timeout))
}

// fileConfig 是 -c 指向的 JSON 配置，字段全部可选，缺省即不覆盖。
type fileConfig struct {
	Server  string       `json:"server"`
	Timeout durationJSON `json:"timeout"`
	JSON    *bool        `json:"json"`
	Groups  []string     `json:"groups"`
	Lang    string       `json:"lang"`
}

// durationJSON 同时接受 "90s" 与 90（秒）：写错单位不该变成难以理解的解析错误。
type durationJSON time.Duration

func (d *durationJSON) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if v, err := time.ParseDuration(s); err == nil {
		*d = durationJSON(v)
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("timeout 需要时长字符串（如 \"90s\"）或秒数，收到 %s", b)
	}
	*d = durationJSON(time.Duration(secs * float64(time.Second)))
	return nil
}

// loadConfigFile 解析配置文件。explicit 为空时按 $STT_CONFIG → 默认路径找；
// 默认路径不存在属于正常情况（多数人只用环境变量），不算错误。
func loadConfigFile(explicit string) (cfg fileConfig, path string, found bool, err error) {
	path, required := explicit, true
	if path == "" {
		path = os.Getenv("STT_CONFIG")
	}
	if path == "" {
		path, required = defaultConfigPath(), false
	}
	if path == "" {
		return cfg, "", false, nil
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		if !required && errors.Is(rerr, os.ErrNotExist) {
			return cfg, path, false, nil
		}
		return cfg, path, false, fmt.Errorf("读取配置 %s 失败: %w", path, rerr)
	}
	if uerr := json.Unmarshal(data, &cfg); uerr != nil {
		return cfg, path, false, fmt.Errorf("配置 %s 解析失败: %w", path, uerr)
	}
	return cfg, path, true, nil
}

func defaultConfigPath() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "i-stt", "sttctl.json")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "i-stt", "sttctl.json")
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
		return 2, err
	}
	// 命令行没给就吃配置文件里的默认值：很多人固定只用一个分组。
	if len(groups) == 0 {
		groups = c.defaultGroups()
	}
	if lang == "" {
		lang = c.defaultLang()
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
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

	if err := c.resolve(); err != nil {
		return 2, err
	}
	if len(groups) == 0 {
		groups = c.defaultGroups()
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

// ---------------------------------------------------------------- config

// normalizeConfigFlag 把 --config 统一成 -c。
// flag 包同一个变量挂两个名字会在帮助里重复两行，所以只注册 -c，
// 长名在这里改写：两种写法都能用，帮助只有一个。
func normalizeConfigFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		switch {
		case a == "--config":
			out = append(out, "-c")
		case strings.HasPrefix(a, "--config="):
			out = append(out, "-c="+strings.TrimPrefix(a, "--config="))
		default:
			out = append(out, a)
		}
	}
	return out
}

// cmdConfig 打印生效配置：排障第一件事是确认"到底连了谁、用了哪个文件"。
func cmdConfig(args []string) (int, error) {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	var pathOnly bool
	fs.BoolVar(&pathOnly, "path", false, "只打印配置文件路径")
	if _, err := parseArgs(fs, args); err != nil {
		return 2, err
	}
	if err := c.resolve(); err != nil {
		return 2, err
	}

	if pathOnly {
		fmt.Println(orDash(c.cfgPath))
		return 0, nil
	}
	type view struct {
		Path    string   `json:"path"`
		Found   bool     `json:"found"`
		Server  string   `json:"server"`
		Timeout string   `json:"timeout"`
		JSON    bool     `json:"json"`
		Groups  []string `json:"groups,omitempty"`
		Lang    string   `json:"lang,omitempty"`
	}
	v := view{
		Path: orDash(c.cfgPath), Found: c.cfgFound, Server: c.server,
		Timeout: c.timeout.String(), JSON: c.jsonOut,
		Groups: c.cfg.Groups, Lang: c.cfg.Lang,
	}
	if c.jsonOut {
		return 0, printJSON(v)
	}
	state := "未找到，全部用默认值"
	if v.Found {
		state = "已加载"
	}
	fmt.Printf("config  %s（%s）\n", v.Path, state)
	fmt.Printf("server  %s\n", v.Server)
	fmt.Printf("timeout %s\n", v.Timeout)
	fmt.Printf("json    %v\n", v.JSON)
	fmt.Printf("groups  %s\n", orDash(strings.Join(v.Groups, ",")))
	fmt.Printf("lang    %s\n", orDash(v.Lang))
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

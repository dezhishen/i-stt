# i-stt

[![CI](https://github.com/dezhishen/i-stt/actions/workflows/ci.yml/badge.svg)](https://github.com/dezhishen/i-stt/actions/workflows/ci.yml)
[![Docker](https://github.com/dezhishen/i-stt/actions/workflows/docker.yml/badge.svg)](https://github.com/dezhishen/i-stt/actions/workflows/docker.yml)
[![Release](https://github.com/dezhishen/i-stt/actions/workflows/release.yml/badge.svg)](https://github.com/dezhishen/i-stt/actions/workflows/release.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/dezhishen/i-stt)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

本地语音转写服务：接收任意音频（含微信 silk），走 Intel iGPU（Vulkan）推理，返回文本。
服务层全部用 Go，推理由 whisper.cpp（cgo + Vulkan）承担；完整设计与契约见 `DESIGN.md`。

## 它跟别的 STT 服务差在哪

不是"再包一层 whisper"。差异在**给大模型用的那两层**：

1. **Skill**：`sttctl/SKILL.md` 把整套 CLI 用法写成 AI 助手可直接执行的流程——先转写、
   按 `raw` 判断场景、再把错字沉淀成规则；不用人肉记接口。
2. **词典治理**：常用词典 + 应用级分组 + 词频，且治理本身是 API
   （搜 / 增量改 / 试算 / 导出 / 重建），模型可以自己把"这次听错的词"变成"下次不错"。

对应地，词典存储也是为"多成员、越用越大"设计的：一成员一组一文件、按需加载 + LRU、
写入只重写单个分组、随时可重建索引（`DESIGN.md` §5）。

```
cmd/stt/main.go              启动、单实例锁、优雅关闭
internal/config              环境变量解析（R4）
internal/dict                词典引擎：分组 / 热加载 / 原子写（§5）
internal/audio               silk 解码 + ffmpeg → 16k f32（R1）
internal/asr                 推理后端接口 + initial_prompt 预算（§5.5）
internal/asr/whispercpp      whisper.cpp cgo 绑定（Vulkan 后端）
internal/api                 HTTP 契约（§4）
internal/instance            单实例文件锁（STT_LOCK）
sdk/go/stt                   Go SDK，零第三方依赖（§9.1）
sdk/go/cmd/sttctl            CLI（基于 SDK 构建；版本检查 + 自升级）
sttctl/SKILL.md              CLI skill（§11，纯 sttctl 用法）
scripts/                     whisper.cpp / silk 解码器编译、上游崩溃补丁、模型下载
.github/workflows            CI（lint/test/whisper.cpp cgo/silk）、Docker(GHCR)、Release(sttctl)
```

## 设计要点

- **无静默 CPU 回退**：启动时枚举 ggml 设备，`STT_DEVICE=GPU` 但只有 CPU 设备就直接
  失败并列出可用设备，绝不降级（R3）
- **单一镜像**：GPU/CPU 靠 `STT_DEVICE` 切换，不维护 `:gpu`/`:cpu` 两个 tag（R8）
- **词典分组是“应用/上下文级”**：`groups` 缺省时回退到 `STT_DEFAULT_GROUPS`，都没配才不启用（R7）
- **两段式替换**：`replace` 不依赖事前信息，`dict apply` 可对已转写文本再套一组规则（不跑模型）
- **词典热加载**：`mtime+size` 变化即重读；解析失败沿用上一版，服务不会因词典语法错误挂掉
- **单实例串行推理**：`whisper_context` 非线程安全，进程内串行 + `flock` 防止双实例抢 GPU
- **上游崩溃已打补丁**：`ggml-vulkan` 在无可用驱动时会 `SIGABRT`，构建期由
  `scripts/patch-vulkan-no-driver.py` 包进 try/catch（详见 `DESIGN.md` §10.3）

> 模型分发是唯一的外部依赖风险：whisper.cpp 需要 `ggml-*.bin`，ModelScope 上没有，
> HuggingFace 直连在国内常被阻断。服务默认从 whisper.cpp 官方模型库自动下载（见下文“运行”），
> 国内可用 `STT_MODEL_URL` / `STT_MODEL_BASE_URL` 换成镜像。

## 构建

前置：Go ≥ 1.24、cgo 可用的 gcc、cmake、`libvulkan-dev` + `glslc`（Vulkan 构建）。

```bash
make whisper     # 编译 whisper.cpp 静态库到 third_party/whisper.cpp/lib
make build       # CGO + -tags whispercpp → bin/stt
```

想在 CPU 上跑**不用另编一个二进制**：同一个产物用 `STT_DEVICE=CPU` 启动即可
（ggml 的 CPU 后端一直链在里面）。不带 `-tags whispercpp` 构建出来的是桩，
启动时会显式失败，不会假装能推理（R3）。

> 编辑器提示：`internal/asr/whispercpp/backend.go` 带 `//go:build whispercpp`。
> 仓库里的 `.vscode/settings.json` 已经把 gopls 配成 `-tags=whispercpp`，
> 编辑器会按真实实现分析；代价是 `stub.go`（`!whispercpp`）会显示一条
> "excluded due to build tags" 的提示——两个文件互斥，这类提示无法完全消除。
> 该配置要求先执行过 `make whisper`（`third_party/whisper.cpp` 存在）。

只跑 HTTP/词典单测（不需要 whisper.cpp）：

```bash
make test        # go test ./...
make sdk-test    # cd sdk/go && go test ./...
```

不带 `whispercpp` 标签构建出来的二进制可以启动但会在加载模型时**显式失败**，
不会假装自己能推理（R3）。

## 运行

**模型不用自己放**：首次启动会检查 `$STT_DATA_DIR/models/ggml-small.bin`，
不存在或有损坏就自动下载（先写 `.part`，magic/大小校验通过才 rename）。

```bash
# 1) 启动（模型缺失时自动下载；国内建议先换源）
export STT_DATA_DIR=$PWD/data
export STT_MODEL_URL=https://<你的镜像>/ggml-small.bin   # 可选，不设则走官方源
./bin/stt

# 想预热卷或离线部署，用脚本（与服务同一套约定，幂等）
./scripts/fetch-model.sh --dir ./data/models

# 2) silk 解码器（微信语音必需）
sudo ./scripts/build-silk.sh --prefix /usr/local/bin
```

关掉自动下载（比如想让容器启动失败得更快）：`STT_MODEL_AUTO_DOWNLOAD=0`。
下载失败时错误会直接给出三条出路：换 `STT_MODEL_URL`、手动放文件、关掉自动下载。

Docker（单一镜像，设备用 `STT_DEVICE` 切换）：

```bash
docker build -t i-stt:latest .
docker run -d --name i-stt --restart=always \
  --device /dev/dri \
  --group-add "$(stat -c '%g' /dev/dri/render* | head -n1)" \
  -v "$PWD/data:/data" \
  -p 127.0.0.1:8788:8788 i-stt:latest

# 无核显机器
docker run -d --name i-stt -e STT_DEVICE=CPU -v "$PWD/data:/data" \
  -p 127.0.0.1:8788:8788 i-stt:latest
```

镜像只有在打 tag 时才发布带版本号的名字，`main` 分支只有滚动的 `dev`：

| 触发 | 镜像 tag | 示例 |
|---|---|---|
| push 到 `main` | `dev` | `ghcr.io/dezhishen/i-stt:dev` |
| push tag `v1.2.3` | `1.2.3` | `ghcr.io/dezhishen/i-stt:1.2.3` |
| push tag `v0.0.1-rc1` | `0.0.1-rc1` | `ghcr.io/dezhishen/i-stt:0.0.1-rc1` |

## 冒烟测试 / 日常操作（用 `sttctl`）

`sttctl` 是**从 SDK 构建**的 CLI（`sdk/go/cmd/sttctl`），SKILL 与脚本都用它，不要直接 curl。

```bash
make cli && sudo make install-cli     # 或 go install .../sdk/go/cmd/sttctl@latest
# 或直接下载 release 里的 sttctl-<os>-<arch>

sttctl health
# ok=true device=GPU version=v0.0.4 commit=1216ec1
# model=/data/models/ggml-small.bin

# 不想每次敲 --server：写一份配置，-c 指定或用 $STT_CONFIG / ~/.config/i-stt/sttctl.json
cat > sttctl.json <<'JSON'
{"server": "http://192.168.1.10:8788", "timeout": "90s", "groups": ["home"], "lang": "zh"}
JSON
sttctl -c ./sttctl.json config   # 确认生效值（路径/server/timeout/json/groups/lang）
sttctl -c ./sttctl.json health

sttctl transcribe /data/test.wav --group home
# 关闭主卧的空调

# 完全远程：不需要把音频放到服务端卷里，本地文件直接上传
sttctl transcribe --file ./test.wav --group home
cat test.wav | sttctl transcribe --file -          # 也能走 stdin

sttctl transcribe /data/test.wav --json     # 完整字段：text/raw/device/groups/dur

sttctl dict put home --vocab 主卧,除湿 --replace 主握=主卧
sttctl dict get home
sttctl dict
```

治理（给大模型 / 运维用）：

```bash
sttctl dict search 主握                    # 这条规则是不是已经在某个组里了
sttctl dict add home --replace 小男瓜=小南瓜  # 增量加一条，不动其他内容
sttctl dict rm home --replace 小男瓜         # 按 from 删掉整条
sttctl dict rebuild                        # 重建索引（重扫目录、校验、清缓存）
sttctl dict stats                          # 分组数 / 缓存命中 / 淘汰
sttctl dict export --out dict.json         # 备份；配合 dict import 回滚
```

两段式（先转写、再决定场景）—— 替换不重跑模型：

```bash
sttctl transcribe /data/voice.wav --raw | sttctl dict apply --group home
# 或者直接给文本：
sttctl dict apply --text "关闭主握的空调。" --group home   # → 关闭主卧的空调
```

版本与升级：

```bash
sttctl version              # CLI 版本 + 服务端版本（服务端不可达 → 退出码 1）
sttctl version --check      # 检查 CLI 新版本（退出码 10 = 有新版本）
sttctl upgrade --check      # 同上，只检查
sttctl upgrade              # 下载 release 并原地替换（校验 sha256）
```

`sttctl upgrade` 从 GitHub Release 取 `sttctl-<os>-<arch>` + `checksums.txt`；
发版只需打 tag（同一个 tag 同时代表服务镜像与 CLI 版本）：

```bash
git tag v1.0.0 && git push origin v1.0.0   # 触发 Release 工作流
```

服务端版本通过 `GET /health` 的 `version` 字段暴露（在 `DESIGN.md` §4.2 基础上做的
向后兼容扩展），`sttctl version` 直接把两边版本并排打出来。

## 环境变量

与 `DESIGN.md` §6 完全一致（下表即唯一来源）：

| 变量 | 默认 | 说明 |
|---|---|---|
| `STT_DATA_DIR` | `/data` | 数据根目录；模型与词典固定在它下面 |
| `STT_MODEL` | `ggml-small.bin` | 模型文件名（`$STT_DATA_DIR/models/`） |
| `STT_MODEL_DIR` | — | 高级：直接指定模型文件绝对路径 |
| `STT_MODEL_AUTO_DOWNLOAD` | `true` | 启动时模型缺失/损坏就自动下载；`0` 关掉 |
| `STT_MODEL_URL` | — | 完整下载直链，优先级最高 |
| `STT_MODEL_BASE_URL` | whisper.cpp 官方模型库 | 基地址，自动拼 `<base>/<文件名>` |
| `STT_MODEL_SHA256` | — | 可选，下载完成后校验摘要（启用后每次启动会全量读一遍） |
| `STT_DEVICE` | `GPU` | `GPU` / `GPU.N` / `CPU`；请求 GPU 但无 GPU 设备 → 启动失败 |
| `STT_THREADS` | `min(4, NumCPU)` | whisper 线程数 |
| `STT_AUDIO_CTX` | `0`（自适应） | encoder 上下文帧数；0 = 按音频长度收窄，`1500` = 总按 30s 窗口 |
| `STT_TEMPERATURE_INC` | `0` | 温度回退步长；`0` = 不重试（延迟可预测），`0.2` = whisper 默认 |
| `STT_BEST_OF` | `1` | 温度 > 0 时的采样候选数（whisper 默认 5） |
| `STT_RETRY_TEMPERATURE` | `0` | 重复循环的重解温度；默认关闭（多跑一遍解码只会翻倍延迟） |
| `STT_NO_SPEECH_THOLD` | `0.6` | whisper 判"没人说话"的阈值（别为了短语音放宽） |
| `STT_MIN_SPEECH_SECONDS` | `1.2` | 有效语音短于它时重复拼接到该时长；`0` = 关闭 |
| `STT_MIN_VOICED_SECONDS` | `0.3` | 有效语音低于它直接返回空，避免模型编内容 |
| `STT_PORT` | `8788` | 监听端口 |
| `STT_BIND` | `127.0.0.1` | 监听地址（容器内 `0.0.0.0`） |
| `STT_DICT_CACHE` | `64` | 按需加载的 LRU 容量（分组数） |
| `STT_DEFAULT_GROUPS` | 空 | 请求不带 `groups` 时的默认分组（逗号分隔）；空 = 不启用词典 |
| `STT_PROMPT` | 内置中文提示词 | 基础领域提示词 |
| `STT_LOCK` | `/tmp/stt-gpu-server.lock` | 单实例锁 |
| `STT_FFMPEG` | `ffmpeg` | ffmpeg 可执行文件 |
| `STT_SILK_DECODER` | `silk_v3_decoder` | silk 解码器；缺失时 silk 请求显式 500 |
| `STT_SILK_RATE` | `24000` | silk 解码器输出的原始采样率 |
| `STT_MAX_DURATION` | `300` | 单次音频秒数上限，超出 400 |
| `STT_MAX_UPLOAD` | `33554432`（32 MiB） | 内联上传音频上限，超出 413 |
| `STT_LOG` | `info` | `debug` / `info` / `warn` / `error` |
| `STT_LOG_FILE` | `$STT_DATA_DIR/logs/stt.log` | 日志文件；`off`/`none`/`-` = 只写 stdout |
| `STT_LOG_MAX_SIZE` | `10485760`（10 MiB） | 单文件上限，超过即滚动 |
| `STT_LOG_MAX_BACKUPS` | `5` | 滚动保留份数 |
| `STT_LOG_MAX_AGE` | `7` | 历史文件保留天数 |

## 日志

日志同时写 stdout 和文件，容器里 `docker logs` 照旧能用，卷里也留得下排障现场：

```
/data/logs/
  stt.log                      # 当前日志
  stt.log.20261201T112100.000  # 滚动归档，按时间命名
```

超 10 MiB 自动滚动；归档先按天数（默认 7 天）删超期，再只留最新 5 份。
不想落盘就 `-e STT_LOG_FILE=off`，交给外部采集器。日志文件目录会自动创建；
打不开时不会阻断启动，只是回落成只写 stdout 并警告一句。

排障时开 `-e STT_LOG=debug`：除访问日志外，whisper/ggml 自己的日志也会并进来
（统一进 slog，包括滚动文件），每次转写还会打印 `t_mel / t_encode / t_decode`，
以及 `音频体检`（时长/峰值/RMS/有声比例）和 `whisper 段落统计`（no_speech 概率）。

模型缺失、设备不匹配、端口占用这类致命错误也会写进日志文件，
容器退出了照样能查到原因。

## 许可证

本项目采用 **MIT** 许可证，见 [`LICENSE`](LICENSE)。

选它是因为在满足所有依赖许可的前提下最宽松：对使用者只有保留版权声明这一项要求，
可商用、可修改、可闭源分发。

直接或间接打包进产物的第三方组件（whisper.cpp / ggml / silk-v3-decoder / ffmpeg / Vulkan 相关库）
及其许可义务见 [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)。

## 验收

`DESIGN.md` §12 的 A1–A12 就是验收清单。日常自查跑这三步：

```bash
make check                              # gofmt + vet + 单测（含 SDK/CLI）
sttctl version                          # CLI 与服务端版本是否一致
sttctl health                           # device 是不是 GPU
```

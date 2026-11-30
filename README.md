# stt-service（Go 实现）

[![CI](https://github.com/dezhishen/i-stt/actions/workflows/ci.yml/badge.svg)](https://github.com/dezhishen/i-stt/actions/workflows/ci.yml)
[![Docker](https://github.com/dezhishen/i-stt/actions/workflows/docker.yml/badge.svg)](https://github.com/dezhishen/i-stt/actions/workflows/docker.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/dezhishen/i-stt)](go.mod)

`DESIGN.md` 的 Go 版本实现：本地语音转写服务，接收任意音频（含微信 silk），走 Intel iGPU
（Vulkan）推理，返回文本。接口契约与 `DESIGN.md` §4 完全一致。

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
skill/SKILL.md               Hermes skill（§11，全部通过 sttctl 操作）
scripts/                     whisper.cpp / silk 解码器编译、模型下载
.github/workflows             CI（lint/test/whisper.cpp cgo/silk）、Docker(GHCR)、Release
```

## 与 DESIGN.md 的差异（必读）

`DESIGN.md` §10.3 把 Go 化列为"先做可行性验证"的待决项。本实现选择
**服务层用 Go + 推理由 whisper.cpp（Vulkan）承担**（即 §10.2 第一行的方案），因此：

| 项目 | 设计文档（Python 路径） | 本实现（Go 路径） |
|---|---|---|
| 推理引擎 | OpenVINO GenAI + Intel OpenCL | whisper.cpp + Vulkan（Mesa ANV） |
| 模型文件 | `whisper-small-fp16-ov/` 目录 | 单个 `ggml-*.bin` |
| GPU 依赖 | 附录 A 的 7 个 Intel deb | `libvulkan1` + `mesa-vulkan-drivers` |
| `STT_OV_CACHE` | OpenVINO kernel 缓存 | **不生效**（变量保留仅为配置兼容） |
| `STT_MODEL` 默认 | `whisper-small-fp16-ov` | `ggml-small.bin` |

其它按设计文档实施：R1–R9 与验收 A1–A9 的行为都在实现里体现
（无静默 CPU 回退、设备靠环境变量切换、单一镜像、词典分组 + 热加载 + 原子写）。

> 风险（`DESIGN.md` §10.2 ①）：whisper.cpp 需要 `ggml-*.bin`，ModelScope 上未必有，
> HuggingFace 直连在国内不可靠。`scripts/fetch-model.sh` 内置了候选源并支持
> `--url/--sha256` 覆盖，下载不成功时需要自己放一份模型到 `$STT_MODELS_DIR`。

## 构建

前置：Go ≥ 1.24、cgo 可用的 gcc、cmake、`libvulkan-dev` + `glslc`（Vulkan 构建）。

```bash
make whisper     # 编译 whisper.cpp 静态库到 third_party/whisper.cpp/lib
make build       # go build -tags whispercpp → bin/stt
```

没有 Vulkan 工具链时可以用纯 CPU 构建（**仅限开发调试，违反 R2**）：

```bash
GGML_VULKAN=OFF make whisper
make build TAGS=whispercpp\ whispercpu
```

只跑 HTTP/词典单测（不需要 whisper.cpp）：

```bash
make test        # go test ./...
make sdk-test    # cd sdk/go && go test ./...
```

不带 `whispercpp` 标签构建出来的二进制可以启动但会在加载模型时**显式失败**，
不会假装自己能推理（R3）。

## 运行

```bash
# 1) 模型（幂等；也可手动放到 ./models）
./scripts/fetch-model.sh --dir ./models

# 2) silk 解码器（微信语音必需）
sudo ./scripts/build-silk.sh --prefix /usr/local/bin

# 3) 启动
export STT_MODELS_DIR=$PWD/models
export STT_DICT=$PWD/dict/stt-dict.json
./bin/stt
```

Docker（单一镜像，设备用 `STT_DEVICE` 切换）：

```bash
docker build -t stt:latest .
docker run -d --name stt --restart=always \
  --device /dev/dri \
  --group-add "$(stat -c '%g' /dev/dri/render* | head -n1)" \
  -v "$PWD/models:/models" -v "$PWD/cache:/cache" -v "$PWD/dict:/dict" \
  -p 127.0.0.1:8788:8788 stt:latest

# 无核显机器
docker run -d --name stt -e STT_DEVICE=CPU -v "$PWD/models:/models" \
  -v "$PWD/dict:/dict" -p 127.0.0.1:8788:8788 stt:latest
```

## 冒烟测试 / 日常操作（用 `sttctl`）

`sttctl` 是**从 SDK 构建**的 CLI（`sdk/go/cmd/sttctl`），SKILL 与脚本都用它，不要直接 curl。

```bash
make cli && sudo make install-cli     # 或 go install .../sdk/go/cmd/sttctl@latest
# 或直接下载 release 里的 sttctl-<os>-<arch>

sttctl health
# ok=true device=GPU version=v1.0.0
# model=/models/ggml-small.bin

sttctl transcribe /data/test.wav --group home
# 关闭主卧的空调

sttctl transcribe /data/test.wav --json     # 完整字段：text/raw/device/groups/dur

sttctl dict put home --vocab 主卧,除湿 --replace 主握=主卧
sttctl dict get home
sttctl dict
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

与 `DESIGN.md` §6 一致，另有两个 Go 路径专用变量：

| 变量 | 默认 | 说明 |
|---|---|---|
| `STT_MODELS_DIR` | `/models` | 模型根目录 |
| `STT_MODEL` | `ggml-small.bin` | 模型文件名 |
| `STT_MODEL_DIR` | — | 直接指定模型绝对路径（优先） |
| `STT_DEVICE` | `GPU` | `GPU` / `GPU.N` / `CPU`；请求 GPU 但无 GPU 设备 → 启动失败 |
| `STT_PORT` | `8788` | 监听端口 |
| `STT_BIND` | `127.0.0.1` | 监听地址（容器内 `0.0.0.0`） |
| `STT_DICT` | `$STT_MODELS_DIR/stt-dict.json` | 词典文件 |
| `STT_PROMPT` | 内置中文提示词 | 基础领域提示词 |
| `STT_LOCK` | `/tmp/stt-gpu-server.lock` | 单实例锁 |
| `STT_OV_CACHE` | `$STT_MODELS_DIR/ov-cache` | **Go 路径不使用**，仅配置兼容 |
| `STT_THREADS` | `min(4, NumCPU)` | whisper 线程数 |
| `STT_FFMPEG` | `ffmpeg` | ffmpeg 可执行文件 |
| `STT_SILK_DECODER` | `silk_v3_decoder` | silk 解码器；缺失时 silk 请求显式 500 |
| `STT_SILK_RATE` | `24000` | silk 解码器输出的原始采样率 |
| `STT_MAX_DURATION` | `300` | 单次音频秒数上限，超出 400 |
| `STT_LOG` | `info` | `debug` / `info` / `warn` / `error` |

## 设计取舍

- **不做 CPU 静默回退**：启动时枚举 ggml 设备，`STT_DEVICE=GPU` 但只有 CPU 设备时直接失败；
  whisper.cpp 的"自动降级"被提前拦住。
- **单实例串行推理**：`whisper_context` 非线程安全，`Transcribe` 内部加锁；配合 `STT_LOCK` 防止
  两个进程共抢 GPU。
- **词典优先级**：只由请求里的 `groups` 决定，`default_groups` 不参与（§5.2）。
- **`prompt_chars` 与截断**：`initial_prompt` 预算 200 rune（≈224 token 的保守估计），
  超出部分丢弃并打日志。

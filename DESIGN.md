# STT 语音转写服务 — 设计文档

> 版本：v1.0（基于 2026-11-30 实测数据）
> 目标读者：实现该服务的工程师 / AI
> 状态：接口契约已在参考实现中验证通过，性能基线已实测

---

## 1. 背景与目标

Hermes（个人 AI 助手）通过微信/QQ/Telegram 接收语音消息。语音需要转成文字才能进入对话。

当前痛点：

- 微信语音是 `.silk` 格式，通用 ASR 服务不认
- 云端 ASR 有隐私和费用问题
- 机器是 Intel N100（4 核 2 线程可用，24EU 核显），跑 Whisper `small` 在 CPU 上要 15 秒（1.7 秒音频），不可接受

**目标**：一个可独立部署的本地 STT 服务，跑在 Intel iGPU 上，接收任意音频（含 silk），返回文本。

**非目标**：

- 不做流式实时识别（当前是整段音频一次性转写）
- 不做说话人分离、时间戳对齐
- 不做多租户鉴权（假设内网/单用户）

---

## 2. 需求清单

| 编号 | 需求 | 说明 |
|---|---|---|
| R1 | 支持 silk / wav / mp3 等格式 | 微信、QQ、Telegram 语音都要能处理 |
| R2 | 用 Intel iGPU 推理 | 必须走 OpenCL / Vulkan，不能只跑 CPU |
| R3 | **不做 CPU 静默回退** | 基础设施要么正常要么显式失败；偷偷降级会掩盖故障 |
| R4 | 所有可变项走环境变量 | 模型、设备、端口、缓存、词典路径 |
| R5 | 模型只存一份 | 多个容器/实例共享同一个卷，不重复下载 |
| R6 | 词典/热词由**外部**维护 | 提供服务端接口写入，不重启生效 |
| R7 | 词典要有 **group** 概念 | 按请求指定分组（如 `home`、`work`），不是全局合并 |
| R8 | 单一镜像，不区分 tag | 设备通过 `STT_DEVICE` 环境变量切换，不搞 `:gpu` / `:cpu` 两个 tag |
| R9 | 提供 SDK 与 Hermes Skill | SDK 供程序调用，Skill 供 AI 助手理解用法 |

---

## 3. 架构

```
┌──────────────┐   POST /transcribe    ┌─────────────────────────┐
│ Hermes       │ ──── JSON ──────────► │  stt 容器               │
│ (调用方)     │ ◄─── {text} ───────── │  ├ HTTP API (Go/Python) │
└──────────────┘                       │  ├ 词典引擎 (热加载)    │
                                       │  ├ silk 解码 + ffmpeg   │
┌──────────────┐   PUT /dict/{group}   │  └ Whisper 推理后端     │
│ 外部程序     │ ────────────────────► │      (OpenVINO/iGPU)    │
│ (词典维护)   │                       └─────────────────────────┘
└──────────────┘                                  │
                                                  ▼
                                        /dev/dri/renderD128
```

三个挂载点：

| 容器路径 | 内容 | 是否必需 |
|---|---|---|
| `/models` | OV 模型目录（多模型共存） | 必需 |
| `/cache` | OpenVINO kernel 编译缓存 | 必需（否则每次重启重编译） |
| `/dict` | 词典 JSON | 必需（外部维护） |

---

## 4. HTTP API 契约

### 4.1 通用约定

- 协议：HTTP/1.1，JSON UTF-8
- 端口：默认 `8788`
- 错误响应统一为 `{"error": "<Type>: <message>"}`，HTTP 4xx/5xx
- 无鉴权（内网部署）；如需鉴权由前置代理处理

### 4.2 `GET /health`

```json
{"ok": true, "device": "GPU", "model": "/models/whisper-small-fp16-ov"}
```

用途：容器健康检查、客户端探活。必须反映 **模型已加载完成**，不是进程起来了就算。

### 4.3 `POST /transcribe`

请求：

```json
{
  "path": "/data/audio/xxx.silk",
  "language": "zh",
  "groups": ["home"]
}
```

| 字段 | 类型 | 必需 | 说明 |
|---|---|---|---|
| `path` | string | 是 | **容器内可见的绝对路径**。相对路径必须被拒绝（400） |
| `language` | string | 否 | ISO-639-1，默认 `zh` |
| `groups` | string[] | 否 | 启用的词典分组；**空/缺省 = 不启用任何词典** |

响应：

```json
{
  "text": "关闭主卧的空调",
  "raw": "关闭主握的空调",
  "device": "GPU",
  "groups": ["home"],
  "dur": 1.7
}
```

| 字段 | 说明 |
|---|---|
| `text` | 应用词典替换后的最终文本 |
| `raw` | 模型原始输出（便于调试词典规则） |
| `device` | 实际推理设备 |
| `groups` | 实际生效的分组（无效分组名会被忽略） |
| `dur` | 音频时长（秒） |

错误：

| 场景 | 状态码 | body |
|---|---|---|
| 路径不存在 / 非绝对路径 | 400 | `{"error": "input not found: ..."}` |
| 音频解码失败 | 500 | `{"error": "..."}` |
| 模型推理失败 | 500 | `{"error": "..."}` |

### 4.4 `GET /dict`

不带参数时返回可用分组摘要：

```json
{
  "available": {"home": {"replace": 1, "vocab": 3}, "work": {"replace": 0, "vocab": 2}},
  "hint": "用 ?groups=home,common 查看生效内容"
}
```

带 `?groups=home` 时返回该组实际生效内容：

```json
{
  "groups": ["home"],
  "replace": [{"from": "主握", "to": "主卧"}],
  "vocab": ["主卧", "除湿", "小南瓜"],
  "prompt_chars": 69
}
```

### 4.5 `PUT /dict/{group}`

整体替换一个分组（幂等）。外部程序用它维护热词。

请求：

```json
{
  "vocab": ["主卧", "除湿", "小南瓜"],
  "replace": [{"from": "主握", "to": "主卧"}]
}
```

响应：`{"ok": true, "group": "home", "groups": ["home", "work"]}`

约束：
- `{group}` 只允许 `[A-Za-z0-9_-]`，防止路径穿越
- 写入必须原子（临时文件 + rename）
- 写入后立即生效，无需重启

### 4.6 `DELETE /dict/{group}`

删除分组，返回剩余分组列表。不存在时也返回 200（幂等）。

---

## 5. 词典系统

### 5.1 文件格式

单个 JSON 文件（默认 `/dict/stt-dict.json`）：

```json
{
  "groups": {
    "home": {
      "vocab": ["主卧", "次卧", "除湿", "制冷", "无风感", "小南瓜"],
      "replace": [{"from": "主握", "to": "主卧"}, {"from": "厨师", "to": "除湿"}]
    },
    "work": {
      "vocab": ["周报", "需求评审"],
      "replace": []
    }
  },
  "default_groups": []
}
```

- `vocab`：拼进 `initial_prompt`，引导模型识别这些词
- `replace`：转写结果的**确定性替换**
- `default_groups`：保留字段，当前实现不使用（分组只由请求决定）

### 5.2 分组语义（关键）

**分组只在请求显式指定时生效。** 请求不带 `groups` → 不启用任何词典，输出纯模型结果。

这样调用方可以按场景切换（家里 vs 工作），避免词表互相污染。

### 5.3 热加载

- 服务在每次请求前 `stat` 词典文件 mtime
- mtime 变化 → 重新读取，无需重启
- 解析失败 → 沿用上一版并记录日志（不能让词典语法错误导致服务不可用）

### 5.4 应用顺序

```
音频 → 模型推理
     → 原始文本 raw
     → 按 replace 做替换（长 key 优先，避免短路）
     → 去掉尾部标点
     → text
```

注意：
- 替换是**纯字符串替换**，不做正则、不分词
- 长 key 优先（`"主卧室"` 应先于 `"主卧"` 匹配）
- 替换只在该组被请求时应用

### 5.5 边界

- Whisper 的 `initial_prompt` 约 224 token 上限，`vocab` 建议 ≤80 词，超出的部分模型会截断（实现侧应主动截断并记录日志）
- 替换不做同音模糊匹配——那是模型的事，词典只处理"已经观察到的固定错字"

---

## 6. 配置（环境变量）

| 变量 | 默认 | 说明 |
|---|---|---|
| `STT_MODELS_DIR` | `/models` | 模型根目录 |
| `STT_MODEL` | `whisper-small-fp16-ov` | 模型目录名 |
| `STT_MODEL_DIR` | — | 直接指定模型绝对路径（优先于上面两项） |
| `STT_DEVICE` | `GPU` | 推理设备：`GPU` / `CPU` / `GPU.0` |
| `STT_PORT` | `8788` | 监听端口 |
| `STT_BIND` | `127.0.0.1` | 监听地址（容器内用 `0.0.0.0`） |
| `STT_OV_CACHE` | `$STT_MODELS_DIR/ov-cache` | kernel 缓存目录 |
| `STT_DICT` | `$STT_MODELS_DIR/stt-dict.json` | 词典文件路径 |
| `STT_PROMPT` | 内置中文提示词 | 基础领域提示词 |
| `STT_LOCK` | `/tmp/stt-gpu-server.lock` | 单实例文件锁 |

**设备切换原则**：不区分镜像 tag。同一个镜像，`-e STT_DEVICE=CPU` 即可在无核显机器上跑。启动时不做设备探测/降级——指定 GPU 但拿不到设备，就启动失败并打印明确错误。

---

## 7. 模型管理

### 7.1 目录布局

```
/models/
  whisper-small-fp16-ov/      当前推荐
  whisper-base-fp16-ov/
  whisper-small-int8-ov/
  ov-cache/                   kernel 缓存（与模型分开放）
  stt-dict.json               词典
```

### 7.2 不重复下载

- 所有容器共用同一个 `/models` 卷
- 下载脚本必须幂等：目标文件存在且大小正确 → 跳过
- 校验用文件大小 + 关键文件 MD5（`openvino_decoder_model.bin`），不要只看目录存在

### 7.3 模型来源（重要约束）

**HuggingFace 在国内不可靠**：实测 `hf-mirror.com` 会把请求 302 回 `huggingface.co`，CDN 连接被重置（`SSL: UNEXPECTED_EOF_WHILE_READING`）。

可用的下载路径：

| 来源 | 实测速度 | 说明 |
|---|---|---|
| ModelScope `OpenVINO/whisper-*-ov` | 31 MB/s | **推荐**，接口：`https://modelscope.cn/api/v1/models/{repo}/repo?Revision=master&FilePath={file}` |
| HuggingFace 直连 | 不稳定 | 时通时断，不能作为唯一来源 |

注意：ModelScope 上**没有** whisper.cpp 的 `ggml-*.bin` 模型（实测 404），这直接影响 Go 化选型（见 §10）。

---

## 8. 部署

### 8.1 Dockerfile 要求

- 基础镜像：**`debian:trixie-slim`**（glibc ≥ 2.38，Intel compute-runtime 硬依赖；bookworm 装不上）
- 必须安装：`python3`/`go`（按实现）、`ffmpeg`、`ocl-icd-libopencl1`
- Intel OpenCL runtime（7 个 deb，见附录 A）
- 模型和缓存**不烤进镜像**，走挂载
- 体积目标：≤ 1GB

### 8.2 GPU 透传

```bash
docker run -d --name stt --restart=always \
  --device /dev/dri \
  --group-add "$(stat -c '%g' /dev/dri/render* | head -n1)" \
  -v ./models:/models -v ./cache:/cache -v ./dict:/dict \
  -p 127.0.0.1:8788:8788 stt:latest
```

- 容器内以 root 运行即可（不是 s6 降权环境，不需要改 `/etc/group`）
- 无核显机器：去掉 `--device` / `--group-add`，加 `-e STT_DEVICE=CPU`

### 8.3 健康检查

```dockerfile
HEALTHCHECK --interval=30s --timeout=3s --start-period=90s \
  CMD curl -sf http://127.0.0.1:8788/health || exit 1
```

`start-period` 要 ≥ 首次编译 kernel 的时间（实测 6.5s，留足余量）。

### 8.4 资源

| 指标 | 实测值 |
|---|---|
| 常驻 RSS | 305 MB（fp16 small） |
| 磁盘 | 模型 471MB + 缓存 549MB |
| 推理时 CPU | 单核为主（GPU 承担计算） |
| 内存限制建议 | `-m 1G` |

---

## 9. SDK 设计

### 9.1 Go SDK（首选）

```go
package stt

type Client struct{ BaseURL string; HTTP *http.Client }

type TranscribeRequest struct {
    Path     string   `json:"path"`
    Language string   `json:"language,omitempty"`
    Groups   []string `json:"groups,omitempty"`
}

type TranscribeResponse struct {
    Text   string   `json:"text"`
    Raw    string   `json:"raw"`
    Device string   `json:"device"`
    Groups []string `json:"groups"`
    Dur    float64  `json:"dur"`
}

func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResponse, error)
func (c *Client) Health(ctx context.Context) (*Health, error)
func (c *Client) GetDict(ctx context.Context, groups []string) (*DictView, error)
func (c *Client) PutDictGroup(ctx context.Context, name string, body DictGroup) error
func (c *Client) DeleteDictGroup(ctx context.Context, name string) error
```

要求：
- 零第三方依赖（`net/http` + `encoding/json`）
- context 超时（默认 60s，可配）
- 错误类型化：`ErrNotFound`、`ErrServiceUnavailable`、`ErrTranscribe`

### 9.2 其他语言

接口本身语言无关。若需要多语言，从 §4 生成 OpenAPI 3.1 spec 再生成 client；不建议手写多份。

---

## 10. 技术选型：Python+OpenVINO vs Go

### 10.1 参考实现（已验证）：Python + OpenVINO GenAI

- 优点：OpenVINO 对 Intel GPU 有官方深度优化；已实测可用
- 缺点：镜像 ~800MB；依赖 venv/pip；Go SDK 与服务不同栈
- 实测性能（1.70s 中文音频）：

| 配置 | 热推理 | 端到端 | RSS |
|---|---|---|---|
| faster-whisper small · CPU（旧） | 15.08s | 15s | — |
| OpenVINO int8 small · GPU | 2.33s | 3.2–4.3s | 359–425 MB |
| **OpenVINO fp16 small · GPU** | **1.93s** | **2.22–2.34s** | **305 MB** |

冷启动：首次编译 6.51s，缓存命中 3.54s。

### 10.2 Go 化候选

| 方案 | Go 支持 | GPU 路径 | 风险 |
|---|---|---|---|
| `whisper.cpp` + 官方 `bindings/go` | ✅ 官方 | Vulkan（跨厂商）/ OpenVINO（**仅 encoder**）/ CUDA | ① 模型是 `ggml-*.bin`，**ModelScope 没有**，HF CDN 实测被阻断 → 分发困难 ② Vulkan 在 N100 上性能未知 ③ OpenVINO 后端不加速 decoder，而 decoder 是耗时大头 |
| `sherpa-onnx` | ✅ 官方 Go API | onnxruntime provider | 模型需转 ONNX；Intel GPU 需 OpenVINO EP，Go 侧配置复杂 |
| 纯 Go + cgo 包 OpenVINO C API | ⚠️ 自己封 | 完整 | 需要自己实现 mel 特征、tokenizer、detokenize、解码循环——工作量等同重写整个 ASR pipeline，**不推荐** |

### 10.3 决策建议

**先做可行性验证，再决定是否 Go 化**：

1. 在 N100 上编译 whisper.cpp（Vulkan），用 `ggml-small.bin` 跑 `whisper-bench`，对比 CPU / Vulkan
2. 判定标准：Vulkan 推理 ≤ 1.93s → Go 化值得；> 3s → 保持 Python+OpenVINO
3. 若 Go 化，服务层（HTTP + silk 解码调 ffmpeg + 词典）用 Go 写，推理调 whisper.cpp binding

若 Go 化受阻（模型分发或性能不达标），**保持 Python+OpenVINO 服务，SDK 用 Go 写 HTTP client**——对调用方完全透明。

---

## 11. Hermes Skill 设计

Skill 名称：`local-voice-transcription`

内容要点：

1. **何时用**：语音消息转不出、转写不准、转写太慢
2. **服务契约**：§4 的 API 摘要（不超过 20 行，细节指向本设计文档）
3. **排错顺序**：
   - `GET /health` 不通 → 容器没起/端口不对
   - `device: CPU` 但期望 GPU → `/dev/dri` 未透传或 `STT_DEVICE` 配错
   - 转写慢 → 检查是否走了 CPU（`device` 字段）、缓存目录是否挂载
   - 错字 → 加词典组，不要改模型
4. **词典维护**：`PUT /dict/{group}` 示例 + 按请求指定 groups
5. **不要做的事**：不要在客户端加 CPU 静默回退

---

## 12. 验收标准

| 编号 | 标准 | 验证方式 |
|---|---|---|
| A1 | 1.7s 中文语音端到端 ≤ 3s | 发语音，看服务日志 `took=` |
| A2 | `GET /health` 返回 `device: GPU` | curl |
| A3 | silk 文件可直接提交 | 发微信语音 |
| A4 | 不带 `groups` 时词典不生效 | 同一音频，带/不带分组结果不同 |
| A5 | `PUT /dict/{g}` 后无需重启即生效 | 写入 → 立即转写 |
| A6 | 词典文件损坏不影响服务 | 写坏 JSON → 服务仍可转写（用旧版） |
| A7 | 服务不可用时客户端**显式失败** | 停容器 → 客户端退出码非 0 |
| A8 | 重启容器后模型不重新下载 | `docker restart` 后启动时间 < 10s |
| A9 | 无核显机器可用 `STT_DEVICE=CPU` 启动 | `-e STT_DEVICE=CPU` |

---

## 13. 目录结构（交付物）

```
stt-service/
  DESIGN.md                 本文档
  Dockerfile
  src/
    server.(go|py)          HTTP 服务
    dict.(go|py)            词典引擎
    audio.(go|py)           silk 解码 + ffmpeg 转 16k
  scripts/
    fetch-debs.sh           下载 7 个 Intel OpenCL deb
    fetch-model.sh          从 ModelScope 下载模型（幂等）
  sdk/
    go/stt/client.go        Go SDK
  skill/
    SKILL.md                Hermes skill
```

---

## 附录 A：Intel OpenCL runtime 依赖（实测版本）

| 包 | 版本 | 来源 |
|---|---|---|
| `intel-opencl-icd` | 26.44.40734.8-0 | `intel/compute-runtime` releases |
| `libze-intel-gpu1` | 26.44.40734.8-0 | 同上 |
| `intel-ocloc` | 26.44.40734.8-0 | 同上 |
| `libigdgmm12` | 22.10.2 | 同上 |
| `intel-igc-core-2` | 2.43.9+23453 | `intel/intel-graphics-compiler` releases `v2.43.9` |
| `intel-igc-opencl-2` | 2.43.9+23453 | 同上 |
| `ocl-icd-libopencl1` | 2.3.3-1 | Debian main |

版本约束：`intel-opencl-icd` 要求 `intel-igc-opencl-2 >= 2.43.9, << 2.43.9+~`，换版本时必须同步。

验证：`clinfo -l` 应出现 `Platform #0: Intel(R) OpenCL Graphics (integrated)`。

## 附录 B：排错记录

| 现象 | 原因 | 处理 |
|---|---|---|
| `clinfo` 只有 Mesa rusticl/Clover，0 设备 | 没装 Intel runtime | 装附录 A 的 deb |
| `RUSTICL_ENABLE=iris clinfo` 有设备，但 OpenVINO 只认 CPU | Mesa 缺 Intel 专有扩展 | 必须用 Intel 官方 runtime，Mesa 不行 |
| Debian 源找不到 `intel-opencl-icd` | trixie 的 main + non-free 都没有 | 从 GitHub releases 下 deb |
| 缓存目录一直不生成 | 只设了 `OV_CACHE_DIR` 环境变量 | 必须显式传 `CACHE_DIR=` 给 WhisperPipeline |
| 客户端 14–31s | 传了相对路径 → 服务 400 → 回退 CPU | 客户端必须传绝对路径 |
| `hf-mirror` 下载 SSL 断 | 302 回 huggingface.co，CDN 被阻断 | 改用 ModelScope |
| 同一模型出现两份 | 两个根目录各下一份 | 统一 `$STT_MODELS_DIR`，下载前校验 MD5 |

---

## 附录 C：实测环境

- CPU：Intel N100（2 vCPU 可用）
- iGPU：Intel UHD Graphics（ADL-N，24EU）
- 容器：Debian 13 (trixie)，glibc 2.41
- OpenVINO：2026.5.0 / openvino-genai 2026.5.0.0
- 测试音频：1.70s 中文语音（"关闭主卧的空调"）

# i-stt — 语音转写服务设计文档

> 版本：v2.0（2026-11-30）
> 目标读者：实现 / 维护该服务的工程师、AI 助手
> 状态：**已实现并通过 CI**。技术栈为 Go + whisper.cpp(Vulkan)；gofmt/vet、单元测试、
> whisper.cpp cgo 构建、silk 解码器构建、镜像构建均在 GitHub Actions 通过。
> 推理耗时需在目标机按 §12 的 A1 复测，本文不写未实测的数字。

---

## 1. 背景与目标

Hermes（个人 AI 助手）通过微信/QQ/Telegram 接收语音消息。语音需要转成文字才能进入对话。

当前痛点：

- 微信语音是 `.silk` 格式，通用 ASR 服务不认
- 云端 ASR 有隐私和费用问题
- 机器是 Intel N100（4 核 2 线程可用，24EU 核显），Whisper `small` 纯 CPU 推理慢到不可用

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
| R2 | 用 Intel iGPU 推理 | 必须走 Vulkan，不能只跑 CPU |
| R3 | **不做 CPU 静默回退** | 基础设施要么正常要么显式失败；偷偷降级会掩盖故障 |
| R4 | 所有可变项走环境变量 | 模型、设备、端口、词典路径、外部工具 |
| R5 | 模型只存一份 | 多个容器/实例共享同一个卷，不重复下载 |
| R6 | 词典/热词由**外部**维护 | 提供服务端接口写入，不重启生效 |
| R7 | 词典要有 **group** 概念 | 按请求指定分组（如 `home`、`work`），不是全局合并 |
| R8 | 单一镜像，不区分 tag | 设备通过 `STT_DEVICE` 环境变量切换，不搞 `:gpu` / `:cpu` 两个 tag |
| R9 | 提供 SDK 与 Hermes Skill | SDK 供程序调用，Skill 供 AI 助手理解用法 |
| R10 | 提供 CLI，可查/升级版本 | 从 SDK 构建；同时显示 CLI 与服务端版本，并能自升级（§9.2） |

---

## 3. 架构

```
┌──────────────┐  sttctl (CLI)   ┌──────────────────────────┐
│ Hermes / 脚本 │ ──────────────► │  stt 容器（单一镜像）     │
│ (调用方)      │ ◄────────────── │  ├ HTTP API (Go)          │
└──────────────┘   JSON / {text}  │  ├ 词典引擎（热加载）     │
                                  │  ├ silk 解码 + ffmpeg     │
                                  │  └ whisper.cpp (Vulkan)   │
                                  └──────────────────────────┘
                                               │
                                               ▼
                                     /dev/dri/renderD128
```

`sttctl` 只是 SDK 的薄封装：调用方、外部词典维护程序、CLI 全部走同一套 HTTP 契约，
不引入第二种协议。

两个挂载点合为一个卷，统一在 `/data` 下：

| 容器路径 | 内容 | 是否必需 |
|---|---|---|
| `/data/models` | `ggml-*.bin` 模型（可多模型共存） | 必需 |
| `/data/dict` | 词典（`common.json` + `groups/*.json`） | 必需 |

Vulkan 不需要 kernel 编译缓存，因此不设 `/cache` 卷。

---

## 4. HTTP API 契约

### 4.1 通用约定

- 协议：HTTP/1.1，JSON UTF-8
- 端口：默认 `8788`
- 错误响应统一为 `{"error": "<Type>: <message>"}`，HTTP 4xx/5xx
- 无鉴权（内网部署）；如需鉴权由前置代理处理
- 请求体上限 1MB，超出直接 400

### 4.2 `GET /health`

```json
{
  "ok": true,
  "device": "GPU",
  "model": "/data/models/ggml-small.bin",
  "version": "v0.0.4",
  "commit": "1216ec1",
  "built": "2026-12-01T05:56:00Z"
}
```

用途：容器健康检查、客户端探活、版本核对。必须反映 **模型已加载完成**，不是进程起来了就算；
`ok: true` 只在推理后端初始化成功后才可能返回。

`version` / `commit` / `built` 都是构建时 `-X` 注入（`main.version` / `main.commit` / `main.built`），供 `sttctl version` 比对（§9.2）。官方镜像由 CI 传入 tag 名与提交短哈希；直接 `docker build` 时退化为 `dev` / `none` / `unknown`。

**不允许再把版本写死成镜像名**：0.0.3 及之前的 Dockerfile 里是 `-X main.version=docker`，导致 `/health` 永远只回 `docker`，`sttctl` 根本没法比较版本。

### 4.3 `POST /transcribe`

两种给音频的方式，**二选一**：

```json
{"path": "/data/audio/xxx.silk", "language": "zh", "groups": ["home"]}
```

```json
{"audio": "<base64 音频字节>", "filename": "xxx.silk", "groups": ["home"]}
```

| 字段 | 类型 | 必需 | 说明 |
|---|---|---|---|
| `path` | string | 二选一 | **容器内可见的绝对路径**。相对路径必须被拒绝（400） |
| `audio` | string(base64) | 二选一 | 音频原始字节；服务端落临时文件后走同一条解码管线，用完即删 |
| `filename` | string | 否 | 只在内联上传时给个扩展名提示（ffmpeg 探测用）；silk 靠文件头识别，不依赖它 |
| `language` | string | 否 | ISO-639-1，默认 `zh`；`auto` 或空交给模型检测 |
| `groups` | string[] | 否 | 启用的词典分组；**空/缺省 = 用 `STT_DEFAULT_GROUPS`**，它也为空则不启用任何词典 |

为什么保留两条路：`path` 适合同机/共享卷（音频不过网，也不占内存），`audio` 适合**完全远程调用**
——客户端不需要能把文件放到服务端磁盘上，一个 `POST` 就能拿到文本。
内联上限是 `STT_MAX_UPLOAD`（默认 32 MiB），超过返回 413。

响应：

```json
{
  "text": "关闭主卧的空调",
  "raw": "关闭主握的空调。",
  "device": "GPU",
  "groups": ["home"],
  "dur": 1.7
}
```

| 字段 | 说明 |
|---|---|
| `text` | 应用词典替换后的最终文本（已去尾部标点） |
| `raw` | 模型原始输出（便于调试词典规则） |
| `device` | 实际推理设备（回显 `STT_DEVICE`） |
| `groups` | 实际生效的分组（无效分组名会被忽略） |
| `dur` | 音频时长（秒，两位小数） |

错误：

| 场景 | 状态码 | body |
|---|---|---|
| `path` 与 `audio` 都给了 / 都没给 | 400 | `{"error": "BadRequest: ..."}` 或 `{"error": "input not found: ..."}` |
| 路径不存在 / 非绝对路径 / 超过 `STT_MAX_DURATION` | 400 | `{"error": "input not found: ..."}` 或 `audio too long: ...` |
| 内联音频超过 `STT_MAX_UPLOAD` | 413 | `{"error": "PayloadTooLarge: ..."}` |
| 音频解码失败 | 500 | `{"error": "Decode: ..."}` |
| 模型推理失败 | 500 | `{"error": "Transcribe: ..."}` |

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

`?groups=a,b` 与 `?groups=a&groups=b` 等价；`prompt_chars` 是实际送入模型的
`initial_prompt` 长度（rune）。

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
- `{group}` 只允许 `[A-Za-z0-9_-]`，长度 1..64，防止路径穿越
- `vocab` ≤ 200 词，单词 ≤ 64 字；`replace` ≤ 500 条
- 未知字段会被拒绝（`DisallowUnknownFields`），避免拼错的键被静默忽略
- 写入必须原子（临时文件 + fsync + rename）
- 写入后立即生效，无需重启

### 4.6 `DELETE /dict/{group}`

删除分组，返回剩余分组列表。不存在时也返回 200（幂等）。

### 4.7 `POST /dict/apply`

对**已有文本**只做 `replace` + 去尾部标点，**不跑模型**。

存在意义：调用方往往要**先看到文本**才知道该用哪一组替换规则（Hermes 先转写，再由大模型判断
这段在聊家里还是工作）。重跑 whisper 代价太大，而替换本身是纯字符串操作。

请求：

```json
{"text": "关闭主握的空调。", "groups": ["home"]}
```

| 字段 | 类型 | 必需 | 说明 |
|---|---|---|---|
| `text` | string | 是 | 要处理的文本（通常是 `/transcribe` 返回的 `raw`） |
| `groups` | string[] | 否 | 空/缺省 → 用 `STT_DEFAULT_GROUPS` |

响应：

```json
{
  "text": "关闭主卧的空调",
  "groups": ["home"],
  "matched": [{"from": "主握", "to": "主卧"}]
}
```

`matched` 是**实际命中**的规则（按应用顺序），便于排查“为什么这词没换掉”。
空文本返回 400。

典型编排（两段式）：

1. `POST /transcribe`（不带 `groups`）→ 拿 `raw`
2. 调用方基于 `raw` + 会话上下文决定场景
3. `POST /dict/apply`（带该场景的 `groups`）→ 得到最终 `text`

---

## 5. 词典系统（本项目的差异化能力）

### 5.1 存储布局

**一组成员一个文件**，常用词单独一层：

```
<STT_DATA_DIR>/              默认 /data
  models/                    模型（ggml-*.bin）
  dict/
    common.json              常用词典：跨应用共享，始终生效
    groups/
      hermes-home.json       一个分组 = 一个应用 / 使用者
      hermes-work.json
      member-zhangsan.json
```

单个分组文件内容：

```json
{
  "vocab": ["主卧", "次卧", "除湿", "制冷", "无风感", "小南瓜"],
  "replace": [
    {"from": "主握", "to": "主卧", "freq": 100},
    {"from": "厨师", "to": "除湿", "freq": 10}
  ]
}
```

- `vocab`：拼进 `initial_prompt`，引导模型识别这些词
- `replace`：转写结果的**确定性替换**；`freq` 是词频先验，同长度冲突时优先高词频
- 旧版单文件 `stt-dict.json` 仍被识别：启动时自动切分成分组文件并把原文件改名为
  `*.imported`（幂等，不覆盖已有分组）

为什么不用数据库：规则总量可控、按分组访问、单机部署。**一成员一文件 + 按需加载**已经
满足需求，同时保留"人能直接看/改/进 git"的优点。

### 5.2 内存与加载策略

| 关注点 | 做法 |
|---|---|
| 内存 | 只加载被请求到的分组；常用词典单独常驻（小） |
| 上限 | LRU 容量 `STT_DICT_CACHE`（默认 64 个分组），超出按最近最少使用淘汰 |
| 热加载 | 每次访问比对文件 `mtime + size`，变了才重读 |
| 写入 | 只重写受影响的分组文件（临时文件 + fsync + rename），不再重写整份词典 |
| 索引 | 分组名 → 文件路径的索引，随目录 `mtime` 变化或访问未命中时刷新 |
| 重建 | `POST /dict/rebuild`：重扫目录、校验每个文件、清理失效缓存，返回耗时与损坏项 |

### 5.3 分组语义（关键）

分组是**应用 / 上下文级**的，不是"语义场景级"的。区别在于"什么信息在转写前是已知的"：

| 信息 | 转写前可知？ | 归属 |
|---|---|---|
| 哪个应用 / bot / 用户 / 会话（`hermes-home`、`hermes-work`） | ✅ | 分组名，决定 `vocab` |
| 前几轮在聊什么（会话历史） | ✅ | 同上 |
| 这句话本身的语义场景 | ❌ | 只能用 `/dict/apply` 事后处理 |

生效顺序：**常用词典（common）→ 请求里的 `groups` → `STT_DEFAULT_GROUPS`**。

- `vocab` 必须事前给（否则 `initial_prompt` 不生效），因此只能依赖"应用/会话"这类事前上下文
- `replace` 不依赖事前信息：已经转写过的文本可以用 `POST /dict/apply` 重新套另一组规则，
  不需要重跑模型 —— 这就是"先转写、后定场景"的两段式

### 5.4 治理接口（给大模型用）

治理被视为一等能力，全部通过 HTTP 暴露，CLI 只是薄封装：

| 能力 | 接口 | 典型用途 |
|---|---|---|
| 看全貌 | `GET /dict`、`GET /dict?stats=1` | 有哪些分组、常用词典多大、缓存状态 |
| 看生效内容 | `GET /dict?groups=a,b` | 某次调用到底会用到哪些词/规则 |
| 搜（避免重复添加） | `GET /dict/search?q=&groups=&limit=` | "主握 这条是不是已经有组配过了？" |
| 小步改 | `PATCH /dict/{group}` | 只加/删单条词或规则，不覆盖整组 |
| 整组覆盖 | `PUT /dict/{group}` | 首次建组、批量重写 |
| 试算 | `POST /dict/apply` | 拿 `raw` 试规则，确认效果再落库 |
| 备份/恢复 | `GET /dict/export`、`POST /dict/import` | 快照、回滚、迁移；`mode=replace` 才是全量替换 |
| 运维 | `POST /dict/rebuild`、`GET /dict/stats` | 索引重建、缓存命中观测 |

设计约束：`PATCH` 是幂等增量（删除按 `from` 或 `from+to` 匹配），`import` 默认 `merge`，
只有显式 `mode=replace` 才会删除快照外的分组。

### 5.5 应用顺序

```
音频 → 模型推理
     → 原始文本 raw
     → 按 replace 做替换（长 key 优先；同长度按 freq 降序）
     → 去掉尾部标点
     → text
```


注意：
- 替换是**纯字符串替换**，不做正则、不分词
- 长 key 优先（`"主卧室"` 应先于 `"主卧"` 匹配）
- 替换只在该组被请求时应用

### 5.5 边界

- Whisper 的 `initial_prompt` 约 224 token 上限；实现按 200 rune 预算主动截断
  （中文大致 1 token/字），超出的词丢弃并在服务日志里 `dropped=N`
- `vocab` 建议 ≤80 词
- 替换不做同音模糊匹配——那是模型的事，词典只处理"已经观察到的固定错字"

---

## 6. 配置（环境变量）

| 变量 | 默认 | 说明 |
|---|---|---|
| `STT_DATA_DIR` | `/data` | 数据根目录；模型与词典固定在它下面，**不单独配目录** |
| `STT_MODEL` | `ggml-small.bin` | 模型文件名（`$STT_DATA_DIR/models/`） |
| `STT_MODEL_DIR` | — | 高级：直接指定模型文件绝对路径 |
| `STT_MODEL_AUTO_DOWNLOAD` | `true` | 启动时模型缺失/损坏就自动下载；`0` 关掉 |
| `STT_MODEL_URL` | — | 完整下载直链，优先级最高 |
| `STT_MODEL_BASE_URL` | whisper.cpp 官方模型库 | 基地址，自动拼 `<base>/<文件名>` |
| `STT_MODEL_SHA256` | — | 可选，下载完成后校验摘要（64 位十六进制；启用后每次启动会全量读一遍） |
| `STT_DEVICE` | `GPU` | 推理设备：`GPU` / `CPU` / `GPU.N` |
| `STT_THREADS` | `min(4, NumCPU)` | whisper 线程数 |
| `STT_AUDIO_CTX` | `0`（自适应） | encoder 上下文帧数；0 = 按音频长度收窄（§10.4），`1500` = 总按 30s 窗口 |
| `STT_TEMPERATURE_INC` | `0` | 温度回退步长；`0` = 不重试（延迟可预测），`0.2` = whisper 默认行为 |
| `STT_BEST_OF` | `1` | 温度 > 0 时的采样候选数（whisper 默认 5） |
| `STT_RETRY_TEMPERATURE` | `0` | 重复循环的重解温度；默认关闭（折叠在解码后做，多跑一遍只会翻倍延迟） |
| `STT_NO_SPEECH_THOLD` | `0.6` | whisper 判"没人说话"的阈值（不建议为了短语音放宽，见 §10.4） |
| `STT_MIN_SPEECH_SECONDS` | `1.2` | 有效语音短于它时重复拼接到该时长再识别；`0` = 关闭 |
| `STT_MIN_VOICED_SECONDS` | `0.3` | 有效语音（时长 × 有声比例）低于它就返回空，不让模型编内容 |
| `STT_PORT` | `8788` | 监听端口 |
| `STT_BIND` | `127.0.0.1` | 监听地址（容器内用 `0.0.0.0`） |
| `STT_DICT_CACHE` | `64` | 按需加载的 LRU 容量（分组数） |
| `STT_DEFAULT_GROUPS` | 空 | 请求既不带 `groups` 也不带分组时的默认分组（逗号分隔）；留空 = 不启用词典 |
| `STT_PROMPT` | 内置中文提示词 | 基础领域提示词 |
| `STT_LOCK` | `/tmp/stt-gpu-server.lock` | 单实例文件锁 |
| `STT_FFMPEG` | `ffmpeg` | ffmpeg 可执行文件 |
| `STT_SILK_DECODER` | `silk_v3_decoder` | silk 解码器；缺失时 silk 请求显式 500 |
| `STT_SILK_RATE` | `24000` | silk 解码器输出的原始采样率 |
| `STT_MAX_DURATION` | `300` | 单次音频秒数上限，超出返回 400 |
| `STT_MAX_UPLOAD` | `33554432`（32 MiB） | 内联上传音频大小上限，超出返回 413 |
| `STT_LOG` | `info` | `debug` / `info` / `warn` / `error` |
| `STT_LOG_FILE` | `$STT_DATA_DIR/logs/stt.log` | 日志文件；`off`/`none`/`-` = 只写 stdout |
| `STT_LOG_MAX_SIZE` | `10485760`（10 MiB） | 单个日志文件上限，超过即滚动 |
| `STT_LOG_MAX_BACKUPS` | `5` | 滚动保留的历史文件份数 |
| `STT_LOG_MAX_AGE` | `7` | 历史文件保留天数 |

**设备切换原则**：不区分镜像 tag。同一个镜像，`-e STT_DEVICE=CPU` 即可在无核显机器上跑。
启动时先枚举 ggml 设备：指定 `GPU` 却只有 CPU 设备 → 启动失败并打印可用设备列表，绝不降级（R3）。

### 6.1 日志落盘与滚动

一个实例持续服务，日志不能无限长；同时容器场景下 `docker logs` / `kubectl logs`
仍是主要排障入口。所以**两处都写**：

```
slog(TextHandler) -> io.MultiWriter(os.Stdout, rotatingFileWriter)
```

- 默认写入 `$STT_DATA_DIR/logs/stt.log`，与模型、词典同在一个卷里，不额外挂载
- 切换时把当前文件重命名为 `stt.log.20060102T150405.000`，再新建 `stt.log` 继续写
- 清理规则：先按 `STT_LOG_MAX_AGE` 删超期备份，再按 `STT_LOG_MAX_BACKUPS` 只留最新的 N 份
- `STT_LOG_FILE=off|none|-|stdout` → 只写 stdout（适合交给外部日志采集器）
- 日志目录自动 `MkdirAll`；文件打不开时**不阻断启动**，回落为只写 stdout 并在 stderr 警告
- 启动日志会打印生效的 `data_dir` 与 `log_file`，排障时先确认这两行
- 致命错误（模型缺失、设备不匹配、端口占用）同时打到 stderr 与日志文件，
  保证容器退出后仍能在卷里看到原因

零第三方依赖：`internal/logging` 用标准库实现，约 150 行。

---

## 7. 模型管理

### 7.1 目录布局

```
/data/
  models/
    ggml-small.bin           当前推荐（whisper.cpp 格式）
    ggml-base.bin
    ggml-small-q5_1.bin      量化版，省内存
  dict/
    common.json              常用词典
    groups/one-file-per-app  分组文件
```

模型必须是 whisper.cpp 能加载的 `ggml-*.bin` / `*.gguf`。

### 7.2 不重复下载

- 所有容器共用同一个 `/data` 卷
- 下载脚本幂等：目标存在且（给了 sha256 时）校验通过 → 跳过
- 没给校验值时至少检查文件头 magic（`ggml`↔`lmgg` / `ggmf` / `ggjt` / `GGUF`），不能只看"文件存在"
- 先下到 `.part`，校验通过后再 rename，避免半截文件被当成已完成

> **magic 的字节序坑**：whisper.cpp 的转换脚本写的是 `struct.pack("i", 0x67676d6c)`，
> little-endian 落盘后真实文件头是 `6c 6d 67 67`（`lmgg`），**不是** `ggml`；
> `GGUF` 才是字面量。校验必须两种顺序都接受，否则官方模型会被判成非法文件
> （v0.0.1 踩过：`magic 是 "lmgg"` 被拒，随后又被强制重下）。

### 7.2.1 启动时自动下载

手上没有模型是常态（镜像不烤模型，见 §8），所以**启动阶段就把这件事解决掉**，
而不是让人对着 `模型不存在` 去找脚本。

```
启动
 ├─ STT_MODEL_DIR 指定了？ → 是：只按路径找，找不到就报错（不猜）
 └─ 否 → 看 $STT_DATA_DIR/models/STT_MODEL
          ├─ 存在且 magic/大小合法 → 直接用
          ├─ 存在但不可用（半截/HTML） → 警告 + 重下
          └─ 不存在 → 按 STT_MODEL_URL / STT_MODEL_BASE_URL 下载
```

几个刻意的选择：

- **校验不看"文件在不在"**：magic + 最小大小（1 MiB），否则 404 页面、被网关
  拦下的登录页都会被当成模型，错误一直到推理时才爆
- **下载源不猜**：默认就是 whisper.cpp 官方模型库（`STT_MODEL_BASE_URL`），
  国内不通时用 `STT_MODEL_URL` 换镜像或手动放文件；`STT_MODEL_SHA256` 给了就校验
- **失败就不启动**：下载失败、校验不过一律 `exit 1`，并在错误里直接给三个出路
  （换 URL / 手动放文件 / 关掉自动下载），不静默降级到一个跑不起来的服务
- **不卡基线**：只限连接/首包超时（60s），不限总时长，末尾再给 30 分钟总时限；
  大文件在慢网下不会因为"客户端超时"白下

首次启动会比平时慢（ggml-small 约 466 MB），容器 healthcheck 的
`--start-period` 已相应放宽到 300s。

### 7.3 模型来源（重要约束）

实测结论：

| 来源 | 结论 |
|---|---|
| HuggingFace 直连 / `hf-mirror` | `hf-mirror` 会把请求 302 回 `huggingface.co`，CDN 连接被重置（`SSL: UNEXPECTED_EOF_WHILE_READING`），不能作为唯一来源 |
| ModelScope | API 可用（`https://modelscope.cn/api/v1/models/{repo}/repo?Revision=master&FilePath={file}`），但**没有** whisper.cpp 需要的 `ggml-*.bin`（实测多个候选仓库 404） |

因此默认源只取 whisper.cpp 官方模型库（HuggingFace 上的 `ggerganov/whisper.cpp`），
并用 `STT_MODEL_URL` / `STT_MODEL_BASE_URL` 把换源这件事交给使用者；
`scripts/fetch-model.sh` 与服务内的自动下载（§7.2.1）用同一套约定。
两边都负责幂等、magic 校验与原子落盘。

> 这是本项目唯一无法在代码侧消除的外部依赖风险。

---

## 8. 部署

### 8.1 镜像结构（四阶段）

基础镜像统一 **`debian:trixie-slim`**，保证 C++ 工具链与运行时 glibc 一致。

| 阶段 | 作用 | 关键依赖 |
|---|---|---|
| `whisper-build` | 编译 whisper.cpp 静态库（Vulkan 后端）+ 打 ggml-vulkan 补丁（§10.3） | `build-essential`、`cmake`、`libvulkan-dev`、`glslc`、`spirv-tools`、`python3` |
| `go-build` | cgo 链接出 `/out/stt` | `golang`、`build-essential`、`libvulkan-dev` |
| `silk-build` | 编译 silk v3 解码器 | `build-essential`、`git` |
| `runtime` | 最终镜像 | `ffmpeg`、`libvulkan1`、`mesa-vulkan-drivers`、`libstdc++6`、`curl` |

> **必须装 `build-essential` 而不是单独的 `gcc`/`g++`**：Debian 的 gcc 只是"推荐"
> `libc6-dev`，配合 `--no-install-recommends` 会导致 `stdint.h: No such file`（附录 B）。

模型与词典**不烤进镜像**，走挂载。体积目标 ≤ 1GB。

### 8.2 GPU 透传

```bash
docker run -d --name stt --restart=always \
  --device /dev/dri \
  --group-add "$(stat -c '%g' /dev/dri/render* | head -n1)" \
  -v ./data:/data \
  -p 127.0.0.1:8788:8788 i-stt:latest
```

- 容器内以 root 运行即可
- 无核显机器：去掉 `--device` / `--group-add`，加 `-e STT_DEVICE=CPU`
- 镜像自带 `mesa-vulkan-drivers`，容器内始终有可用 ICD；要用宿主 GPU 仍需透传 `/dev/dri`

**镜像 tag 规则**（刻意保持极简，一份代码只对应一个名字）：

| 触发 | 产出的 tag |
|---|---|
| push 到 `main` | 仅 `dev`（滚动开发版） |
| push tag `v1.2.3` | `1.2.3` |
| push tag `v0.0.1-rc1` | `0.0.1-rc1`（预发布） |

不生成 `main` / `sha-xxxxx` / `0.0` 之类的额外 tag。

### 8.3 健康检查

```dockerfile
HEALTHCHECK --interval=30s --timeout=3s --start-period=90s --retries=3 \
  CMD curl -sf http://127.0.0.1:8788/health || exit 1
```

`start-period` 留给模型加载与首次 Vulkan 管线创建。

### 8.4 资源（待目标机实测）

| 指标 | 说明 |
|---|---|
| 常驻 RSS | 目标 ≤ 400 MB（`ggml-small` + Vulkan 运行时） |
| 磁盘 | 模型约 466 MB（small），镜像 ≤ 1 GB |
| 推理耗时 | 见 A1；用服务日志里的 `took=` 统计 |
| 内存限制建议 | `-m 1G` 起步 |

---

## 9. SDK 与 CLI

### 9.1 Go SDK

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

type Health struct {
    OK      bool   `json:"ok"`
    Device  string `json:"device"`
    Model   string `json:"model"`
    Version string `json:"version,omitempty"`
}

func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (*TranscribeResponse, error)
func (c *Client) Health(ctx context.Context) (*Health, error)
func (c *Client) GetDict(ctx context.Context, groups []string) (*DictView, error)
func (c *Client) ApplyDict(ctx context.Context, req ApplyRequest) (*ApplyResponse, error) // 两段式：只做替换
func (c *Client) PutDictGroup(ctx context.Context, name string, body DictGroup) error
func (c *Client) DeleteDictGroup(ctx context.Context, name string) error
```

要求：
- 零第三方依赖（`net/http` + `encoding/json`）
- context 超时（默认 60s，可配）
- 错误类型化：`ErrNotFound`、`ErrBadRequest`、`ErrServiceUnavailable`、`ErrTranscribe`，
  可用 `errors.Is` 判断；服务不可用时**显式失败**，绝不静默重试到别处

### 9.2 CLI：`sttctl`

CLI 从 SDK 构建（`sdk/go/cmd/sttctl`），不引入第二套协议；skill 与运维脚本一律用它，不直接 `curl`。

| 命令 | 作用 |
|---|---|
| `sttctl health` | 打印 `ok/device/version/model` |
| `sttctl transcribe <path> [--group a,b] [--lang zh] [--raw]` | 转写服务端可见的路径；默认只输出文本 |
| `sttctl transcribe --file ./a.silk` | 上传本地文件（`-` = stdin），不需要服务端能访问该路径 |
| `sttctl dict` / `dict get <g>` / `dict put <g> --vocab … --replace from=to` / `dict del <g>` | 词典维护 |
| `sttctl dict apply --text "…" [--group g]` | 只对已有文本套替换（两段式，不跑模型） |
| `sttctl version [--offline] [--check]` | CLI 版本 + **服务端版本** |
| `sttctl upgrade [--check] [--to vX.Y.Z] [--force]` | CLI 自升级 |

通用选项：`-c/--config`、`--server`、`--timeout`、`--json`。

**配置文件**：`-c <file>` 指定，或 `$STT_CONFIG`，或默认 `~/.config/i-stt/sttctl.json`。
JSON、字段全可选：

```json
{"server": "http://192.168.1.10:8788", "timeout": "90s", "json": false,
 "groups": ["home"], "lang": "zh"}
```

- 优先级：**命令行 > 环境变量（`STT_SERVER` / `STT_TIMEOUT`）> 配置文件 > 内置默认**
- `timeout` 接受 `"90s"` 或 `90`（秒）
- `groups` / `lang` 是 `transcribe`、`dict apply` 的默认值，命令行给了就盖掉
- 显式 `-c` 指向不存在/格式错误的文件 → 报错退出（2）；**默认路径不存在不算错误**
- `sttctl config [--path]` 打印生效值，排障第一步先确认连的是谁

实现要点：`register` 里所有默认值都留零值，解析完再按上述顺序补齐——
如果在 `register` 里直接写默认值，就分不清"用户没给"和"用户给了默认值"。

退出码：`0` 成功、`1` 执行失败（含服务不可达）、`2` 用法错误、`10` `--check` 发现新版本。

**版本与升级机制**：

1. 版本号通过 `-X main.version/commit/date` 注入；`go install` 场景回退到 `debug.ReadBuildInfo`
2. 服务端版本从 `GET /health` 的 `version` 字段读取（§4.2），`sttctl version` 并排显示
3. `upgrade` 从 GitHub Release 取 `sttctl-<os>-<arch>[.exe]` 与 `checksums.txt`，校验 sha256
   后写入同目录临时文件再 `rename` 原子替换（Windows 先改名让位）；拒绝升级 `go run` 的临时二进制
4. 当前版本无法比较时要求 `--force`
5. 发版：打 `v*` tag → `.github/workflows/release.yml` 交叉编译
   linux/darwin/windows × amd64/arm64 并上传 checksums；同一 tag 也是服务镜像的版本
   带 `-` 的 tag（如 `v0.0.1-rc1`）会被标成 GitHub prerelease
6. GitHub 的 `/releases/latest` 不含预发布版：只有预发布时该接口返回 404，`sttctl` 会回退到
   `/releases` 列表取最新的非草稿条目

### 9.3 其他语言

接口本身语言无关。若需要多语言，从 §4 生成 OpenAPI 3.1 spec 再生成 client；不建议手写多份。

---

## 10. 技术选型记录

### 10.1 结论

**服务层全部用 Go，推理由 whisper.cpp 通过 cgo 承担，GPU 走 Vulkan。**

理由：

- 单镜像、单语言：HTTP / 词典 / 音频 / 锁 / CLI / SDK 同一套工具链，CI 成本最低
- ggml 作为 whisper.cpp 的运行时已包含 CPU + Vulkan 后端，`STT_DEVICE` 只需切换设备枚举结果，
  不需要两套镜像（R8）
- 服务层只依赖 `ggml_backend_dev_*` 与 `whisper_*` 两组 C API，封装面积可控

### 10.2 备选方案与取舍

| 方案 | GPU 路径 | 为什么没有选 |
|---|---|---|
| `whisper.cpp`（本方案） | Vulkan | 唯一代价是模型必须是 `ggml-*.bin`，分发受限（§7.3） |
| `sherpa-onnx` | onnxruntime provider | 模型需转 ONNX；Intel GPU 要配 OpenVINO EP，Go 侧配置面更大 |
| 纯 Go + cgo 包 OpenVINO C API | OpenCL | 需自己实现 mel 特征、tokenizer、detokenize、解码循环，工作量等同重写 ASR pipeline |
| whisper.cpp 的 OpenVINO 后端 | OpenCL | **只加速 encoder**，decoder 仍走 CPU，而 decoder 是耗时大头 |

### 10.3 已知上游缺陷与处理

`ggml_vk_instance_init()` 把 `vk::createInstance()` 放在 try/catch 之外。在没有可用 Vulkan ICD
的机器上（只装了 `libvulkan.so.1`），`vk::IncompatibleDriverError` 会穿出 C ABI 边界触发
`std::terminate` → **SIGABRT**。且 `whisper_init` 无条件调用 `ggml_backend_dev_count()`，
所以 `STT_DEVICE=CPU` 也照样崩。上游 master 至今未修。

处理：构建期打补丁 `scripts/patch-vulkan-no-driver.py`——把该调用包进 try/catch，失败时打印
一行原因并让 Vulkan 设备数归 0。之后：

- `STT_DEVICE=GPU` → 我们的设备校验报"要求 GPU 但可用设备只有 […]"，退出码 1
- `STT_DEVICE=CPU` → 正常按 CPU 运行

补丁幂等；锚点找不到会显式失败（可用 `STT_SKIP_VK_PATCH=1` 跳过）。CI 冒烟测试专门覆盖
"无 GPU 机器上 GPU/CPU 两种启动都必须干净退出、不得被信号杀死"。

### 10.4 性能验证方法

本文不写未实测的耗时数字。A1 的判定方式：

```bash
sttctl transcribe /data/1.7s-zh.wav --json   # 看 dur
grep '转写完成' <容器日志>                    # 看 took= / decode_ms / infer_ms / rtf
```

需要更细的拆分时开 `STT_LOG=debug`：whisper 自己的日志会通过 `whisper_log_set`
接管进 slog（不再直接写 stderr），每次转写后额外打印 `whisper_print_timings`，
里面有 `t_mel` / `t_encode` / `t_decode` / `total time` 四段。

目标是 1.7s 中文音频端到端 ≤ 3s。若 Vulkan 在 N100 上不达标，回退路径是 `STT_DEVICE=CPU`
或换更小/量化的 `ggml-*` 模型，而不是换技术栈。

**为什么短音频会"看起来很慢"**：whisper 永远按 30 秒窗口处理——mel 缓冲宽度是
`2 * audio_ctx` 帧，默认 `audio_ctx = 1500` 即 3000 帧 = 30 秒。所以 1.7 秒的语音
和 30 秒的语音付**同样的 encoder 代价**，日志里表现为 `took` 几乎不随 `dur` 变化
（实测 Intel ADL-N 核显 + `ggml-small`：dur=1.70 → 7.7s，dur=4.03 → 7.6s）。

处理：按音频长度收窄 `audio_ctx`（`internal/asr/whispercpp/tuning.go`），
公式是 `ceil(samples/320)` 再留 10% + 8 帧余量，下限 64、上限取模型的 `n_audio_ctx`。
`STT_AUDIO_CTX=N` 可钉死数值（`1500` 等价于旧行为，追求最快可设 `768`）。

它是上游支持的正规参数（`whisper_full_params.audio_ctx`，`whisper.h` 注明
"overwrite the audio context size (0 = use default)"，只校验不超过模型上限），
代价是上下文比音频还短时尾部会被截断——所以公式必须按实际长度算，不能拍脑袋给个常数。

**另一半耗时在温度回退**：whisper 默认 `temperature_inc=0.2` + `greedy.best_of=5`。
输出置信度低于阈值时会升温重试，每次重试再跑 5 个候选。实测一条 1.7s 微信语音：
`fallbacks=3`、解码 2248 个 token × 17.8ms ≈ 40s，加采样 11s，总 **58s**，结果只有 2–7 个字。

处理：默认 `STT_TEMPERATURE_INC=0`、`STT_BEST_OF=1`——单次解码，延迟可预测；
重试并没有把结果救回来，只是把单实例 GPU 卡住。需要质量回退时把 `STT_TEMPERATURE_INC`
调回 `0.2`。

**但关掉回退也关掉了重复保护**：噪声大的短音频（如微信语音）会让 whisper 陷入
「A A A …」循环——实测 1.7s 语音输出「关闭主握的空谷」20 遍、耗时 6.6s（正常 1.3–1.6s）。

于是补一条**只在必要时才付钱**的应急路径：`LooksLooped` 用两个信号判定循环
（语速 > 12 字/秒，或整段由一个 ≤n/3 的块平铺而成），命中后用 `STT_RETRY_TEMPERATURE`
重解**一次**（`STT_RETRY_TEMPERATURE`，**默认 0 = 关闭**）。

默认关掉的原因：折叠发生在解码之后，多跑一遍解码省不下时间——实测同一段 1.2s 音频
单次解码 0.75s，带重解变成 4.2s。真正兜底的是折叠（精确 + 近似两套规则），
重解只作为可选项留给"折叠后仍然不像话"的场景。

再加两道与模型无关的护栏：

- **首尾静音裁切**（`asr.TrimSilence`）：门限取峰值的 2%（下限 -54 dBFS），裁完保留 100ms 过渡。
  微信语音常带 300–500ms 头尾静音，这是重复循环最常见的诱因之一。
- **每段 token 上限**（`32 + 16×秒数`）：循环时把“438 步、1047 字”截住，延迟有上限。
- **重复折叠**（`CollapseRepeats`）：重解也跳不出循环时，把 20 遍压成 1 遍——
  宁可少一句话，也不要给调用方 1047 个字的乱码。

**whisper 有 1 秒硬下限**：`whisper_full` 看到 mel 不足 100 帧（1.0s）时直接
`return 0`——一个字都不出，日志里只有一句 `input is too short ... consider padding
the input audio with silence`（upstream issue #39）。所以再短的音频也要补静音到 1.0s，
这一步与"重复拼接"是两件事：补静音凑长度（不伪造内容），重复拼接给模型更多信号。

**短语音的正确做法是"重复"，不是"放宽阈值"**：`no_speech_thold` 一放宽，模型对真静音
也会编出文本，等于把底线丢了。保内容的做法是把同一段语音重复拼接到 `STT_MIN_SPEECH_SECONDS`
（默认 1.2s，最多 3 份），输出自然是 N 份同样的文本，再由 `CollapseRepeats` 压回一份。
拼接时插 20ms 静音避免接缝爆音。

**太短就直接返回空，不让模型猜**：0.3s 级的输入模型会编出「词:词:词…」这类幻觉，
比空结果更危险——上层无法区分"没听到"和"听到了这些"（`STT_MIN_VOICED_SECONDS`，
默认 0.3，按「时长 × 有声比例」算）。

**折叠要覆盖"块不等长/标点不同"**：重复拼接后模型可能把各副本转录成
「你好啊!你好!你好!」——长度和标点都不一样。所以折叠有两套：
`CollapseRepeats` 处理精确平铺，`CollapseNearRepeats` 按标点切块、比较去掉标点后的
核心（相等或前缀关系），连续 ≥3 块近似就保留第一块。`copies > 1` 时无条件尝试折叠
（重复是我们自己造成的）。

**空结果也算失败**：如果音频里明显有人声（`speech_ratio ≥ 0.2`）却没有输出，
说明 whisper 判了 `no_speech`——不足 1 秒的有效语音基本都这样（实测 0.88s 语音
返回空、把同一段拉长到 1.4s 就出字了）。`STT_MIN_SPEECH_SECONDS` 负责把这种短语音
重复拼接到 1.2s 再解码；拼接后仍为空就打一条 WARN 把 `speech_ratio` 和提示写进日志，
而不是给调用方一个空字符串。

实测样本（`weixin_voice.silk`，3067 字节，85 帧 × 20ms = 1.70s）：解码与重采样都没问题——
PCM 40800 采样 @24k → 16k 后 27200 采样（1.70s）、峰值 0.998、RMS −14.6 dBFS、
谱重心 1064 Hz、能量 72% 在 0–1 kHz（典型人声），只是**开头有 400ms 绝对静音**。
所以问题不在管线，而在模型对“首部静音 + 1.3s 短语音”的处理。


---

## 11. CLI Skill 设计

Skill 文件：`sttctl/SKILL.md`，名称 `sttctl`。

**只管 CLI**：服务端部署与调参（模型目录、设备、日志、短语音阈值）属于 §6/§7，
不写进 skill——skill 是给"调用方"看的，写混了会让模型在排错时去改服务端开关。

内容要点：

1. **何时用**：语音消息转不出、转写不准、转写太慢
2. **一律用 `sttctl`**：文档里不出现 curl/手写 JSON；CLI 已封装契约、错误分类与退出码
3. **安装与连接**：release 二进制 / `go install`；连接优先级 `--server` > `STT_SERVER` > 配置文件 > 默认
4. **配置文件**：`-c` / `$STT_CONFIG` / `~/.config/i-stt/sttctl.json`，字段与优先级见 §9.2
5. **版本与升级**：`sttctl version`（CLI + 服务端）、`version --check`、`upgrade`
6. **排错顺序**：先 `sttctl config` 看连了谁，再 `health`；`device=CPU` 是服务端问题；
   两边版本不一致 → 先 `upgrade`；错字 → `dict put`，不要换模型
7. **不要做的事**：不要客户端降级、不要全局合并词典、不要写死服务地址、不要绕过 CLI

---

## 12. 验收标准

| 编号 | 标准 | 验证方式 |
|---|---|---|
| A1 | 1.7s 中文语音端到端 ≤ 3s | `sttctl transcribe` 后看服务日志 `took=` |
| A2 | `GET /health` 返回 `device: GPU` | `sttctl health` |
| A3 | silk 文件可直接提交 | `sttctl transcribe x.silk` |
| A4 | 不带 `groups` 且未配 `STT_DEFAULT_GROUPS` 时词典不生效 | 同一音频带/不带 `--group`，比较 `--json` 的 `raw`/`text` |
| A5 | `PUT /dict/{g}` 后无需重启即生效 | `sttctl dict put` → 立即转写 |
| A6 | 词典文件损坏不影响服务 | 写坏 JSON → 仍用旧版；单测 `TestCorruptFileKeepsPreviousVersion` |
| A7 | 服务不可用时客户端**显式失败** | 停容器 → `sttctl health` 退出码非 0 |
| A8 | 重启容器后模型不重新下载 | 模型在 `/models` 卷中，`docker restart` 不触发下载 |
| A9 | 无核显机器可用 `STT_DEVICE=CPU` 启动 | `-e STT_DEVICE=CPU` |
| A10 | CLI 能查/升级版本，含服务端版本 | `sttctl version` 输出两行版本；`upgrade --check` 退出码 0/10 |
| A11 | 无 Vulkan 驱动时不崩溃 | CI 冒烟 job：GPU/CPU 两种启动均干净退出且退出码 < 128 |
| A12 | 同一镜像靠 `STT_DEVICE` 切换 GPU/CPU | 只需一份 image，无 `:gpu`/`:cpu` tag |
| A13 | 两段式：先转写再决定场景 | `transcribe --raw` 得 raw → `dict apply --group <场景>` 不改动模型 |
| A14 | 服务端默认分组可用 | 配 `STT_DEFAULT_GROUPS=home` 后，`transcribe` 不带 `--group` 也能命中热词 |

---

## 13. 目录结构（交付物）

```
i-stt/
  DESIGN.md                          本文档
  README.md                          构建 / 运行 / CLI 使用说明
  Dockerfile                         四阶段：whisper-build / go-build / silk-build / runtime
  Makefile                           build / cli / test / docker ...
  cmd/stt/main.go                    启动编排：锁 → 模型 → 依赖校验 → 后端 → HTTP
  internal/config/                   环境变量解析（§6）
  internal/model/                    模型校验与自动下载（§7.2.1）
  internal/logging/                  日志落盘与滚动（§6.1）
  internal/dict/                     词典引擎（§5）
  internal/audio/                    silk 识别 + silk_v3_decoder + ffmpeg
  internal/asr/                      推理后端接口 + initial_prompt 预算
  internal/asr/whispercpp/           whisper.cpp cgo 绑定（Vulkan）
  internal/api/                      HTTP 契约（§4）
  internal/instance/                 单实例文件锁
  sdk/go/stt/                        Go SDK（零第三方依赖）
  sdk/go/cmd/sttctl/                 CLI（§9.2）
  scripts/build-whisper.sh           编译 whisper.cpp 静态库
  scripts/patch-vulkan-no-driver.py  上游 ggml-vulkan 崩溃补丁（§10.3）
  scripts/build-silk.sh              编译 silk v3 解码器
  scripts/fetch-model.sh             幂等下载模型（与服务内自动下载同约定）
  sttctl/SKILL.md                    CLI skill（§11，纯 sttctl 用法）
  .github/workflows/                 ci / docker(GHCR) / release(sttctl)
```

---

## 附录 A：构建与运行依赖

**构建期（镜像内阶段）**

| 依赖 | 用途 |
|---|---|
| `cmake`、`build-essential` | 编译 whisper.cpp 与 silk 解码器 |
| `libvulkan-dev`、`glslc`、`spirv-tools` | ggml Vulkan 后端与其 shader 编译 |
| `python3` | 构建期补丁脚本（§10.3） |
| `golang` | 编译服务与 CLI（`GOTOOLCHAIN=local`） |

**运行期（最终镜像）**

| 依赖 | 用途 |
|---|---|
| `ffmpeg` | 所有非 silk 音频解码 + 重采样到 16k 单声道 |
| `libvulkan1`、`mesa-vulkan-drivers` | Vulkan loader + ICD（含软件实现，保证容器内始终可用） |
| `libstdc++6` | whisper.cpp 与 silk 解码器的 C++ 运行时 |
| `curl` | HEALTHCHECK |

**自检命令**

```bash
vulkaninfo --summary        # 宿主/容器内 Vulkan 设备一览
sttctl health               # 服务是否就绪、device 是不是 GPU
```

---

## 附录 B：排错记录

| 现象 | 原因 | 处理 |
|---|---|---|
| CI/Docker 编译报 `cannot find module ... internal/dict` | `.gitignore` 里 `dict/` 未锚定，git 匹配到任意层级同名目录，把源码目录一起忽略 | 目录模式一律加前导 `/`（`/dict/`、`/bin/` …） |
| `stdint.h: No such file or directory` | Debian 的 gcc/g++ 只是"推荐" `libc6-dev`，`--no-install-recommends` 装 gcc 不含头文件 | 装 `build-essential` |
| `undefined reference to SKP_Silk_SDK_Decode` | kn007/silk-v3-decoder 的 Makefile 里 `decoder` 未正确依赖静态库，`make -j` 抢跑链接 | 串行 `make`，失败先 `make clean` 重试 |
| 无 GPU 机器上 `SIGABRT: abort` / `vk::IncompatibleDriverError` | ggml-vulkan 的 C++ 异常穿透 C ABI | 构建期补丁（§10.3） |
| 客户端 14–31s | 传了相对路径 → 服务 400 | 客户端必须传绝对路径 |
| `hf-mirror` 下载 SSL 断 | 302 回 huggingface.co，CDN 被阻断 | 改用 `--url` 指定可用源 |
| ModelScope 上找不到 `ggml-*.bin` | 该站没有 whisper.cpp 格式模型 | 手动放置或用 `--url` |
| 同一模型出现两份 | 两个根目录各下一份 | 统一放 `$STT_DATA_DIR/models`，下载前校验 |

---

## 附录 C：目标环境

- CPU：Intel N100（2 vCPU 可用）
- iGPU：Intel UHD Graphics（ADL-N，24EU）
- 容器：Debian 13 (trixie)
- 推理：whisper.cpp v1.7.4 + ggml Vulkan 后端（`GGML_OPENMP=OFF`、`GGML_NATIVE=OFF`，静态链接）
- 模型：`ggml-small.bin`
- 测试音频：1.70s 中文语音（"关闭主卧的空调"）
- 待实测：端到端耗时（A1）、常驻 RSS

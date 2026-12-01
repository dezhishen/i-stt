---
name: local-voice-transcription
description: 把微信/QQ/Telegram 语音消息转成文字（本地 STT 服务，Intel iGPU 推理）。语音转不出文字、转写不准、转写太慢时使用。支持 silk/wav/mp3，支持按场景切换热词词典。所有操作统一走 sttctl CLI。
---

# 本地语音转写（local-voice-transcription）

**所有操作都用 `sttctl`**（由本仓库 Go SDK 构建的 CLI）。不要用 `curl`、不要手写 HTTP 请求、
不要自己拼 JSON —— CLI 已经封装了契约、错误分类和退出码。

## 何时用

- 收到语音消息但没法直接听 / 需要文字内容
- 转写结果错字多（专有名词、家电名、人名）
- 转写太慢，怀疑走成了 CPU

## 先决条件

- 服务默认地址 `http://127.0.0.1:8788`，用 `--server` 或 `STT_SERVER` 覆盖
- 安装 CLI（任一）：
  - 从 release 下载 `sttctl-<os>-<arch>`，`chmod +x` 后放进 `PATH`
  - `go install github.com/dezhishen/i-stt/sdk/go/cmd/sttctl@latest`
- 所有命令都支持 `--json`，便于脚本解析；失败时退出码非 0，**不要忽略**

## 版本与升级

```bash
sttctl version              # CLI 版本 + 服务端版本（服务端不可达 → 退出码 1）
sttctl version --offline    # 只看 CLI 版本
sttctl version --check      # 额外检查 GitHub 上是否有新 CLI（退出码 10 = 有新版本）
sttctl upgrade --check      # 只检查不安装
sttctl upgrade              # 升级到最新 release（自动校验 sha256）
```

CLI 与服务的 release 是同一个 tag；`sttctl version` 里两个版本号不一致时，优先升级 CLI。

## 常用命令

```bash
sttctl health                                    # ok / device / model / 版本
sttctl transcribe /data/voice.silk --group home  # 打印最终文本
sttctl transcribe --file ./voice.silk --group home  # 上传本地文件（不依赖服务端路径）
cat voice.wav | sttctl transcribe --file -       # 从 stdin 读
sttctl transcribe /data/voice.wav --raw          # 打印模型原始输出，便于调词典
sttctl transcribe /data/voice.wav --json         # 完整字段（device/dur/raw/...）
```

关键约束：
- 两种输入二选一：`path`（**服务端可见的绝对路径**，相对路径 400）或 `--file`（本地文件上传，含 stdin）
- 上传不经过共享卷，默认上限 `STT_MAX_UPLOAD`（32 MiB），超出 413
- `--group` 为空 = 不启用任何词典；可写 `--group home,work` 或重复传
- 没有鉴权，只在内网/单用户场景使用

## 先转写，再决定场景（两段式）

调用时你**通常还不知道**这段话属于什么领域 —— 要看到文本才知道。所以别在转写前"猜场景"。

```bash
# 1) 先不带分组转写，拿模型原始输出
sttctl transcribe /data/voice.silk --raw

# 2) 结合文本 + 会话上下文判断（家里？工作？）

# 3) 只对文本套用该场景的替换规则：不重跑模型，毫秒级
sttctl dict apply --group home --text "关闭主握的空调。"
# → 关闭主卧的空调
```

为什么这么设计：

- `vocab`（热词）必须**事前**给，否则 `initial_prompt` 不生效 —— 它只能依赖你转写前就知道的
  信息（哪个应用 / 哪个会话 / 哪个用户），比如 `--group hermes-home`
- `replace`（改错字）是纯字符串替换，**事后**做完全等价，而且可以换组重做
- 服务端可以配 `STT_DEFAULT_GROUPS`，让零参数调用也自带热词

**不要**为了选对热词而提前猜语义场景：猜错会把无关词表塞进 `initial_prompt`，反而降低准确率。

## 词典维护（治理）

治理的原则：**先搜、再小步改、最后试算**。不要一上来就整组覆盖。

```bash
# 1) 先看有没有现成的（避免重复添加、避免两个组打架）
sttctl dict search 主握

# 2) 小步改：只加/删这一条，不动组里其他内容
sttctl dict add  home --replace 小男瓜=小南瓜
sttctl dict add  home --vocab 扫地机
sttctl dict rm   home --replace 小男瓜          # 写 from 就删掉整条

# 3) 试算：不落库，先看效果
sttctl dict apply --group home --text "打开小男瓜"

# 4) 确实要整组重写时才用 put（会覆盖整组）
sttctl dict put work --file work.json

sttctl dict get home         # 看该组当前生效的 vocab / replace
sttctl dict                  # 所有分组
sttctl dict del home         # 幂等删除
```

运维/回滚：

```bash
sttctl dict stats                      # 分组数 / 缓存命中 / 淘汰，看是不是该重建
sttctl dict rebuild                    # 重扫目录、校验文件、清失效缓存
sttctl dict export --out dict.json     # 备份（含常用词典）
sttctl dict import --file dict.json    # 恢复；默认 merge，--mode replace 才会全删重建
```

约定：

- **常用词典**（服务端 `common.json`）跨应用生效，写好一次到处能用；不确定放哪时先放这里试
- 分组名用"应用/使用者"（`hermes-home`、`member-zhangsan`），不要用语义场景
- 同一错字两个组都有规则时，`freq` 大的优先；可以给它加 `freq`
- 改完不需要重启：文件变化会按 `mtime` 自动热加载

- `vocab` → 拼进 `initial_prompt`，引导模型认识这些词（建议 ≤80 词）
- `replace` → 对结果做确定性字符串替换，只处理"已经观察到的固定错字"
- 写入立即生效，无需重启服务

## 服务端配置（环境变量）

服务端**没有配置文件**，所有开关都是环境变量，改完重启容器生效（词典除外：文件改完按 mtime 热加载）。

和"转不出字 / 不准 / 太慢"直接相关的几个：

| 变量 | 默认 | 什么时候动它 |
|---|---|---|
| `STT_DEVICE` | `GPU` | 无核显机器上跑 → `CPU`。指定 GPU 却没有 GPU 设备时**启动直接失败**，不静默降级 |
| `STT_MODEL_AUTO_DOWNLOAD` | `true` | 启动时模型缺失/损坏自动下载；完全离线部署时设 `0` |
| `STT_AUDIO_CTX` | `0`（自适应） | 短音频延迟高 → 保持 `0`（按音频长度收窄 encoder 窗口）；只有在需要复现 30s 窗口行为时才设 `1500` |
| `STT_TEMPERATURE_INC` | `0` | 延迟忽高忽低（偶发几十秒）时先确认它是 `0`；`0.2` 会触发 whisper 的多轮重试 |
| `STT_RETRY_TEMPERATURE` | `0` | 重复循环的重解温度，默认关闭（靠折叠兜底）。打开 = **多跑一整遍解码**，实测 1.2s 音频 0.75s → 4.2s |
| `STT_MIN_SPEECH_SECONDS` | `1.2` | 短语音被识别成空 → 它控制"拼接补足到多长"，`0` = 不拼接 |
| `STT_MIN_VOICED_SECONDS` | `0.3` | 有效语音（时长 × 有声比例）低于它就返回空。返回空但人确实在说话 → 调小 |
| `STT_NO_SPEECH_THOLD` | `0.6` | **不要为短语音放宽**：放宽换来的是把噪音转成幻觉文本 |
| `STT_MAX_UPLOAD` | 32 MiB | `--file` 报 413 时调大 |
| `STT_LOG` / `STT_LOG_FILE` | `info` / `$STT_DATA_DIR/logs/stt.log` | 查延迟细节用 `STT_LOG=debug`（会打印 whisper 时间统计）；`off` = 只写 stdout |

完整表格见 `DESIGN.md` §6，不要在这里另记一份默认值。

## 排错顺序

1. `sttctl health` 失败 → 容器没起 / 端口不对 / `STT_BIND` 不是 `0.0.0.0`
2. `sttctl health` 里 `device=CPU` 但期望 GPU → `/dev/dri` 未透传或 `STT_DEVICE` 配错
3. `sttctl version` 两个版本不一致 → 先 `sttctl upgrade`
4. 转写慢 → 看 `sttctl transcribe --json` 里的 `device`；silk 请求还依赖服务端 `silk_v3_decoder`
5. 错字多 → `sttctl dict put` 加词/加替换，**不要**换模型
6. 偶发几十秒才返回 → 确认 `STT_TEMPERATURE_INC=0`、`STT_BEST_OF=1`、`STT_RETRY_TEMPERATURE=0`
7. 返回空文本 → 日志 `有效语音过短，直接返回空` 说明有效语音低于 `STT_MIN_VOICED_SECONDS`，属预期；
   日志 `音频有语音但模型没有输出` 说明确实有语音被吞了 → 调 `STT_MIN_SPEECH_SECONDS` 或换更大模型
8. 整段重复 → `STT_LOG=debug` 看有没有 `输出循环，已精确折叠` / `已近似折叠`；
   一条都没有说明重复没被检出，可临时开 `STT_RETRY_TEMPERATURE=0.4`（延迟翻倍）

## 不要做的事

- 不要在客户端加 CPU 静默回退：服务不可用时要显式失败
- 不要把词典合并成全局表：不同场景混在一起反而降准确率
- 不要为 GPU/CPU 维护两套镜像：用 `STT_DEVICE` 切换
- 不要绕过 CLI 直接 curl（会丢掉错误分类与版本校验）

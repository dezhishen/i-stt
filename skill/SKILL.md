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
sttctl transcribe /data/voice.wav --raw          # 打印模型原始输出，便于调词典
sttctl transcribe /data/voice.wav --json         # 完整字段（device/dur/raw/...）
```

关键约束：
- `path` 必须是**服务端可见的绝对路径**，相对路径会被 400 拒绝（CLI 退出码 1）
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

## 词典维护

```bash
sttctl dict                                        # 所有分组摘要
sttctl dict get home                               # 该组生效的 vocab / replace
sttctl dict put home --vocab 主卧,除湿 --replace 主握=主卧
sttctl dict put work --file work.json              # 整组 JSON 覆盖
sttctl dict del home                               # 幂等删除
```

- `vocab` → 拼进 `initial_prompt`，引导模型认识这些词（建议 ≤80 词）
- `replace` → 对结果做确定性字符串替换，只处理"已经观察到的固定错字"
- 写入立即生效，无需重启服务

## 排错顺序

1. `sttctl health` 失败 → 容器没起 / 端口不对 / `STT_BIND` 不是 `0.0.0.0`
2. `sttctl health` 里 `device=CPU` 但期望 GPU → `/dev/dri` 未透传或 `STT_DEVICE` 配错
3. `sttctl version` 两个版本不一致 → 先 `sttctl upgrade`
4. 转写慢 → 看 `sttctl transcribe --json` 里的 `device`；silk 请求还依赖服务端 `silk_v3_decoder`
5. 错字多 → `sttctl dict put` 加词/加替换，**不要**换模型

## 不要做的事

- 不要在客户端加 CPU 静默回退：服务不可用时要显式失败
- 不要把词典合并成全局表：不同场景混在一起反而降准确率
- 不要为 GPU/CPU 维护两套镜像：用 `STT_DEVICE` 切换
- 不要绕过 CLI 直接 curl（会丢掉错误分类与版本校验）

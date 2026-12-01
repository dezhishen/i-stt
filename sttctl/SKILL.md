---
name: sttctl
description: 用 sttctl 命令行操作本地语音转写服务（i-stt）：语音转文字、按场景套词典、维护热词与替换、查版本升级。语音转不出字、转写不准、转写太慢时使用。支持 silk/wav/mp3，支持本地文件上传与 stdin。
---

# sttctl —— 本地语音转写 CLI

**所有操作都走 `sttctl`**。不要用 `curl`、不要手写 HTTP 请求、不要自己拼 JSON——
CLI 已经封装了契约、错误分类和退出码。

服务端的部署与调参（模型目录、GPU/CPU、日志滚动等）不在本 skill 范围，
见 `DESIGN.md` §6。

## 何时用

- 收到语音消息但没法直接听 / 需要文字内容
- 转写结果错字多（专有名词、家电名、人名）
- 转写太慢，怀疑走成了 CPU

## 安装与连接

```bash
# 安装（任一）
# 1) release 里下载 sttctl-<os>-<arch>，chmod +x 放进 PATH
# 2) 源码安装
go install github.com/dezhishen/i-stt/sdk/go/cmd/sttctl@latest
```

连哪个服务按这个顺序确定，谁在前谁说话：

```
--server  →  $STT_SERVER  →  配置文件里的 server  →  http://127.0.0.1:8788
```

`-c` 指定的是**配置文件路径**，服务地址写在配置文件里；`--timeout` 同理，环境变量是 `STT_TIMEOUT`。

## 配置文件

不想每次敲 `--server` 就写一份 JSON。位置：`-c` 指定，或 `$STT_CONFIG`，
或默认 `~/.config/i-stt/sttctl.json`（默认路径不存在不算错误）。

```json
{
  "server": "http://192.168.1.10:8788",
  "timeout": "90s",
  "json": false,
  "groups": ["home"],
  "lang": "zh"
}
```

- 全部字段可选，缺省就不覆盖
- `timeout` 可以写 `"90s"` 或 `90`（秒）
- `groups` / `lang` 是 `transcribe` 与 `dict apply` 的默认值：命令行给了就盖掉它
- 优先级：命令行 > 环境变量 > 配置文件 > 内置默认

排查"到底连了谁"：

```bash
sttctl config              # 路径 + 生效的 server/timeout/json/groups/lang
sttctl config --path       # 只打印路径，给脚本用
sttctl -c ./sttctl.json config
```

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
sttctl health                                       # ok / device / model / 版本
sttctl transcribe /data/voice.silk --group home     # 打印最终文本
sttctl transcribe --file ./voice.silk --group home  # 上传本地文件（不依赖服务端路径）
cat voice.wav | sttctl transcribe --file -          # 从 stdin 读
sttctl transcribe /data/voice.wav --raw             # 打印模型原始输出，便于调词典
sttctl transcribe /data/voice.wav --json            # 完整字段（device/dur/raw/...）
```

关键约束：

- 两种输入二选一：`path`（**服务端可见的绝对路径**，相对路径 400）或 `--file`（本地文件上传，含 stdin）
- 上传不经过共享卷，默认上限 32 MiB，超出 413
- `--group` 为空 = 不用词典，但配置文件里配了 `groups` 时以它为准；可写 `--group home,work` 或重复传
- 所有命令都支持 `--json`，便于脚本解析；失败时退出码非 0，**不要忽略**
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

## 排错顺序

1. 连不上 → `sttctl config` 先看生效的 `server` 和配置文件路径，再接 `sttctl health`
2. `sttctl health` 失败 → 服务没起 / 端口不对 / `server` 指到了别处
3. `sttctl health` 里 `device=CPU` 但期望 GPU → 服务端没拿到 GPU，不是 CLI 的问题
4. `sttctl version` 两个版本不一致 → 先 `sttctl upgrade`
5. 转写慢 → 看 `sttctl transcribe --json` 里的 `device` 和 `dur`
6. 错字多 → `sttctl dict put` 加词/加替换，**不要**换模型
7. 返回空文本 → `--raw` 看是不是模型也没输出；短语音被判定"没人说话"属预期
8. 413 → 文件太大，走 `--file` 上传或改小文件

## 不要做的事

- 不要在客户端加 CPU 静默回退：服务不可用时要显式失败
- 不要把词典合并成全局表：不同场景混在一起反而降准确率
- 不要为换个服务地址就改脚本里的字面量：写进配置文件
- 不要绕过 CLI 直接 curl（会丢掉错误分类与版本校验）

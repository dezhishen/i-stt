---
name: local-voice-transcription
description: 把微信/QQ/Telegram 语音消息转成文字（本地 STT 服务，Intel iGPU 推理）。语音转不出文字、转写不准、转写太慢时使用。支持 silk/wav/mp3，支持按场景切换热词词典。
---

# 本地语音转写（local-voice-transcription）

## 何时用

- 收到语音消息但没法直接听 / 需要文字内容
- 已有的转写结果错字多（专有名词、家电名、人名）
- 转写太慢，怀疑走成了 CPU

## 服务契约（细节见 DESIGN.md §4）

- 基址：`http://127.0.0.1:8788`（容器内 `stt:8788`）
- `GET /health` → `{"ok":true,"device":"GPU","model":"..."}`
- `POST /transcribe`
  ```json
  {"path": "/绝对路径/xxx.silk", "language": "zh", "groups": ["home"]}
  ```
  → `{"text":"最终文本","raw":"模型原始输出","device":"GPU","groups":["home"],"dur":1.7}`
- `GET /dict` → 分组摘要；`GET /dict?groups=home` → 该组生效内容
- `PUT /dict/{group}` / `DELETE /dict/{group}`

关键约束：
- `path` 必须是**服务端可见的绝对路径**，相对路径会被 400 拒绝
- `groups` 为空 = 不启用任何词典
- 没有鉴权，只在内网/单用户场景使用

## 排错顺序

1. `GET /health` 不通 → 容器没起 / 端口或 bind 地址不对（容器内必须 `STT_BIND=0.0.0.0`）
2. `device` 是 `CPU` 但期望 GPU → `/dev/dri` 未透传，或 `STT_DEVICE` 配错；看启动日志里的"可见计算设备"
3. 转写慢 → 先看响应里的 `device`；再确认 `STT_DEVICE=GPU`；silk 请求还依赖 `silk_v3_decoder` 是否存在
4. 报 `input not found: xxx` → 客户端传了相对路径，或文件不在容器挂载里
5. 错字多 → 加词典组（见下），**不要**去换模型

## 词典维护

按场景分组，请求时显式指定，避免词表互相污染：

```bash
curl -X PUT http://127.0.0.1:8788/dict/home \
  -H 'Content-Type: application/json' \
  -d '{"vocab":["主卧","除湿","小南瓜"],"replace":[{"from":"主握","to":"主卧"}]}'
```

- `vocab` → 拼进 `initial_prompt`，引导模型认识这些词（建议 ≤80 词）
- `replace` → 对结果做确定性字符串替换，处理"已经观察到的固定错字"
- 写入立即生效，无需重启

## 不要做的事

- 不要在客户端加 CPU 静默回退：服务不可用时要显式失败（非 0 退出码），否则故障会被掩盖
- 不要把词典合并成全局表：不同场景的域名混在一起反而降准确率
- 不要为 GPU/CPU 维护两套镜像：用 `STT_DEVICE` 切换

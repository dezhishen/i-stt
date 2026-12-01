# syntax=docker/dockerfile:1.7
#
# 单一镜像，设备通过 STT_DEVICE 切换（DESIGN.md R8）。
# 与 DESIGN.md §8 的差异：走 Vulkan（whisper.cpp）而非 OpenVINO/OpenCL，
# 因此不需要附录 A 的 7 个 Intel compute-runtime deb，运行时用 Mesa ANV。

# ---------------------------------------------------------------- whisper.cpp
FROM debian:trixie-slim AS whisper-build
# build-essential 必须装：Debian 的 gcc/g++ 只是 *推荐* libc6-dev，
# 用 --no-install-recommends 单独装 g++ 会得到 "stdint.h: No such file"
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git cmake build-essential \
      libvulkan-dev glslc spirv-tools python3 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY scripts/ ./scripts/
RUN bash scripts/build-whisper.sh

# ---------------------------------------------------------------- go 二进制
FROM debian:trixie-slim AS go-build
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates golang build-essential libvulkan-dev \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
ENV GOTOOLCHAIN=local
# 版本信息由 CI 注入；直接 docker build 时退化到 dev/none。
# 之前写死 main.version=docker，导致 /health 永远只回 "docker"。
ARG VERSION=dev
ARG COMMIT=none
ARG BUILT=unknown
COPY --from=whisper-build /src/third_party ./third_party
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=1 go build -tags whispercpp -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.built=${BUILT}" \
      -o /out/stt ./cmd/stt \
 && ldd /out/stt

# ---------------------------------------------------------------- silk 解码器
FROM debian:trixie-slim AS silk-build
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git build-essential \
 && rm -rf /var/lib/apt/lists/*
COPY scripts/ /tmp/scripts/
RUN bash /tmp/scripts/build-silk.sh --prefix /out && ls -l /out

# ---------------------------------------------------------------- runtime
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl \
      ffmpeg \
      libvulkan1 mesa-vulkan-drivers \
      libstdc++6 \
 && rm -rf /var/lib/apt/lists/*

COPY --from=go-build /out/stt /usr/local/bin/stt
COPY --from=silk-build /out/silk_v3_decoder /usr/local/bin/silk_v3_decoder

# 镜像就是分发行为：MIT 与第三方许可要求随二进制附带声明
COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/i-stt/

# 设备靠环境变量切换，只有一份镜像（R8）。
# 目录结构不暴露成配置：所有落盘内容固定挂在 STT_DATA_DIR 下
#   /data/models/   ggml 模型
#   /data/dict/     common.json + groups/*.json
#   /data/logs/     stt.log 及其滚动归档
ENV STT_DATA_DIR=/data \
    STT_MODEL=ggml-small.bin \
    STT_DEVICE=GPU \
    STT_PORT=8788 \
    STT_BIND=0.0.0.0 \
    STT_LOCK=/tmp/stt-gpu-server.lock \
    STT_SILK_DECODER=/usr/local/bin/silk_v3_decoder

# 模型与词典不烤进镜像（DESIGN.md §7），统一挂载 /data
VOLUME ["/data"]

EXPOSE 8788

# start-period 留给模型加载、首次 Vulkan 管线创建，以及首次启动时的模型下载
# （ggml-small 约 466 MB，慢网下可能要几分钟）
HEALTHCHECK --interval=30s --timeout=3s --start-period=300s --retries=3 \
  CMD curl -sf http://127.0.0.1:8788/health || exit 1

ENTRYPOINT ["/usr/local/bin/stt"]

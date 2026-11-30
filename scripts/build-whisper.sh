#!/usr/bin/env bash
# 编译 whisper.cpp（Vulkan 后端）并把静态库集中到 third_party/whisper.cpp/lib。
#
# 依据 DESIGN.md §10.3：Go 化时服务层用 Go，推理由 whisper.cpp 提供。
# 产物：
#   third_party/whisper.cpp/include/          头文件
#   third_party/whisper.cpp/ggml/include/     ggml 头文件
#   third_party/whisper.cpp/lib/lib*.a        静态库（cgo -L 指向这里）
#
# 环境变量：
#   WHISPER_VERSION  默认 v1.7.4
#   GGML_VULKAN      默认 ON（设成 OFF 走纯 CPU，配合 -tags whispercpu）
set -euo pipefail

WHISPER_VERSION="${WHISPER_VERSION:-v1.7.4}"
GGML_VULKAN="${GGML_VULKAN:-ON}"
WHISPER_REPO="${WHISPER_REPO:-https://github.com/ggml-org/whisper.cpp.git}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="$ROOT/third_party/whisper.cpp"

if [ ! -f "$SRC/CMakeLists.txt" ]; then
  echo "==> 拉取 whisper.cpp $WHISPER_VERSION"
  rm -rf "$SRC"
  git clone --depth 1 --branch "$WHISPER_VERSION" "$WHISPER_REPO" "$SRC"
fi

# Vulkan 构建依赖 glslc 编译 shader。
if [ "$GGML_VULKAN" = "ON" ] && ! command -v glslc >/dev/null 2>&1; then
  echo "!! 找不到 glslc，请安装 shaderc 工具链（Debian: apt-get install glslc libvulkan-dev）" >&2
  exit 1
fi

# 上游 bug：没有可用 Vulkan 驱动时 ggml_vk_instance_init() 抛出的 C++ 异常
# 会穿透 C ABI 触发 SIGABRT（GPU 模式与 CPU 模式都会崩）。构建期打补丁。
if [ "$GGML_VULKAN" = "ON" ]; then
  if [ "${STT_SKIP_VK_PATCH:-0}" = "1" ]; then
    echo "==> 跳过 ggml-vulkan 补丁（STT_SKIP_VK_PATCH=1）"
  else
    python3 "$ROOT/scripts/patch-vulkan-no-driver.py" \
      "$SRC/ggml/src/ggml-vulkan/ggml-vulkan.cpp"
  fi
fi

echo "==> 配置 CMake（GGML_VULKAN=$GGML_VULKAN）"
cmake -S "$SRC" -B "$SRC/build" \
  -DCMAKE_BUILD_TYPE=Release \
  -DBUILD_SHARED_LIBS=OFF \
  -DWHISPER_BUILD_TESTS=OFF \
  -DWHISPER_BUILD_EXAMPLES=OFF \
  -DWHISPER_BUILD_SERVER=OFF \
  -DGGML_OPENMP=OFF \
  -DGGML_VULKAN="$GGML_VULKAN" \
  -DGGML_NATIVE=OFF

echo "==> 编译"
cmake --build "$SRC/build" -j"$(nproc 2>/dev/null || echo 2)"

echo "==> 收集静态库"
mkdir -p "$SRC/lib"
find "$SRC/build" -type f \( -name 'libwhisper.a' -o -name 'libggml*.a' \) -exec cp -f {} "$SRC/lib/" \;

if [ ! -f "$SRC/lib/libwhisper.a" ]; then
  echo "!! 没有找到 libwhisper.a，构建可能失败" >&2
  exit 1
fi

ls -1 "$SRC/lib"
echo "==> 完成，可以执行：go build -tags whispercpp ./cmd/stt"

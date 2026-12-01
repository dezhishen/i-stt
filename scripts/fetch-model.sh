#!/usr/bin/env bash
# 幂等下载 whisper.cpp 的 ggml 模型（DESIGN.md §7.2 / §7.3）。
#
# 用法：
#   scripts/fetch-model.sh                      # 用默认候选源下载 ggml-small.bin
#   scripts/fetch-model.sh --url <URL> [--sha256 <HASH>]
#   scripts/fetch-model.sh --name ggml-base.bin --dir ./data/models
#
# 幂等性：目标文件存在、magic 正确、（给了 --sha256 时）校验通过 → 直接跳过。
# 完整性：先下到 .part，校验通过后才 rename，避免半截文件被当成"已存在"。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

DEST_DIR="${STT_MODELS_DIR:-$ROOT/data/models}"
NAME="ggml-small.bin"
URL="${STT_MODEL_URL:-}"
SHA256="${STT_MODEL_SHA256:-}"

while [ $# -gt 0 ]; do
  case "$1" in
    --dir) DEST_DIR="$2"; shift 2 ;;
    --name) NAME="$2"; shift 2 ;;
    --url) URL="$2"; shift 2 ;;
    --sha256) SHA256="$2"; shift 2 ;;
    -h|--help) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

TARGET="$DEST_DIR/$NAME"
mkdir -p "$DEST_DIR"

# ModelScope 的下载 API 形状（DESIGN.md §7.3：国内 hf-mirror 会 302 回 huggingface.co 导致阻断）：
#   https://modelscope.cn/api/v1/models/{repo}/repo?Revision=master&FilePath={file}
#
# 注意：ModelScope 上并不总能找到 whisper.cpp 的 ggml-*.bin（实测多个仓库 404），
# 因此这里不内置"猜测"的候选源——猜错的 URL 只会让失败更难懂。
# 请用 --url 指定一个确认可用的地址。
if [ -z "$URL" ]; then
  cat >&2 <<EOF
!! 未指定模型下载地址。

   whisper.cpp 需要 ggml-*.bin，而它不在 Debian/ModelScope 的常规索引里
   （DESIGN.md §10.2 ① 已记录这个分发风险）。请二选一：

   1) 用 --url 指定可用的直链：
        scripts/fetch-model.sh --url <URL> [--sha256 <HASH>] [--name ggml-small.bin]

   2) 手动把模型放到 $TARGET

   参考地址形状（可用性需自行确认）：
      https://modelscope.cn/api/v1/models/<owner>/<repo>/repo?Revision=master&FilePath=ggml-small.bin
      https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.bin   # 国内常被阻断
EOF
  exit 1
fi
CANDIDATES=("$URL")

# ggml 文件 magic：ggml / ggmf / ggjt / GGUF
magic_ok() {
  local f="$1"
  [ -f "$f" ] || return 1
  local m
  m="$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')"
  case "$m" in
    67676d6c|67676d66|67676a74|47475546) return 0 ;;
    *) return 1 ;;
  esac
}

verify() {
  local f="$1"
  magic_ok "$f" || { echo "!! $f 不是合法的 ggml/gguf 模型（magic 不匹配）" >&2; return 1; }
  if [ -n "$SHA256" ]; then
    local got
    got="$(sha256sum "$f" | cut -d' ' -f1)"
    if [ "$got" != "$SHA256" ]; then
      echo "!! sha256 不匹配：期望 $SHA256，实际 $got" >&2
      return 1
    fi
  fi
  return 0
}

if [ -f "$TARGET" ] && verify "$TARGET" 2>/dev/null; then
  echo "==> 已存在且校验通过，跳过下载: $TARGET ($(du -h "$TARGET" | cut -f1))"
  exit 0
fi

for url in "${CANDIDATES[@]}"; do
  echo "==> 尝试下载 $url"
  tmp="$TARGET.part"
  rm -f "$tmp"
  if curl -fL --retry 3 --retry-delay 2 --connect-timeout 15 -o "$tmp" "$url"; then
    if verify "$tmp"; then
      mv -f "$tmp" "$TARGET"
      echo "==> 完成: $TARGET ($(du -h "$TARGET" | cut -f1))"
      exit 0
    fi
  fi
  rm -f "$tmp"
  echo "!! 该源失败，尝试下一个"
done

cat >&2 <<EOF
!! 所有下载源都失败了。DESIGN.md §7.3 已记录：HuggingFace 直连在国内不可靠。
   请手动获取 ggml 模型后放到 $TARGET，或用 --url 指定可用镜像：
     scripts/fetch-model.sh --url <URL> --sha256 <HASH>
EOF
exit 1

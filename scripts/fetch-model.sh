#!/usr/bin/env bash
# 幂等下载 whisper.cpp 的 ggml 模型（DESIGN.md §7.2 / §7.3）。
#
# 说明：服务启动时已能自动下载（STT_MODEL_AUTO_DOWNLOAD 默认开），
# 这个脚本用于预热卷、离线环境或 CI。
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

DEST_DIR="${STT_DATA_DIR:-$ROOT/data}/models"
NAME="ggml-small.bin"
BASE_URL="${STT_MODEL_BASE_URL:-https://huggingface.co/ggerganov/whisper.cpp/resolve/main}"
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
# 默认走 whisper.cpp 官方模型库（跟服务内自动下载同一套约定）。
# 国内直连不通时：--url 给直链，或 STT_MODEL_BASE_URL 给镜像基地址。
if [ -z "$URL" ]; then
  URL="${BASE_URL%/}/$NAME"
fi
echo "==> 下载源: $URL"
CANDIDATES=("$URL")

# ggml 文件 magic：ggml / ggmf / ggjt / GGUF
magic_ok() {
  local f="$1"
  [ -f "$f" ] || return 1
  local m
  m="$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')"
  # 字节序陷阱：whisper.cpp 的转换成脚本写 struct.pack("i", 0x67676d6c)，
  # little-endian 落盘后头部是 6c6d6767（"lmgg"），不是 67676d6c（"ggml"）。
  # 两种顺序都接受；GGUF 是 memcpy("GGUF")，落盘就是 47475546。
  case "$m" in
    67676d6c|6c6d6767|67676d66|666d6767|67676a74|746a6767|47475546|46554747) return 0 ;;
    *) return 1 ;;
  esac
}

verify() {
  local f="$1"
  magic_ok "$f" || { echo "!! $f 不是合法的 ggml/gguf 模型（magic=$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')）" >&2; return 1; }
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

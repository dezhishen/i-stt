#!/usr/bin/env bash
# 编译 silk v3 解码器（微信/QQ 语音），安装成 silk_v3_decoder。
#
# 用法：
#   scripts/build-silk.sh [--prefix /usr/local/bin]
#
# 产物被 stt 服务以 `silk_v3_decoder <input.silk> <output.pcm>` 的方式调用，
# 输出裸 s16le / 24000Hz / 单声道（可用 STT_SILK_RATE 覆盖）。
set -euo pipefail

PREFIX="/usr/local/bin"
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) PREFIX="$2"; shift 2 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

SILK_REPO="${SILK_REPO:-https://github.com/kn007/silk-v3-decoder.git}"
SILK_REF="${SILK_REF:-master}"

SRC="${SILK_SRC:-/tmp/silk-v3-decoder}"

if [ ! -d "$SRC/.git" ] && [ ! -f "$SRC/README.md" ]; then
  echo "==> 拉取 silk-v3-decoder ($SILK_REF)"
  rm -rf "$SRC"
  git clone --depth 1 --branch "$SILK_REF" "$SILK_REPO" "$SRC"
fi

build() {
  local dir="$1"
  echo "==> 尝试编译 $dir"
  if [ -f "$dir/Makefile" ]; then
    make -C "$dir" -j"$(nproc 2>/dev/null || echo 2)" || return 1
    return 0
  fi
  return 1
}

if ! build "$SRC/silk" && ! build "$SRC"; then
  echo "!! silk 解码器编译失败。请手动编译后安装为 $PREFIX/silk_v3_decoder" >&2
  echo "   参考：https://github.com/kn007/silk-v3-decoder" >&2
  exit 1
fi

BIN="$(find "$SRC" -maxdepth 3 -type f -perm -u+x \
        \( -name 'decoder' -o -name 'silk_v3_decoder' -o -name 'silk2pcm' \) | head -n1)"
if [ -z "${BIN:-}" ]; then
  echo "!! 没有找到编译产物（decoder / silk_v3_decoder）" >&2
  exit 1
fi

echo "==> 安装 $BIN -> $PREFIX/silk_v3_decoder"
install -D -m 0755 "$BIN" "$PREFIX/silk_v3_decoder"
"$PREFIX/silk_v3_decoder" 2>&1 | head -n 3 || true
echo "==> 完成"

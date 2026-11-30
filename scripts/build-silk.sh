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

# 预检：编译 silk 需要 C 标准库头文件。
# Debian/Ubuntu 上 gcc 只是 *推荐* libc6-dev，用 --no-install-recommends 装 gcc
# 会得到 "stdint.h: No such file or directory"（Docker 构建曾因此失败）。
require_c_headers() {
  local tmp
  tmp="$(mktemp -d)"
  printf 'int main(void){return 0;}\n' > "$tmp/t.c"
  if ! gcc -o "$tmp/t" "$tmp/t.c" >"$tmp/log" 2>&1; then
    echo "!! 无法编译最小 C 程序，缺少 libc 开发头文件：" >&2
    sed 's/^/   /' "$tmp/log" >&2
    echo "   Debian/Ubuntu 修复：apt-get install -y --no-install-recommends build-essential" >&2
    rm -rf "$tmp"
    return 1
  fi
  rm -rf "$tmp"
  return 0
}

build() {
  local dir="$1"
  [ -f "$dir/Makefile" ] || return 1
  echo "==> 尝试编译 $dir"
  # 必须串行：上游 Makefile 的 decoder 目标没有正确依赖 libSKP_SILK_SDK.a，
  # make -j 会在静态库写完之前就去链接，报 SKP_Silk_SDK_Decode 未定义。
  if make -C "$dir"; then
    return 0
  fi
  echo "==> 编译失败，清理后重试一次"
  make -C "$dir" clean >/dev/null 2>&1 || true
  make -C "$dir"
}

require_c_headers || exit 1

if ! build "$SRC/silk" && ! build "$SRC"; then
  echo "!! silk 解码器编译失败。请手动编译后安装为 $PREFIX/silk_v3_decoder" >&2
  echo "   参考：https://github.com/kn007/silk-v3-decoder（用法：decoder in.bit out.pcm）" >&2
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

# 解码器无参数时会打印 usage 并以非 0 退出，这里只做存在性验证。
usage="$("$PREFIX/silk_v3_decoder" 2>&1 || true)"
if ! printf '%s' "$usage" | grep -qi 'usage'; then
  echo "!! $PREFIX/silk_v3_decoder 不像一个可用的 silk 解码器：" >&2
  printf '%s\n' "$usage" | head -n 5 >&2
  exit 1
fi
printf '%s\n' "$usage" | head -n 2
echo "==> 完成"

#!/usr/bin/env python3
"""让 ggml-vulkan 在"没有可用 Vulkan 驱动"时优雅降级，而不是 SIGABRT。

背景（实测）：
    在只装了 libvulkan.so.1、却没有任何 Vulkan ICD 的机器上，
    `vk::createInstance()` 会抛 `vk::IncompatibleDriverError`。
    ggml 的 `ggml_vk_instance_init()` 没有 try/catch，C++ 异常穿透 C ABI 边界，
    触发 std::terminate → SIGABRT。后果是：
      - `STT_DEVICE=GPU` 时不是打印明确错误，而是进程崩溃
      - `STT_DEVICE=CPU` 时也会崩，因为 whisper_init 无条件调用
        ggml_backend_dev_count()（见 src/whisper.cpp）
    上游 master 仍未修复，因此构建期打这个补丁。

补丁行为：catch 住异常 → 打印一行错误 → Vulkan 设备数为 0。
之后由 Whisper 的 GPU 回退与我们的 STT_DEVICE 校验负责给出明确结论。

用法：
    patch-vulkan-no-driver.py <路径>/ggml/src/ggml-vulkan/ggml-vulkan.cpp
退出码：0 已打好/本来就是好的；1 找不到补丁锚点（上游改动，需人工跟进）。
"""

import sys

MARKER = "ggml_vulkan: no usable Vulkan driver"
ANCHOR = "    vk_instance.instance = vk::createInstance(instance_create_info);"
PATCHED = """\
    try {
        vk_instance.instance = vk::createInstance(instance_create_info);
    } catch (const std::exception & e) {
        // 没有可用驱动（典型场景：容器/无核显机器只挂了 libvulkan 但没装 ICD）。
        // 这里必须自己兜住：异常一旦穿出 C ABI 就是 std::terminate → SIGABRT。
        std::cerr << "ggml_vulkan: no usable Vulkan driver (" << e.what()
                  << "); Vulkan backend disabled" << std::endl;
        return;
    }"""


def main(argv):
    if len(argv) != 2:
        print("用法: patch-vulkan-no-driver.py <ggml-vulkan.cpp>", file=sys.stderr)
        return 2

    path = argv[1]
    try:
        with open(path, encoding="utf-8") as f:
            src = f.read()
    except OSError as e:
        print(f"!! 无法读取 {path}: {e}", file=sys.stderr)
        return 1

    if MARKER in src:
        print(f"==> {path}: 补丁已存在，跳过")
        return 0

    if ANCHOR not in src:
        print(
            f"!! {path}: 未找到 createInstance 调用点。\n"
            "   上游可能已重构或已自行修复，请人工确认后更新本脚本"
            "（或用 STT_SKIP_VK_PATCH=1 临时跳过）。",
            file=sys.stderr,
        )
        return 1

    with open(path, "w", encoding="utf-8") as f:
        f.write(src.replace(ANCHOR, PATCHED, 1))
    print(f"==> {path}: 已应用补丁（无 Vulkan 驱动时不再 SIGABRT）")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

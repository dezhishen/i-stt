# 第三方组件与许可

本项目自身以 **MIT** 发布（见 `LICENSE`）。下面是运行/构建时用到的第三方组件，
选 MIT 的前提是**没有 GPL/AGPL 之类的传染性依赖**：

| 组件 | 许可 | 与本项目的关系 | 影响 |
|---|---|---|---|
| Go 标准库 | BSD-3-Clause | 静态链接进二进制 | 允许，保留版权声明 |
| [whisper.cpp](https://github.com/ggml-org/whisper.cpp) | MIT | 构建期编译为静态库并链接 | 允许，保留版权声明 |
| [ggml](https://github.com/ggml-org/ggml)（随 whisper.cpp） | MIT | 同上 | 允许 |
| [silk-v3-decoder](https://github.com/kn007/silk-v3-decoder) | MIT（外层脚本与解码器） | 构建期编译，产物拷进镜像 | 允许 |
| Skype Silk SDK（`silk-v3-decoder` 内嵌） | Skype 的 3 条款 BSD 式许可 | 同上 | 允许再分发，需保留版权与许可声明；不得用 Skype 名义背书 |
| `ffmpeg` | LGPL/GPL（Debian 发行版构建） | **以子进程方式调用**，不链接、不随源码分发 | 不构成本项目的衍生作品 |
| `libvulkan1`、`mesa-vulkan-drivers` | MIT / Apache-2.0 等 | 运行期由系统包管理器安装，动态链接 | 允许 |
| Vulkan-Headers / glslc | Apache-2.0 | 仅构建期用于编译 shader | 允许 |

## 为什么选 MIT

- 依赖里没有 copyleft（GPL/AGPL/LGPL）被**静态链接**进本项目代码；ffmpeg 只是子进程调用，
  silk 只在镜像构建阶段编译。
- MIT 是这些依赖许可的"共同子集"里最宽松、最短的一份：兼容 MIT/BSD/Apache-2.0，
  不引入 Apache-2.0 的 NOTICE 与专利终止条款负担。

## 分发镜像时的义务

如果你二次分发构建好的镜像：

1. 随附本仓库的 `LICENSE` 与本文档；
2. 保留 whisper.cpp / ggml / silk-v3-decoder / Skype Silk SDK 的版权与许可声明
   （上游源码里已包含，镜像里的静态链接二进制已满足"binary form 保留声明"的常见理解，
   但**建议**把它们一并放进镜像或发布物）；
3. 不要用 "Skype" 或上游项目名称为你的分发背书。

<div align="center">

# aero-ios

**纯 Go 零 CGO 的 iOS 15–27+ 控制引擎：60fps H.264 + 48kHz 音频 WebCodecs 多标签远控流池、CLI、Go SDK 与内置 MCP Server**

*8.3 MB 零 CGO 单二进制 · 零 Node.js · 零 Python · 100% 纯离线零遥测 · AGPLv3*

[![Go](https://img.shields.io/badge/Go-1.24%2B%20Zero--CGO-00ADD8?logo=go&logoColor=white)](#快速上手)
[![Platforms](https://img.shields.io/badge/iOS-15--27%2B%20%26%20Simulators-18181b?logo=apple&logoColor=white)](#5-阶-ios-能力路由矩阵)
[![Streaming](https://img.shields.io/badge/Stream-60fps%20H.264%20%2B%2048kHz%20Audio-2563eb)](#60fps-h264--48khz-音频多标签-web-远控台)
[![MCP & CLI](https://img.shields.io/badge/AI%20%26%20CLI-23%20MCP%20Tools%20%2B%20SDK-16a34a)](#2-一行接入-ai-编程工具codex--claude-code--antigravity)
[![License](https://img.shields.io/badge/License-AGPL--3.0-6366f1)](./LICENSE)

[**`English`**](./README.md) | **`简体中文`**

</div>

![AI 编程工具通过 aero-ios MCP 操控真实 iPhone 实景示意](./docs/assets/01-ai-mcp-showcase.jpg)

---

## 为什么做 `aero-ios`？

无论是日常 iOS 开发调试、CI 自动化，还是让 AI 编程助手操控真机，以往往往要同时折腾 Python 工具链、Node.js 包装层、手工隧道转发和慢吞吞的 HTTP 轮询截屏。

**`aero-ios`** 把完整的纯 Go iOS 底层能力打包进一个 **8.3 MB** 单文件二进制，同时面向 **人类开发者、CI 流水线、Go 项目以及 AI 编程助手**：

- **AI 原生 MCP Server 与极简 `#E1` 控件树编号（`aero-ios mcp`）**
  - 支持**无头 `stdio` 模式**直接操控连在电脑上的 iPhone 真机与 Xcode 模拟器（无需先启后台服务），也可通过 `aero-ios up` 暴露 Streamable HTTP（`/api/v1/mcp`）。
  - 自动为屏幕交互控件分配极简编号（`#E1`、`#E2`...）与确定性页面指纹 `snapshotId`——AI 报编号即可精准点击，告别每步上传高清截图烧 Token；操作前自动核对 `expectedSnapshotId`，遇到突发系统权限弹窗或广告立刻拦截返回 `STALE_SNAPSHOT`，杜绝误触。
- **60fps H.264 + 48kHz 音频 WebCodecs 实时远控与多标签流池（`aero-ios up`）**
  - 配套 macOS 通用 CoreMediaIO 采集助手（`tools/ios-cmio-stream`，100% 苹果公开框架），**无需安装/签名 WDA** 即可输出 **60fps VideoToolbox 硬件 H.264 + 48kHz 立体声 PCM 音频**。
  - **多标签无感流池（`pkg/streampool`）**：同一台 iPhone 同时在多个浏览器标签页打开观看时，底层只维护**一条**硬件视频流；自动缓存 `ScreenMeta` + SPS/PPS + 最新 GOP + `AudioConfig`，新开标签秒出画面不黑屏、刷新页面不触发 USB Config 4↔5 重枚举；每个观看者独立有界背压队列，慢标签自动丢过期 P 帧同时严保关键配置帧顺序。
  - 内置经过真机加固的边界防滑出触控映射（window 级拖拽监听、`pointercancel` 转 `Up`、逻辑边界钳位）与 MJPEG 自动降级。
- **全代际 iOS 15–27+ 真机与 Xcode 模拟器引擎（`pkg/ios`）**
  - **iOS 27+ 零 WDA 原生控制**：纯 Go HTTP/2 RemoteXPC 隧道（`rsd_tunnel`）、CoreDevice `UniversalHIDClient` 与 `axAuditDaemon`（`dtx` + 二进制 plist）。
  - **iOS 17–26 自适应路由**：零 WDA CoreMediaIO 投屏与截屏、托管 WDA 启动器（`xcrun devicectl` / `xcodebuild`）、ATIA v2 原生 Agent 支持及开放 NDJSON 硬件 HID 桥（如 ESP32-S3）。
  - **真机实战加固**：2GB 老机 SpringBoard 防 Jetsam OOM 路由（`/wda/accessibleSource`）、边界防滑出修复、`lockdownd` AFC EscrowBag EOF 修复。

---

## 60fps H.264 + 48kHz 音频多标签 Web 远控台

一行命令拉起内嵌 WebCodecs 远控台，点顶栏 **`New Tab (Pool)`** 可直接打开多个浏览器标签共享同一条 USB 60fps 硬件流：

```bash
./bin/aero-ios up
# 自动打开 http://127.0.0.1:8787
#   - 60fps WebCodecs GPU H.264 + 48kHz 立体声 WebAudio 实时远控
#   - 多标签流池（N 个浏览器标签共享 1 条 USB 硬件流，零重枚举、新标签秒出画面）
#   - 右侧内置 #E1 实时控件树与悬浮框选高亮点击
#   - 同时在 http://127.0.0.1:8787/api/v1/mcp 暴露 Streamable HTTP MCP
```

![aero-ios 60fps WebCodecs + 48kHz 音频多标签流池远控台展示](./docs/assets/02-webcodecs-multitab-remote.jpg)

---

## 快速上手

### 1. 多种安装方式（`npx` / Homebrew / Scoop / 一键脚本 / Go）

```bash
# 方式 A：npx 零安装直启（macOS 自动内嵌 60fps CoreMediaIO 通用助手！）
npx -y aero-ios up
# 国内加速源：
npx --registry=https://registry.npmmirror.com -y aero-ios up

# 方式 B：Homebrew（macOS / Linux）
brew install yingshuaichen/tap/aero-ios

# 方式 C：Windows Scoop
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-ios

# 方式 D：一键脚本（macOS / Linux，内置 SHA-256 校验与国内镜像自动兜底）
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.sh | sh

# 方式 E：Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.ps1 | iex

# 方式 F：Go 直接安装（国内可配 GOPROXY=https://goproxy.cn,direct）
go install github.com/yingshuaichen/aero-ios/cmd/aero-ios@latest
```

或从源码编译：

```bash
git clone https://github.com/yingshuaichen/aero-ios.git
cd aero-ios

# 编译零 CGO 纯 Go 单文件（约 8.4 MB）
make build

# （macOS 推荐）编译 arm64 + x86_64 通用 CoreMediaIO 60fps H.264 + 48kHz 音频采集助手
./scripts/build-cmio-universal.sh --install
```

### 2. 一行接入国内外主流 AI 编程工具与 MCP 客户端

`aero-ios mcp` 会自动探测本机是否正在运行 `aero-ios up`——**有则透明复用共享 USB/流池（边在浏览器 60fps 围观 AI 操作边避免 USB 抢占）**，没有则无缝无头直连真机与模拟器：

```bash
# 支持：cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#      windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
# 加上 --npx 可直接写入零路径依赖的 npx 启动配置
npx -y aero-ios mcp install --client cursor --npx
npx -y aero-ios mcp install --client claude-code --npx
npx -y aero-ios mcp install --client trae-cn --npx
npx -y aero-ios mcp install --client antigravity --npx
npx -y aero-ios mcp install --client windsurf --npx

# 安装官方 SKILL.md（支持 codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir）
npx -y aero-ios skill install --target agents
```

也可直接复制零安装 MCP JSON 粘贴到任意客户端（Cursor、Claude Desktop、Trae / Trae CN、Windsurf、Cline、Cherry Studio 等）：

```json
{
  "mcpServers": {
    "aero-ios": {
      "command": "npx",
      "args": ["-y", "aero-ios", "mcp"]
    }
  }
}
```

### 3. 日常 CLI 与 CI 命令

```bash
./bin/aero-ios doctor                         # 体检 usbmuxd / CoreMediaIO / xcrun / 在线设备
./bin/aero-ios devices --json                 # 列出真机与已启动的 Xcode 模拟器
./bin/aero-ios screenshot --out screen.png    # 零 WDA 优先截屏
./bin/aero-ios ui-tree --json                 # 获取带 #E1 编号与 snapshotId 的实时控件树
./bin/aero-ios tap --snapshot snap_xxx #E1    # 带防弹窗误触护栏的精准点击
./bin/aero-ios app install ./Demo.ipa         # 装包 / 启停 / 卸载
./bin/aero-ios logs --lines 100               # 拉取实时 syslog
./bin/aero-ios crashes list                   # 列出设备 .ips / .crash 崩溃报告
./bin/aero-ios crashes read MyApp.ips         # 读取崩溃堆栈原文
./bin/aero-ios file ls /                      # 浏览 AFC 媒体文件
./bin/aero-ios file pull /DCIM/a.jpg ./a.jpg  # 拉取真机文件到本地
./bin/aero-ios webview list                   # 列出 Safari / WKWebView H5 页面
./bin/aero-ios webview eval page-1 "document.title"
```

### 4. 作为纯 Go SDK 引入

```go
package main

import (
	"context"
	"fmt"

	"github.com/yingshuaichen/aero-ios/pkg/ios"
)

func main() {
	ctx := context.Background()
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: true})

	devices, _ := mgr.DiscoverDevices(ctx)
	fmt.Println("在线 iOS 设备数:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## 5 阶 iOS 能力路由矩阵

| 引擎层级 | 适用环境 | 画面 / 音频传输 | 触控与交互 | UI 控件树 | 是否需要签名 WDA |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Engine 0** | Xcode iOS 模拟器 | 纯 Go `simctl` 实时流 | `simctl` / `idb` | 模拟器无障碍树 | **不需要** |
| **Engine 1** | iOS 27+ 真机（CoreDevice） | macOS CoreMediaIO 60fps H.264 + 48kHz 音频 / DVT | 纯 Go CoreDevice `UniversalHID`（HTTP/2 RemoteXPC） | 纯 Go `axAuditDaemon` | **不需要** |
| **Engine 1B** | iOS 13.4–26 + 硬件 HID | macOS CoreMediaIO 60fps H.264 / screenshotr | 开放 NDJSON 蓝牙/USB HID 桥（`ESP32-S3`） | `axAuditDaemon` / WDA | **不需要** |
| **Engine 2** | iOS 15–26 + ATIA v2 | CoreMediaIO 60fps H.264 或 ATIA VideoToolbox | `usbmuxd` 亚毫秒二进制触控 | ATIA / WDA | 需签名 Runner |
| **Engine 3** | iOS 15–26 + 托管 WDA | CoreMediaIO 60fps H.264 + 48kHz 音频（或 WDA MJPEG） | 加固 W3C Actions（边界防滑出修复） | WDA（`/wda/accessibleSource` 防 OOM） | 需签名 WDA |
| **Engine 4** | macOS 任意 USB iPhone | CoreMediaIO 60fps H.264 + 48kHz 音频实时镜像 | 只看镜像兜底 | 零 WDA 截屏 / 日志 / 装包 | **不需要** |

---

## 内置 MCP 工具清单（23 个）

| 分类 | 工具名 |
| :--- | :--- |
| **发现与体检（3）** | `list_devices`、`doctor`、`get_device_status` |
| **屏幕与控件树（2）** | `dump_ui_hierarchy`（`#E1..#En` + `snapshotId`）、`capture_screenshot` |
| **交互操作（5）** | `tap`（支持 `#E1` + `expectedSnapshotId` 防误触或坐标）、`long_press`、`swipe`、`input_text`、`press_key` |
| **应用管理（5）** | `list_apps`、`install_app`、`launch_app`、`terminate_app`、`uninstall_app` |
| **崩溃、日志、文件与 WDA（6）** | `read_device_logs`、`list_crashes`、`read_crash`、`list_files`、`pull_file`、`launch_wda` |
| **WebKit / H5 检视（2）** | `list_webviews`、`eval_webview_js` |

> **¥20 硬件实现任意 iOS 13.4–27+ 免签名零越狱物理触控**：参见开源固件 [`firmware/esp32-s3-hid/`](./firmware/esp32-s3-hid/)（实现 `aerotest-hid/1` NDJSON 协议），与 `aero-ios` CoreMediaIO 60fps 投屏配合即可免 WDA 完整远控。

---

## 整体架构

![aero-ios 整体架构：8.3 MB 纯 Go 单文件服务人类、CI 与 AI Agent](./docs/assets/03-architecture.jpg)

```text
aero-ios/
├── cmd/aero-ios/         # 统一单文件入口（CLI + 远控服务 + 无头 MCP）
├── pkg/protocol/         # 12 字节大端二进制媒体/控制帧协议
├── pkg/ios/              # 纯 Go iOS 15–27+ 与模拟器 SDK（usbmuxd/RSD/DTX/axAudit/CoreDevice/CMIO/WDA/HID）
├── pkg/streampool/       # 多标签 60fps H.264 + 48kHz 音频流池（GOP 缓存 + 单观看者有界背压）
├── pkg/mcp/              # 内置 23 工具 iOS MCP Server（stdio + 智能代理 + Streamable HTTP）与 IDE 一键安装
├── pkg/server/           # REST API、多标签 WebSocket 流接口与内嵌 WebCodecs 远控台
└── tools/ios-cmio-stream # macOS 通用 CoreMediaIO 60fps VideoToolbox H.264 + 48kHz PCM 采集助手（Swift）
```

---

## Aero 开源移动底层驱动矩阵

| 项目 | 目标平台 | 核心能力 |
| :--- | :--- | :--- |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ 与模拟器** | 纯 Go `usbmuxd` + CoreMediaIO 60fps/48kHz 音视频流池 + RSD/DTX + WDA + WebKit + 23 工具 MCP |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | 纯 Go `hdc` + `uitest` 长连接 RPC + ArkWeb CDP + 折叠屏自适应 + 23 工具 MCP |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | 纯 Go ADB Smart Socket + 60fps Scrcpy + 零装包常驻 `aero-u2.dex` + IME + WebView CDP + 24 工具 MCP |

---

## 开源协议与商业双授权

`aero-ios` 采用 **GNU Affero General Public License v3.0（[AGPL-3.0](./LICENSE)）** 协议开源：

- 个人使用、学习研究、开源项目及企业内部开发/测试使用完全免费开放；
- 如需在闭源商业 SaaS、公有云真机房或商业闭源产品中集成而免除 AGPLv3 开源义务，欢迎联系作者获取商业授权。

---

## 由 AeroTest 团队开源与维护

`aero-ios` 剥离并开源自 **[AeroTest](https://github.com/yingshuaichen/aerotest)**（[中文官方文档](https://yingshuaichen.github.io/aerotest/zh/)）。

如果你需要覆盖 **Android + iOS + HarmonyOS NEXT（鸿蒙）** 三端的一体化 AI 真机测试与诊断工作台（含 AI 三联总控台、验证码/密码页 4 态互斥人工接管、自然录制与页面多模元素库、纯 Go 图像兜底、零 Root 性能示波器 + USB 零配抓包 + 自然语言接口 Mock、多机并发回归与团队局域网协作），欢迎体验 **[AeroTest](https://github.com/yingshuaichen/aerotest)**。

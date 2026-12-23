<div align="center">

# aero-ios

**纯 Go 零 CGO 的 iOS 15–27+ 控制引擎：60fps H.264 + 48kHz 音频 WebCodecs 多标签远控流池、CLI、Go SDK 与内置 MCP Server**

*零 Node.js · 零 Python · 零 CGO · 100% 纯离线零遥测 · AGPLv3*

[**`English`**](./README.md) | **`简体中文`**

</div>

---

## 为什么做 `aero-ios`？

无论是日常 iOS 开发调试、CI 自动化，还是让 AI 编程助手操控真机，以往往往要同时折腾 Python 工具链、Node.js 包装层、手工隧道转发和慢吞吞的 HTTP 轮询截屏。

**`aero-ios`** 把完整的纯 Go iOS 底层能力打包进一个单文件二进制，同时面向 **人类开发者、CI 流水线、Go 项目以及 AI Agent**：

- **60fps H.264 + 48kHz 音频 WebCodecs 实时远控与多标签流池（`aero-ios up`）**
  - 配套 macOS 通用 CoreMediaIO 采集助手（`tools/ios-cmio-stream`，100% 苹果公开框架），**无需安装/签名 WDA** 即可输出 **60fps VideoToolbox 硬件 H.264 + 48kHz 立体声 PCM 音频**。
  - **多标签无感流池（`pkg/streampool`）**：同一台 iPhone 同时在多个浏览器标签页打开观看时，底层只维护**一条**硬件视频流；自动缓存 `ScreenMeta` + SPS/PPS + 最新 GOP + `AudioConfig`，新开标签秒出画面不黑屏、刷新页面不触发 USB Config 4↔5 重枚举；每个观看者独立有界背压队列，慢标签自动丢过期 P 帧同时严保关键配置帧顺序。
  - 内置经过真机加固的边界防滑出触控映射（window 级拖拽监听、`pointercancel` 转 `Up`、逻辑边界钳位）与 MJPEG 自动降级。
- **全代际 iOS 15–27+ 真机与 Xcode 模拟器引擎（`pkg/ios`）**
  - **iOS 27+ 零 WDA 原生控制**：纯 Go HTTP/2 RemoteXPC 隧道（`rsd_tunnel`）、CoreDevice `UniversalHIDClient` 与 `axAuditDaemon`（`dtx` + 二进制 plist）。
  - **iOS 17–26 自适应路由**：零 WDA CoreMediaIO 投屏与截屏、托管 WDA 启动器（`xcrun devicectl` / `xcodebuild`）、ATIA v2 原生 Agent 支持及开放 NDJSON 硬件 HID 桥（如 ESP32-S3）。
  - **Xcode 模拟器**：纯 Go `simctl` 实时流、装包、截屏与交互控制。
  - **真机实战加固**：2GB 老机 SpringBoard 防 Jetsam OOM 路由（`/wda/accessibleSource`）、边界防滑出修复、`lockdownd` AFC EscrowBag EOF 修复。
- **CLI + Go SDK + 原生 MCP Server 三合一（`aero-ios mcp`）**
  - 全量支持 `--json` 的命令行工具（`devices`、`doctor`、`screenshot`、`ui-tree`、`tap`、`swipe`、`input`、`app`、`logs`、`file`、`wda`）。
  - **`#E1..#En` 极简编号 + `snapshotId` 防弹窗误触护栏**：AI 报编号即可精准点击，操作前自动核对页面快照，突发弹窗立刻拦截返回 `STALE_SNAPSHOT`。
  - 可直接外部 `import` 的纯 Go SDK（`pkg/ios`、`pkg/streampool`、`pkg/mcp`）。

---

## 快速上手

### 1. 编译单文件二进制

```bash
git clone https://github.com/yingshuaichen/aero-ios.git
cd aero-ios

# 编译零 CGO 纯 Go 单文件
make build

# （macOS 推荐）编译 arm64 + x86_64 通用 CoreMediaIO 60fps H.264 + 48kHz 音频采集助手
./scripts/build-cmio-universal.sh --install
```

### 2. 启动 60fps 多标签远控台 &amp; HTTP MCP

```bash
./bin/aero-ios up
# 自动打开 http://127.0.0.1:8787
#   - 60fps WebCodecs GPU H.264 + 48kHz WebAudio 实时远控
#   - 点击顶栏「New Tab (Pool)」即可多标签共享同一条硬件流
#   - 右侧内置 #E1 实时控件树与高亮点击
#   - 同时在 http://127.0.0.1:8787/api/v1/mcp 暴露 Streamable HTTP MCP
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
./bin/aero-ios file ls /                      # 浏览 AFC 媒体文件
```

### 4. 一行接入 AI 编程工具（Codex / Claude Code / Antigravity）

`aero-ios mcp` 支持无头 `stdio` 直接操控真机与模拟器，无需预先启动后台服务：

```bash
./bin/aero-ios mcp install --client codex
./bin/aero-ios mcp install --client claude-code
./bin/aero-ios mcp install --client antigravity
```

---

## 开源协议与商业双授权

`aero-ios` 采用 **GNU Affero General Public License v3.0（[AGPL-3.0](./LICENSE)）** 协议开源：

- 个人使用、学习研究、开源项目及企业内部开发/测试使用完全免费开放；
- 如需在闭源商业 SaaS、公有云真机房或商业闭源产品中集成而免除 AGPLv3 开源义务，欢迎联系作者获取商业授权。

---

## 由 AeroTest 团队开源与维护

`aero-ios` 剥离并开源自 **[AeroTest](https://github.com/yingshuaichen/aerotest)**（[中文官方文档](https://yingshuaichen.github.io/aerotest/zh/)）。

如果你需要覆盖 **Android + iOS + HarmonyOS NEXT（鸿蒙）** 三端的一体化 AI 真机测试与诊断工作台（含 AI 三联总控台、验证码/密码页 4 态互斥人工接管、自然录制与页面多模元素库、纯 Go 图像兜底、零 Root 性能示波器 + USB 零配抓包 + 自然语言接口 Mock、多机并发回归与团队局域网协作），欢迎体验 **[AeroTest](https://github.com/yingshuaichen/aerotest)**。

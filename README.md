<div align="center">

# aero-ios

**Pure-Go iOS 15–27+ Control Engine: 60fps H.264 + 48kHz Audio WebCodecs Multi-Tab Remote Pool, CLI, Go SDK &amp; Built-in MCP Server**

*One 8.3 MB zero-CGO binary · Zero Node.js · Zero Python · 100% Offline &amp; Zero Telemetry · AGPLv3*

[![Go](https://img.shields.io/badge/Go-1.24%2B%20Zero--CGO-00ADD8?logo=go&logoColor=white)](#quick-start)
[![Platforms](https://img.shields.io/badge/iOS-15--27%2B%20%26%20Simulators-18181b?logo=apple&logoColor=white)](#5-tier-ios-capability-matrix)
[![Streaming](https://img.shields.io/badge/Stream-60fps%20H.264%20%2B%2048kHz%20Audio-2563eb)](#60fps-h264--48khz-audio-multi-tab-web-remote)
[![MCP & CLI](https://img.shields.io/badge/AI%20%26%20CLI-23%20MCP%20Tools%20%2B%20SDK-16a34a)](#2-connect-ai-coding-agents-codex--claude-code--antigravity)
[![License](https://img.shields.io/badge/License-AGPL--3.0-6366f1)](./LICENSE)

**`English`** | [**`简体中文`**](./README.zh-CN.md)

</div>

![aero-ios MCP — AI Coding Agents Controlling Real iPhones](./docs/assets/01-ai-mcp-showcase.jpg)

---

## Why `aero-ios`?

Driving physical iOS devices and Xcode Simulators for development, CI, and AI coding agents shouldn't require juggling Python toolchains, Node.js wrappers, manual port tunnels, and slow HTTP screenshot polling.

**`aero-ios`** packs a complete, zero-CGO pure-Go iOS engine into one **8.3 MB** portable binary serving **humans, CI pipelines, Go programs, and AI coding agents** alike:

- **AI-Native MCP Server &amp; Compact `#E1` UI Refs (`aero-ios mcp`)**
  - Runs **headless over `stdio`** directly against USB/Wi-Fi iPhones and booted Xcode Simulators (no background daemon required), or over Streamable HTTP (`/api/v1/mcp`).
  - Assigns compact interactive refs (`#E1`, `#E2`, ...) and a deterministic `snapshotId` on every hierarchy dump — AI agents tap accurately without burning vision tokens on full screenshots every step, and `expectedSnapshotId` immediately intercepts mis-clicks (`STALE_SNAPSHOT`) whenever an unexpected OS permission dialog or popup interrupts the screen.
- **60fps H.264 + 48kHz Audio WebCodecs Remote &amp; Multi-Tab Stream Pool (`aero-ios up`)**
  - Built-in macOS CoreMediaIO universal helper (`tools/ios-cmio-stream`, 100% public Apple frameworks) delivers **60fps hardware VideoToolbox H.264 + 48kHz stereo PCM audio** with **zero WDA and zero code signing required**.
  - **Multi-tab hardware stream pool (`pkg/streampool`)**: open N browser tabs watching the same iPhone simultaneously — `aero-ios` shares **one** underlying USB capture stream, caches `ScreenMeta` + H.264 SPS/PPS + active GOP + `AudioConfig` so newly opened tabs render immediately without black screens or USB Config 4↔5 re-enumeration, and applies per-viewer backpressure that drops stale P-frames while preserving config frames in strict FIFO order.
  - Hardened browser touch mapping (window-level drag listeners, `pointercancel` promotion, logical point clamping) + automatic MJPEG Canvas fallback.
- **Full-Generation iOS 15–27+ &amp; Simulator Engine (`pkg/ios`)**
  - **iOS 27+ Zero-WDA CoreDevice**: Pure-Go HTTP/2 RemoteXPC (`rsd_tunnel`), `UniversalHIDClient`, and `axAuditDaemon` (`dtx` + binary plist).
  - **iOS 17–26 Adaptive Stack**: Zero-WDA CoreMediaIO screen/audio mirror, managed WDA launcher (`xcrun devicectl` / `xcodebuild`), ATIA v2 native agent support, and open NDJSON hardware HID bridge (`ESP32-S3` BLE/USB).
  - **Battle-Tested Hardening**: 2GB RAM SpringBoard Jetsam OOM protection (`/wda/accessibleSource`), boundary-overshoot swipe hardening, and `lockdownd` AFC EscrowBag EOF fixes for `.ipa` install &amp; file transfer.

---

## 60fps H.264 + 48kHz Audio Multi-Tab Web Remote

Launch the embedded WebCodecs studio with a single command — open multiple tabs side-by-side (`New Tab (Pool)`) to verify shared single-stream fan-out with zero black screen on late joins:

```bash
./bin/aero-ios up
# Opens http://127.0.0.1:8787
#   - WebCodecs GPU H.264 + 48kHz WebAudio 2ch remote control
#   - Multi-Tab Stream Pool (N browser tabs -> 1 shared USB stream)
#   - Built-in #E1 UI tree inspector with hover highlight & 1-click tap
#   - Streamable HTTP MCP endpoint at http://127.0.0.1:8787/api/v1/mcp
```

![aero-ios 60fps WebCodecs + 48kHz Audio Multi-Tab Stream Pool Remote UI](./docs/assets/02-webcodecs-multitab-remote.jpg)

---

## Quick Start

### 1. Install via `npx` / Homebrew / Scoop / One-Line Script / Go

```bash
# Option A: Zero-install via npx (macOS bundles 60fps CoreMediaIO helper automatically!)
npx -y aero-ios up
# China mirror: npx --registry=https://registry.npmmirror.com -y aero-ios up

# Option B: Homebrew (macOS & Linux)
brew install yingshuaichen/tap/aero-ios

# Option C: Scoop (Windows)
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-ios

# Option D: One-line script (macOS / Linux, SHA-256 verified + auto China mirror fallback)
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.sh | sh

# Option E: Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-ios/main/scripts/install.ps1 | iex

# Option F: Go install (requires Go 1.24+)
go install github.com/yingshuaichen/aero-ios/cmd/aero-ios@latest
```

Or build from source:

```bash
git clone https://github.com/yingshuaichen/aero-ios.git
cd aero-ios

# Build single zero-CGO Go binary (~8.4 MB)
make build

# (macOS recommended) Build universal arm64 + x86_64 CoreMediaIO 60fps H.264 + 48kHz audio helper
./scripts/build-cmio-universal.sh --install
```

### 2. Connect AI Coding Agents (Global &amp; Domestic MCP Clients)

`aero-ios mcp` automatically attaches to a running `aero-ios up` instance (sharing the live USB/CoreMediaIO stream pool so you watch AI live at 60fps with zero USB contention), or runs headless directly when no web server is active:

```bash
# Auto-backup existing config and register aero-ios MCP (add --npx for portable zero-install config)
# Supported clients: cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#                    windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
npx -y aero-ios mcp install --client cursor --npx
npx -y aero-ios mcp install --client claude-code --npx
npx -y aero-ios mcp install --client trae-cn --npx
npx -y aero-ios mcp install --client antigravity --npx
npx -y aero-ios mcp install --client windsurf --npx

# Install the official SKILL.md (codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir)
npx -y aero-ios skill install --target agents
```

Or paste the zero-install MCP JSON directly into any MCP host (Cursor, Claude Desktop, Trae, Windsurf, Cline, Cherry Studio, etc.):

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

### 3. Everyday CLI &amp; CI Commands

```bash
# Diagnose usbmuxd, CoreMediaIO helper, xcrun & online devices
./bin/aero-ios doctor

# List attached physical iPhones & booted Xcode Simulators
./bin/aero-ios devices --json

# Zero-WDA screenshot (CoreMediaIO -> screenshotr -> DTX -> WDA -> Simulator)
./bin/aero-ios screenshot --out screen.png

# Compact #E1 UI tree with snapshotId anti-popup guard
./bin/aero-ios ui-tree --json
./bin/aero-ios tap --snapshot snap_xxxxxxxx #E1

# App lifecycle, syslog, .ips crash reports, AFC files & WebKit H5
./bin/aero-ios app install ./Demo.ipa
./bin/aero-ios app launch com.example.demo
./bin/aero-ios logs --lines 100
./bin/aero-ios crashes list
./bin/aero-ios crashes read MyApp-2026-12-23.ips
./bin/aero-ios file ls /
./bin/aero-ios file pull /DCIM/100APPLE/IMG_0001.JPG ./out.jpg
./bin/aero-ios webview list
./bin/aero-ios webview eval page-1 "document.title"
```

### 4. Use as a Pure-Go SDK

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
	fmt.Println("Online iOS devices:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## 5-Tier iOS Capability Matrix

| Tier | Target Environment | Screen / Audio Transport | Touch &amp; Control | UI Hierarchy | Requires WDA Signing? |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Engine 0** | Xcode iOS Simulators | Pure-Go `simctl` live stream | `simctl` / `idb` | Simulator / Accessibility | **No** |
| **Engine 1** | iOS 27+ (USB / CoreDevice) | macOS CoreMediaIO 60fps H.264 + 48kHz Audio / DVT | Pure-Go CoreDevice `UniversalHID` (HTTP/2 RemoteXPC) | Pure-Go `axAuditDaemon` | **No** |
| **Engine 1B** | iOS 13.4–26 + Hardware HID | macOS CoreMediaIO 60fps H.264 / screenshotr | Open NDJSON BLE/USB HID Bridge (`ESP32-S3`) | `axAuditDaemon` / WDA | **No** |
| **Engine 2** | iOS 15–26 + ATIA v2 | CoreMediaIO 60fps H.264 or ATIA VideoToolbox | Sub-ms ATIA binary touch over `usbmuxd` | ATIA / WDA | Signed runner |
| **Engine 3** | iOS 15–26 + Managed WDA | CoreMediaIO 60fps H.264 + 48kHz Audio (or WDA MJPEG) | Hardened W3C Actions (boundary-safe swipe) | WDA (`/wda/accessibleSource` OOM safe) | Signed WDA |
| **Engine 4** | Any USB iPhone on macOS | CoreMediaIO 60fps H.264 + 48kHz Audio live mirror | Read-only live mirror fallback | Zero-WDA `screenshot` / `logs` / `app` | **No** |

---

## Built-In MCP Tools (23 Tools)

| Category | Tools |
| :--- | :--- |
| **Discovery &amp; Health (3)** | `list_devices`, `doctor`, `get_device_status` |
| **Observation (2)** | `dump_ui_hierarchy` (`#E1..#En` + `snapshotId`), `capture_screenshot` |
| **Interaction (5)** | `tap` (by `#E1` ref + `expectedSnapshotId` guard or `x, y`), `long_press`, `swipe`, `input_text`, `press_key` |
| **App Lifecycle (5)** | `list_apps`, `install_app`, `launch_app`, `terminate_app`, `uninstall_app` |
| **Diagnostics &amp; Files (6)** | `read_device_logs`, `list_crashes`, `read_crash`, `list_files`, `pull_file`, `launch_wda` |
| **WebKit / H5 Inspection (2)** | `list_webviews`, `eval_webview_js` |

> **Zero-Signing Hardware Touch on Any iOS 13.4–27+ Device**: See [`firmware/esp32-s3-hid/`](./firmware/esp32-s3-hid/) for our open-source \$3 ESP32-S3 USB-HID firmware (`aerotest-hid/1` NDJSON protocol) that pairs with `aero-ios` for zero-WDA, zero-jailbreak physical control.

---

## Architecture Overview

![aero-ios Architecture — One 8.3 MB Pure-Go Binary for Humans, CI & AI Agents](./docs/assets/03-architecture.jpg)

```text
aero-ios/
├── cmd/aero-ios/         # Unified CLI + Web Remote Server + Headless MCP binary
├── pkg/protocol/         # 12-byte big-endian binary media/control frame wire protocol
├── pkg/ios/              # Pure-Go iOS 15–27+ & Simulator SDK (usbmuxd/RSD/DTX/axAudit/CoreDevice/CMIO/WDA/HID)
├── pkg/streampool/       # Multi-tab 60fps H.264 + 48kHz audio fan-out pool (GOP cache + per-viewer backpressure)
├── pkg/mcp/              # Built-in 23-tool iOS MCP Server (stdio + smart proxy + Streamable HTTP) & IDE installer
├── pkg/server/           # REST API, WebSocket multi-tab stream endpoint & embedded WebCodecs Remote Studio
└── tools/ios-cmio-stream # macOS Universal CoreMediaIO 60fps VideoToolbox H.264 + 48kHz PCM helper (Swift)
```

---

## Aero Open-Source Mobile Engine Family

| Project | Target OS | Highlights |
| :--- | :--- | :--- |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ &amp; Simulators** | Pure-Go `usbmuxd` + CoreMediaIO 60fps H.264/48kHz audio + RSD/DTX + WDA + WebKit + 23-tool MCP |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | Pure-Go `hdc` + `uitest` daemon RPC + ArkWeb CDP + foldable adaptation + 23-tool MCP |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | Pure-Go ADB Smart Socket + 60fps Scrcpy + zero-install `aero-u2.dex` + IME + WebView CDP + 24-tool MCP |

---

## License &amp; Commercial Dual Licensing

`aero-ios` is open-source software licensed under the **GNU Affero General Public License v3.0 ([AGPL-3.0](./LICENSE))**.

- **Free &amp; open** for personal use, research, open-source projects, and internal QA/development.
- If you wish to embed `aero-ios` inside a closed-source commercial SaaS, cloud device farm, or proprietary product without AGPLv3 obligations, please contact the author for a commercial license.

---

## Maintained by AeroTest

`aero-ios` is extracted from and maintained by **[AeroTest](https://github.com/yingshuaichen/aerotest)** ([Official Docs](https://yingshuaichen.github.io/aerotest/)).

If your team needs a full **all-in-one real-device testing &amp; diagnostics workbench** covering **Android + iOS + HarmonyOS NEXT** with AI multi-pane orchestration, 4-state human takeover on CAPTCHAs/secure screens, zero-code recording, multi-modal element libraries, zero-root performance/HTTP capture &amp; natural-language API mocking, and multi-device CI regression suites, check out **[AeroTest](https://github.com/yingshuaichen/aerotest)**.

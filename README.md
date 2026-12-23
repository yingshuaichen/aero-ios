<div align="center">

# aero-ios

**Pure-Go iOS 15–27+ Control Engine: 60fps H.264 + 48kHz Audio WebCodecs Remote Pool, CLI, Go SDK &amp; Built-in MCP Server**

*Zero Node.js · Zero Python · Zero CGO · 100% Offline &amp; Zero Telemetry · AGPLv3*

**`English`** | [**`简体中文`**](./README.zh-CN.md)

</div>

---

## Why `aero-ios`?

Driving physical iOS devices and Xcode Simulators for development, CI, and AI agents shouldn't require juggling Python toolchains, Node.js wrappers, manual tunnels, and slow HTTP screenshot polling.

**`aero-ios`** packs a complete, zero-CGO pure-Go iOS engine into one portable binary serving **humans, CI pipelines, Go programs, and AI coding agents** alike:

- **60fps H.264 + 48kHz Audio WebCodecs Remote &amp; Multi-Tab Stream Pool (`aero-ios up`)**
  - Built-in macOS CoreMediaIO universal helper (`tools/ios-cmio-stream`, public Apple frameworks only) streams **60fps hardware VideoToolbox H.264 + 48kHz stereo PCM audio** with **zero WDA and zero signing required**.
  - **Multi-tab hardware stream pool (`pkg/streampool`)**: open N browser tabs watching the same iPhone simultaneously — `aero-ios` shares **one** underlying USB capture stream, caches `ScreenMeta` + H.264 SPS/PPS + active GOP + `AudioConfig` so every new tab renders immediately without black screens or USB Config 4↔5 re-enumeration, and applies per-viewer backpressure that drops stale P-frames while preserving config frames in strict FIFO order.
  - Hardened browser touch mapping (window-level drag listeners, `pointercancel` promotion, logical point clamping) + automatic MJPEG Canvas fallback.
- **Full-Generation iOS 15–27+ &amp; Simulator Engine (`pkg/ios`)**
  - **iOS 27+ Zero-WDA CoreDevice**: Pure-Go HTTP/2 RemoteXPC (`rsd_tunnel`), `UniversalHIDClient`, and `axAuditDaemon` (`dtx` + binary plist).
  - **iOS 17–26 Adaptive Stack**: Zero-WDA CoreMediaIO screen/audio mirror, managed WDA launcher (`xcrun devicectl` / `xcodebuild`), ATIA v2 native agent support, and open NDJSON hardware HID bridge (`ESP32-S3` BLE/USB).
  - **Xcode Simulators**: Pure-Go `simctl` streaming, app management, screenshots, and interaction.
  - **Battle-Tested Hardening**: 2GB RAM SpringBoard Jetsam OOM protection (`/wda/accessibleSource`), boundary-overshoot swipe hardening, and `lockdownd` AFC EscrowBag fixes for `.ipa` install &amp; file transfer.
- **Built-In CLI, Go SDK &amp; Native MCP Server (`aero-ios mcp`)**
  - Structured `--json` CLI for humans and CI (`devices`, `doctor`, `screenshot`, `ui-tree`, `tap`, `swipe`, `input`, `app`, `logs`, `file`, `wda`).
  - **Compact `#E1..#En` UI refs + `snapshotId` stale-page guard**: give AI agents (`Codex`, `Claude Code`, `Antigravity`, etc.) fast semantic taps without burning vision tokens on full screenshots every step, blocking mis-clicks whenever an unexpected popup interrupts the screen.
  - Importable zero-CGO Go SDK (`github.com/yingshuaichen/aero-ios/pkg/ios`, `pkg/streampool`, `pkg/mcp`).

---

## Quick Start

### 1. Build from Source

```bash
git clone https://github.com/yingshuaichen/aero-ios.git
cd aero-ios

# Build single zero-CGO Go binary
make build

# (macOS optional, recommended) Build universal arm64 + x86_64 CoreMediaIO 60fps H.264 + 48kHz audio helper
./scripts/build-cmio-universal.sh --install
```

### 2. Launch 60fps Multi-Tab Web Remote &amp; HTTP MCP

```bash
./bin/aero-ios up
# Opens http://127.0.0.1:8787
#   - 60fps WebCodecs GPU H.264 + 48kHz WebAudio remote control
#   - Open multiple browser tabs to test shared multi-tab stream pooling
#   - Built-in #E1 UI tree inspector & click highlighter
#   - Streamable HTTP MCP endpoint at http://127.0.0.1:8787/api/v1/mcp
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

# App lifecycle, syslog & AFC media files
./bin/aero-ios app install ./Demo.ipa
./bin/aero-ios app launch com.example.demo
./bin/aero-ios logs --lines 100
./bin/aero-ios file ls /
```

### 4. Connect AI Coding Agents (`Codex` / `Claude Code` / `Antigravity`)

`aero-ios mcp` runs headless over `stdio` directly against connected iOS devices — no background daemon required:

```bash
# Auto-backup and write MCP configuration
./bin/aero-ios mcp install --client codex
./bin/aero-ios mcp install --client claude-code
./bin/aero-ios mcp install --client antigravity
```

Or paste manually into your MCP config:

```json
{
  "mcpServers": {
    "aero-ios": {
      "command": "/path/to/aero-ios",
      "args": ["mcp"]
    }
  }
}
```

### 5. Use as a Pure-Go SDK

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

## Architecture Overview

```text
aero-ios/
├── cmd/aero-ios/         # Unified CLI + Web Remote Server + Headless MCP binary
├── pkg/protocol/         # 12-byte big-endian binary media/control frame wire protocol
├── pkg/ios/              # Pure-Go iOS 15–27+ & Simulator SDK (usbmuxd/RSD/DTX/axAudit/CoreDevice/CMIO/WDA/HID)
├── pkg/streampool/       # Multi-tab 60fps H.264 + 48kHz audio fan-out pool (GOP cache + per-viewer backpressure)
├── pkg/mcp/              # Built-in 18-tool iOS MCP Server (stdio + Streamable HTTP) & IDE config installer
├── pkg/server/           # REST API, WebSocket multi-tab stream endpoint & embedded WebCodecs Remote Studio
└── tools/ios-cmio-stream # macOS Universal CoreMediaIO 60fps VideoToolbox H.264 + 48kHz PCM helper (Swift)
```

---

## License &amp; Commercial Dual Licensing

`aero-ios` is open-source software licensed under the **GNU Affero General Public License v3.0 ([AGPL-3.0](./LICENSE))**.

- **Free &amp; open** for personal use, research, open-source projects, and internal QA/development.
- If you wish to embed `aero-ios` inside a closed-source commercial SaaS, cloud device farm, or proprietary product without AGPLv3 obligations, please contact the author for a commercial license.

---

## Maintained by AeroTest

`aero-ios` is extracted from and maintained by the **[AeroTest](https://github.com/yingshuaichen/aerotest)** project ([Docs](https://yingshuaichen.github.io/aerotest/)).

If your team needs a full **all-in-one real-device testing &amp; diagnostics workbench** covering **Android + iOS + HarmonyOS NEXT** with AI multi-pane orchestration, 4-state human takeover on CAPTCHAs/secure screens, zero-code recording, multi-modal element libraries, zero-root performance/HTTP capture &amp; natural-language API mocking, and multi-device CI regression suites, check out **[AeroTest](https://github.com/yingshuaichen/aerotest)**.

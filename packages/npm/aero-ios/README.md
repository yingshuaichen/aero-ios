# aero-ios

Pure-Go iOS 15-27+ & Xcode Simulator control engine: 60fps H.264 + 48kHz audio multi-tab WebCodecs remote, CLI & 23-tool MCP server

## Zero-Install Quick Start (`npx`)

```bash
# Start embedded multi-tab Web remote + #E1 inspector + Streamable HTTP MCP
npx -y aero-ios up

# Run environment diagnostics
npx -y aero-ios doctor

# Register into your AI coding assistant (Cursor / Claude Code / Codex / Trae / Windsurf / Antigravity / VS Code / Cline / OpenCode)
npx -y aero-ios mcp install --client cursor --npx
```

### China Mirror (`npmmirror`)

```bash
npx --registry=https://registry.npmmirror.com -y aero-ios up
# or install globally
npm install -g aero-ios --registry=https://registry.npmmirror.com
```

### Universal MCP JSON (Zero-Install)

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

## Other Installation Channels

- **Homebrew (macOS / Linux)**: `brew install yingshuaichen/tap/aero-ios`
- **Scoop (Windows)**: `scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket && scoop install aero-ios`
- **Go**: `go install github.com/yingshuaichen/aero-ios/cmd/aero-ios@latest`
- **GitHub & Full Docs**: https://github.com/yingshuaichen/aero-ios

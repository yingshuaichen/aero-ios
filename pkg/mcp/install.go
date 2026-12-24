package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SupportedMCPClients lists all global & domestic AI coding tools supported by `aero-ios mcp install`.
const SupportedMCPClients = "codex | claude-code | claude-desktop | antigravity | cursor | trae | trae-cn | windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio | print"

// InstallOptions controls `aero-ios mcp install`.
type InstallOptions struct {
	Client     string
	BinaryPath string
	ConfigPath string
	Name       string
	HomeDir    string
	DryRun     bool
	UseNPX     bool
}

// InstallResult reports the target config file written or previewed.
type InstallResult struct {
	Client     string         `json:"client"`
	TargetPath string         `json:"targetPath,omitempty"`
	BackupPath string         `json:"backupPath,omitempty"`
	DryRun     bool           `json:"dryRun"`
	Entry      map[string]any `json:"entry"`
	ConfigKey  string         `json:"configKey,omitempty"`
}

// InstallClientConfig registers `aero-ios mcp` into a supported AI coding tool's MCP config file
// (backing up any existing file before atomic write).
func InstallClientConfig(opts InstallOptions) (InstallResult, error) {
	client := strings.ToLower(strings.TrimSpace(opts.Client))
	if client == "" {
		client = "print"
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "aero-ios"
	}

	var entry map[string]any
	configKey := "mcpServers"

	if opts.UseNPX {
		switch client {
		case "opencode":
			configKey = "mcp"
			entry = map[string]any{
				"type":    "local",
				"command": []string{"npx", "-y", "aero-ios", "mcp"},
				"enabled": true,
			}
		case "vscode":
			configKey = "servers"
			entry = map[string]any{
				"type":    "stdio",
				"command": "npx",
				"args":    []string{"-y", "aero-ios", "mcp"},
			}
		default:
			entry = map[string]any{
				"command": "npx",
				"args":    []string{"-y", "aero-ios", "mcp"},
			}
		}
	} else {
		bin := strings.TrimSpace(opts.BinaryPath)
		if bin == "" {
			if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
				if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
					bin = resolved
				} else {
					bin = exe
				}
			} else {
				bin = "aero-ios"
			}
		}
		switch client {
		case "opencode":
			configKey = "mcp"
			entry = map[string]any{
				"type":    "local",
				"command": []string{bin, "mcp"},
				"enabled": true,
			}
		case "vscode":
			configKey = "servers"
			entry = map[string]any{
				"type":    "stdio",
				"command": bin,
				"args":    []string{"mcp"},
			}
		default:
			entry = map[string]any{
				"command": bin,
				"args":    []string{"mcp"},
			}
		}
	}

	if (client == "print" || client == "cherry-studio") && strings.TrimSpace(opts.ConfigPath) == "" {
		return InstallResult{Client: client, DryRun: true, Entry: entry, ConfigKey: configKey}, nil
	}

	targetPath, err := resolveClientConfigPath(client, opts.ConfigPath, opts.HomeDir)
	if err != nil {
		return InstallResult{}, err
	}

	root := map[string]any{}
	var existingBytes []byte
	if raw, rErr := os.ReadFile(targetPath); rErr == nil && len(strings.TrimSpace(string(raw))) > 0 {
		existingBytes = raw
		if err := json.Unmarshal(raw, &root); err != nil {
			return InstallResult{}, fmt.Errorf("parse existing MCP config %s: %w", targetPath, err)
		}
	}

	servers, _ := root[configKey].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers[name] = entry
	root[configKey] = servers

	res := InstallResult{
		Client:     client,
		TargetPath: targetPath,
		DryRun:     opts.DryRun,
		Entry:      entry,
		ConfigKey:  configKey,
	}
	if opts.DryRun {
		return res, nil
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return InstallResult{}, err
	}
	if len(existingBytes) > 0 {
		backupPath := targetPath + ".bak"
		if err := os.WriteFile(backupPath, existingBytes, 0o600); err == nil {
			res.BackupPath = backupPath
		}
	}
	pretty, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return InstallResult{}, err
	}
	pretty = append(pretty, '\n')
	tmpFile, err := os.CreateTemp(filepath.Dir(targetPath), ".aero-mcp-*.tmp")
	if err != nil {
		return InstallResult{}, err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(pretty); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return InstallResult{}, err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return InstallResult{}, err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return InstallResult{}, err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return InstallResult{}, err
	}
	return res, nil
}

func appSupportDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support")
	}
	if runtime.GOOS == "windows" {
		if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
			return cfgDir
		}
		return filepath.Join(home, "AppData", "Roaming")
	}
	return filepath.Join(home, ".config")
}

func resolveClientConfigPath(client, override, homeOverride string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override), nil
	}
	home := strings.TrimSpace(homeOverride)
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("cannot resolve home directory; pass --config <path>")
		}
	}
	appDir := appSupportDir(home)
	switch client {
	case "codex":
		return filepath.Join(home, ".codex", "mcp.json"), nil
	case "claude-code", "claude":
		return filepath.Join(home, ".claude.json"), nil
	case "claude-desktop":
		return filepath.Join(appDir, "Claude", "claude_desktop_config.json"), nil
	case "antigravity":
		return filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), nil
	case "cursor":
		return filepath.Join(home, ".cursor", "mcp.json"), nil
	case "trae":
		return filepath.Join(home, ".trae", "mcp.json"), nil
	case "trae-cn":
		return filepath.Join(appDir, "Trae CN", "User", "mcp.json"), nil
	case "windsurf":
		return filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), nil
	case "vscode":
		return filepath.Join(appDir, "Code", "User", "mcp.json"), nil
	case "cline":
		return filepath.Join(appDir, "Code", "User", "globalStorage", "saoudrizwan.claude-dev", "settings", "cline_mcp_settings.json"), nil
	case "roo-code":
		return filepath.Join(appDir, "Code", "User", "globalStorage", "rooveterinaryinc.roo-cline", "settings", "mcp_settings.json"), nil
	case "kiro":
		return filepath.Join(home, ".kiro", "settings", "mcp.json"), nil
	case "gemini-cli":
		return filepath.Join(home, ".gemini", "settings.json"), nil
	case "qwen-code":
		return filepath.Join(home, ".qwen", "settings.json"), nil
	case "opencode":
		return filepath.Join(home, ".config", "opencode", "opencode.json"), nil
	default:
		return "", fmt.Errorf("unsupported --client %q (expected %s)", client, SupportedMCPClients)
	}
}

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

// InstallOptions controls `aero-ios mcp install`.
type InstallOptions struct {
	Client     string // codex | claude-code | claude-desktop | antigravity | cursor | trae | print
	BinaryPath string
	ConfigPath string
	Name       string
	HomeDir    string
	DryRun     bool
}

// InstallResult reports the target config file written or previewed.
type InstallResult struct {
	Client     string         `json:"client"`
	TargetPath string         `json:"targetPath,omitempty"`
	BackupPath string         `json:"backupPath,omitempty"`
	DryRun     bool           `json:"dryRun"`
	Entry      map[string]any `json:"entry"`
}

// InstallClientConfig registers `aero-ios mcp` into a supported AI coding tool's MCP config file
// (backing up any existing file before writing).
func InstallClientConfig(opts InstallOptions) (InstallResult, error) {
	client := strings.ToLower(strings.TrimSpace(opts.Client))
	if client == "" {
		client = "print"
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "aero-ios"
	}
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

	entry := map[string]any{
		"command": bin,
		"args":    []string{"mcp"},
	}

	if client == "print" && strings.TrimSpace(opts.ConfigPath) == "" {
		return InstallResult{Client: "print", DryRun: true, Entry: entry}, nil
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

	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers[name] = entry
	root["mcpServers"] = servers

	res := InstallResult{
		Client:     client,
		TargetPath: targetPath,
		DryRun:     opts.DryRun,
		Entry:      entry,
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
	if err := os.WriteFile(targetPath, pretty, 0o600); err != nil {
		return InstallResult{}, err
	}
	return res, nil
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
	switch client {
	case "codex":
		return filepath.Join(home, ".codex", "mcp.json"), nil
	case "claude-code":
		return filepath.Join(home, ".claude.json"), nil
	case "claude-desktop":
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json"), nil
		}
		return filepath.Join(home, ".config", "Claude", "claude_desktop_config.json"), nil
	case "antigravity":
		return filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), nil
	case "cursor":
		return filepath.Join(home, ".cursor", "mcp.json"), nil
	case "trae":
		return filepath.Join(home, ".trae", "mcp.json"), nil
	default:
		return "", fmt.Errorf("unsupported --client %q (expected codex, claude-code, claude-desktop, antigravity, cursor, trae, or print)", client)
	}
}

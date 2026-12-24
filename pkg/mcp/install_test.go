package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallClientConfig_AllMainstreamClientsAndNPX(t *testing.T) {
	home := t.TempDir()

	// 1. Standard mcpServers client with --npx
	res, err := InstallClientConfig(InstallOptions{
		Client:  "cursor",
		HomeDir: home,
		UseNPX:  true,
	})
	if err != nil {
		t.Fatalf("cursor install failed: %v", err)
	}
	if res.ConfigKey != "mcpServers" {
		t.Fatalf("expected mcpServers, got %q", res.ConfigKey)
	}
	raw, err := os.ReadFile(res.TargetPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal cursor config: %v", err)
	}
	servers := doc["mcpServers"].(map[string]any)
	entry := servers["aero-ios"].(map[string]any)
	if entry["command"] != "npx" {
		t.Fatalf("expected npx command, got %v", entry["command"])
	}

	// 2. VS Code uses "servers" key with type=stdio
	vsRes, err := InstallClientConfig(InstallOptions{
		Client:     "vscode",
		HomeDir:    home,
		BinaryPath: "/usr/local/bin/aero-ios",
	})
	if err != nil {
		t.Fatalf("vscode install failed: %v", err)
	}
	if vsRes.ConfigKey != "servers" {
		t.Fatalf("expected servers key for vscode, got %q", vsRes.ConfigKey)
	}

	// 3. OpenCode uses "mcp" key with command array
	ocRes, err := InstallClientConfig(InstallOptions{
		Client:  "opencode",
		HomeDir: home,
		UseNPX:  true,
	})
	if err != nil {
		t.Fatalf("opencode install failed: %v", err)
	}
	if ocRes.ConfigKey != "mcp" {
		t.Fatalf("expected mcp key for opencode, got %q", ocRes.ConfigKey)
	}

	// 4. Domestic & global clients dry-run resolve cleanly
	for _, client := range []string{"windsurf", "trae", "trae-cn", "cline", "roo-code", "kiro", "gemini-cli", "qwen-code", "antigravity", "codex", "claude-code", "claude-desktop"} {
		r, err := InstallClientConfig(InstallOptions{
			Client:  client,
			HomeDir: home,
			DryRun:  true,
		})
		if err != nil {
			t.Fatalf("client %s dry-run failed: %v", client, err)
		}
		if r.TargetPath == "" {
			t.Fatalf("client %s expected non-empty TargetPath", client)
		}
	}

	// 5. Cherry Studio returns dry-run printable entry when --config omitted
	csRes, err := InstallClientConfig(InstallOptions{Client: "cherry-studio", UseNPX: true})
	if err != nil || !csRes.DryRun {
		t.Fatalf("cherry-studio expected dry-run preview, got %+v err=%v", csRes, err)
	}
}

func TestInstallSkill_AllTargets(t *testing.T) {
	home := t.TempDir()
	for _, target := range []string{"codex", "claude-code", "antigravity", "cursor", "trae", "windsurf", "gemini-cli", "qwen-code", "opencode", "agents"} {
		res, err := InstallSkill(SkillInstallOptions{Target: target, HomeDir: home})
		if err != nil {
			t.Fatalf("skill install target %s failed: %v", target, err)
		}
		if _, err := os.Stat(res.TargetPath); err != nil {
			t.Fatalf("skill file missing for %s at %s: %v", target, res.TargetPath, err)
		}
		if filepath.Base(res.TargetPath) != "SKILL.md" {
			t.Fatalf("unexpected filename: %s", res.TargetPath)
		}
	}
}

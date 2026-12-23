package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultSkillMarkdown is the embedded official aero-ios SKILL.md installed by `aero-ios skill install`.
const DefaultSkillMarkdown = `---
name: aero-ios
description: Control physical iOS 15-27+ devices and Xcode Simulators via aero-ios MCP & CLI using #E1 UI refs, snapshotId anti-popup guards, zero-WDA CoreMediaIO screenshots, crash log triage, and WebKit H5 inspection.
---

# aero-ios — AI Coding Agent Real-iPhone Testing Skill

1. **UI tree first**: Call ` + "`dump_ui_hierarchy`" + ` to obtain compact ` + "`#E1..#En`" + ` refs and ` + "`snapshotId`" + `. Only call ` + "`capture_screenshot`" + ` when visual verification is needed.
2. **Guard every tap against popups**: Pass ` + "`expectedSnapshotId`" + ` on ` + "`tap`" + ` and ` + "`input_text`" + `. If ` + "`STALE_SNAPSHOT`" + ` is returned, re-dump the tree, dismiss the iOS alert/popup, and resume.
3. **Complete bug triage**: On failures or crashes, run ` + "`read_device_logs`" + ` and ` + "`list_crashes`" + ` / ` + "`read_crash`" + ` to retrieve ` + "`.ips`" + ` reports, fix the code, ` + "`install_app`" + `, and re-verify.
4. **Hybrid H5 screens**: Use ` + "`list_webviews`" + ` and ` + "`eval_webview_js`" + ` to inspect WKWebView / Safari DOM state.
`

// SkillInstallOptions configures `aero-ios skill install`.
type SkillInstallOptions struct {
	Target  string // codex | claude-code | antigravity | cursor | trae | dir
	Dir     string
	HomeDir string
}

// SkillInstallResult describes where SKILL.md was written.
type SkillInstallResult struct {
	Target     string `json:"target"`
	TargetPath string `json:"targetPath"`
}

// InstallSkill writes the official aero-ios SKILL.md into the chosen AI coding tool's skills folder.
func InstallSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target := strings.ToLower(strings.TrimSpace(opts.Target))
	if target == "" {
		return SkillInstallResult{}, errors.New("--target is required (codex, claude-code, antigravity, cursor, trae, or dir)")
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" && target != "dir" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return SkillInstallResult{}, errors.New("cannot resolve home directory; use --target dir --dir <path>")
		}
	}

	var baseDir string
	switch target {
	case "codex":
		baseDir = filepath.Join(home, ".codex", "skills", "aero-ios")
	case "claude", "claude-code":
		baseDir = filepath.Join(home, ".claude", "skills", "aero-ios")
	case "antigravity":
		baseDir = filepath.Join(home, ".gemini", "antigravity", "skills", "aero-ios")
	case "cursor":
		baseDir = filepath.Join(home, ".cursor", "skills", "aero-ios")
	case "trae":
		baseDir = filepath.Join(home, ".trae", "skills", "aero-ios")
	case "dir":
		if strings.TrimSpace(opts.Dir) == "" {
			return SkillInstallResult{}, errors.New("--dir is required when --target=dir")
		}
		baseDir = filepath.Join(strings.TrimSpace(opts.Dir), "aero-ios")
	default:
		return SkillInstallResult{}, fmt.Errorf("unsupported --target %q (expected codex, claude-code, antigravity, cursor, trae, or dir)", target)
	}

	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return SkillInstallResult{}, err
	}
	dest := filepath.Join(baseDir, "SKILL.md")
	if err := os.WriteFile(dest, []byte(DefaultSkillMarkdown), 0o644); err != nil {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Target: target, TargetPath: dest}, nil
}

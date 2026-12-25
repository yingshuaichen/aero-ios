package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/ios"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type pushRecord struct {
	serial    string
	localPath string
	targetDir string
	content   []byte
}

type fakeBackend struct {
	devices  []protocol.DeviceSnapshot
	snapshot protocol.UIHierarchyResult
	actions  []protocol.AutomationActionPayload
	pushes   []pushRecord
}

func (f *fakeBackend) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	return f.devices, nil
}
func (f *fakeBackend) InspectControlStatus(ctx context.Context, serial string) (protocol.IOSControlStatus, error) {
	return protocol.IOSControlStatus{Serial: serial, ActiveEngine: protocol.IOSControlEngineCoreDevice, ZeroWDAReady: true}, nil
}
func (f *fakeBackend) Screenshot(ctx context.Context, serial string) ([]byte, string, error) {
	return []byte{0x89, 'P', 'N', 'G'}, "image/png", nil
}
func (f *fakeBackend) DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error) {
	return f.snapshot, nil
}
func (f *fakeBackend) TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error) {
	if expectedSnapshotID != "" && expectedSnapshotID != f.snapshot.SnapshotID {
		return protocol.CompactUIElement{}, fmt.Errorf("%w: expected %s, got %s", ios.ErrStaleSnapshot, expectedSnapshotID, f.snapshot.SnapshotID)
	}
	for _, el := range f.snapshot.CompactElements {
		if strings.EqualFold(el.Ref, ref) {
			f.actions = append(f.actions, protocol.AutomationActionPayload{Serial: serial, Action: protocol.AutomationActionTap, X: el.CenterX, Y: el.CenterY})
			return el, nil
		}
	}
	return protocol.CompactUIElement{}, fmt.Errorf("not found: %s", ref)
}
func (f *fakeBackend) ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	f.actions = append(f.actions, pl)
	return protocol.AutomationActionResult{Message: "ok"}, nil
}
func (f *fakeBackend) ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	return []protocol.AppPackageInfo{{PackageName: "com.example.demo", AppName: "Demo"}}, nil
}
func (f *fakeBackend) InstallApp(ctx context.Context, serial, localPath string) error { return nil }
func (f *fakeBackend) LaunchApp(ctx context.Context, serial, bundleID string) error   { return nil }
func (f *fakeBackend) TerminateApp(ctx context.Context, serial, bundleID string) error {
	return nil
}
func (f *fakeBackend) UninstallApp(ctx context.Context, serial, bundleID string) error {
	return nil
}
func (f *fakeBackend) DumpLogs(ctx context.Context, serial string, maxLines int, window time.Duration) ([]string, error) {
	return []string{"Dec 23 demo[123]: boot ok"}, nil
}
func (f *fakeBackend) ListFiles(ctx context.Context, serial, remoteDir string) ([]string, error) {
	return []string{"DCIM", "Downloads"}, nil
}
func (f *fakeBackend) PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error) {
	data, _ := os.ReadFile(localPath)
	f.pushes = append(f.pushes, pushRecord{
		serial:    serial,
		localPath: localPath,
		targetDir: targetDir,
		content:   data,
	})
	dir := strings.TrimRight(strings.TrimSpace(targetDir), "/")
	if dir == "" {
		dir = "/Downloads"
	}
	return protocol.FilePushResult{
		RemotePath: dir + "/" + filepath.Base(localPath),
		SizeBytes:  int64(len(data)),
	}, nil
}
func (f *fakeBackend) PullFile(ctx context.Context, serial, remotePath string) ([]byte, error) {
	return []byte("file-bytes"), nil
}
func (f *fakeBackend) ListCrashes(ctx context.Context, serial string, maxItems int) ([]ios.CrashReportSummary, error) {
	return []ios.CrashReportSummary{{Name: "Demo-2026-12-23.ips", Path: "/Demo-2026-12-23.ips"}}, nil
}
func (f *fakeBackend) ReadCrash(ctx context.Context, serial, name string) (string, error) {
	return `{"bug_type":"309","app_name":"Demo"}`, nil
}
func (f *fakeBackend) ListWebViews(ctx context.Context, serial, proxyURL string) ([]protocol.WebViewTarget, error) {
	return []protocol.WebViewTarget{{ID: "page-1", Title: "H5 Checkout", URL: "https://example.com"}}, nil
}
func (f *fakeBackend) EvalWebViewJS(ctx context.Context, serial, proxyURL, targetID, expression string) (protocol.WebViewEvalResult, error) {
	return protocol.WebViewEvalResult{Result: "H5 Checkout", Type: "string"}, nil
}
func (f *fakeBackend) WDAStatus(ctx context.Context, serial string) (protocol.IOSWDAStatus, error) {
	return protocol.IOSWDAStatus{Serial: serial, Reachable: true}, nil
}
func (f *fakeBackend) LaunchWDA(ctx context.Context, pl protocol.IOSWDALaunchPayload) (protocol.IOSWDALaunchResult, error) {
	return protocol.IOSWDALaunchResult{Started: true, Reachable: true}, nil
}
func (f *fakeBackend) Doctor(ctx context.Context) []ios.DoctorReportItem {
	return []ios.DoctorReportItem{{ID: "usbmuxd", Status: "ok", Summary: "ok"}}
}

func TestServer_StdioRoundtripAndStaleSnapshotGuard(t *testing.T) {
	fb := &fakeBackend{
		devices: []protocol.DeviceSnapshot{{Serial: "UDID-1", Model: "iPhone 16 Pro", OSVersion: "18.2", Platform: protocol.PlatformIOS}},
		snapshot: protocol.UIHierarchyResult{
			Serial:     "UDID-1",
			Width:      1179,
			Height:     2556,
			DumpSource: protocol.UIDumpSourceAXAudit,
			SnapshotID: "snap_abc123",
			CompactElements: []protocol.CompactUIElement{
				{Ref: "#E1", Text: "Pay Now", CenterX: 590, CenterY: 2200, Clickable: true},
			},
		},
	}
	srv := NewServer("0.1.0", fb)

	stdin := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tap","arguments":{"serial":"UDID-1","ref":"#E1","expectedSnapshotId":"snap_abc123"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tap","arguments":{"serial":"UDID-1","ref":"#E1","expectedSnapshotId":"snap_OLD_STALE"}}}`,
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(stdin), &stdout, &stderr); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSON-RPC responses (notification suppressed), got %d:\n%s", len(lines), stdout.String())
	}

	// Verify #3 succeeded and #4 was blocked with STALE_SNAPSHOT
	var r3, r4 RPCResponse
	_ = json.Unmarshal([]byte(lines[2]), &r3)
	_ = json.Unmarshal([]byte(lines[3]), &r4)
	raw3, _ := json.Marshal(r3.Result)
	raw4, _ := json.Marshal(r4.Result)
	var tr3, tr4 ToolCallResult
	_ = json.Unmarshal(raw3, &tr3)
	_ = json.Unmarshal(raw4, &tr4)
	if tr3.IsError || len(tr3.Content) == 0 || !strings.Contains(tr3.Content[0].Text, `"ok":true`) {
		t.Fatalf("expected valid snapshot tap to succeed, got: %+v", tr3)
	}
	if !tr4.IsError || len(tr4.Content) == 0 || !strings.Contains(tr4.Content[0].Text, "STALE_SNAPSHOT") {
		t.Fatalf("expected stale snapshot tap to be blocked with STALE_SNAPSHOT, got: %+v", tr4)
	}
	if len(fb.actions) != 1 {
		t.Fatalf("expected strictly 1 tap executed (stale tap blocked), got %d", len(fb.actions))
	}
}

func TestServer_StreamableHTTPAndInstallConfig(t *testing.T) {
	srv := NewServer("0.1.0", &fakeBackend{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":9`) {
		t.Fatalf("unexpected HTTP MCP response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	home := t.TempDir()
	res, err := InstallClientConfig(InstallOptions{
		Client:     "codex",
		BinaryPath: "/usr/local/bin/aero-ios",
		HomeDir:    home,
	})
	if err != nil {
		t.Fatalf("InstallClientConfig: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "mcp.json"))
	if err != nil || !strings.Contains(string(raw), "/usr/local/bin/aero-ios") || res.TargetPath == "" {
		t.Fatalf("expected codex mcp.json written, err=%v raw=%s", err, string(raw))
	}
}

func TestServer_ServeStdioSmart_AttachesToRunningServerAndFailsOver(t *testing.T) {
	remoteCalls := 0
	remoteSrv := NewServer("0.1.1-remote", &fakeBackend{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"name":"aero-ios","version":"0.1.1-remote"}`))
	})
	mux.HandleFunc("POST /api/v1/mcp", func(w http.ResponseWriter, r *http.Request) {
		remoteCalls++
		remoteSrv.ServeHTTP(w, r)
	})
	ts := httptest.NewServer(mux)

	localSrv := NewServer("0.1.1-local", &fakeBackend{})
	var stdout, stderr bytes.Buffer
	stdin := `{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n"
	if err := localSrv.ServeStdioSmart(context.Background(), ts.URL, false, strings.NewReader(stdin), &stdout, &stderr); err != nil {
		t.Fatalf("ServeStdioSmart attached: %v", err)
	}
	if remoteCalls != 1 || !strings.Contains(stdout.String(), "0.1.1-remote") {
		t.Fatalf("expected forwarding to running server (calls=%d): stdout=%s stderr=%s", remoteCalls, stdout.String(), stderr.String())
	}

	// Shut down remote server and verify transparent headless fallback!
	ts.Close()
	stdout.Reset()
	stderr.Reset()
	if err := localSrv.ServeStdioSmart(context.Background(), ts.URL, false, strings.NewReader(stdin), &stdout, &stderr); err != nil {
		t.Fatalf("ServeStdioSmart headless fallback: %v", err)
	}
	if !strings.Contains(stdout.String(), "0.1.1-local") {
		t.Fatalf("expected local headless fallback response, got: %s", stdout.String())
	}

	// Verify skill installation
	skillRes, err := InstallSkill(SkillInstallOptions{Target: "codex", HomeDir: t.TempDir()})
	if err != nil || !strings.HasSuffix(skillRes.TargetPath, filepath.Join(".codex", "skills", "aero-ios", "SKILL.md")) {
		t.Fatalf("InstallSkill failed: res=%+v err=%v", skillRes, err)
	}
}

func TestServer_DefaultVersionAndPullPushFileContract(t *testing.T) {
	fb := &fakeBackend{}
	srv := NewServer("", fb)

	// 1. Default version aligns with 0.3.3
	initResp, err := srv.HandleRPC(context.Background(), RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "initialize",
	})
	if err != nil || initResp == nil || initResp.Error != nil {
		t.Fatalf("initialize failed: resp=%+v err=%v", initResp, err)
	}
	rawInit, _ := json.Marshal(initResp.Result)
	if !strings.Contains(string(rawInit), `"version":"0.3.3"`) {
		t.Fatalf("expected default MCP version 0.3.3, got: %s", string(rawInit))
	}

	// 2. push_file is registered in tool catalog
	hasPushFile := false
	for _, tool := range srv.Tools() {
		if tool.Name == "push_file" {
			hasPushFile = true
			break
		}
	}
	if !hasPushFile {
		t.Fatal("expected push_file tool to be registered in aero-ios MCP catalog")
	}

	callTool := func(name string, args map[string]any) ToolCallResult {
		t.Helper()
		params, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
		resp, err := srv.HandleRPC(context.Background(), RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("2"),
			Method:  "tools/call",
			Params:  params,
		})
		if err != nil || resp == nil || resp.Error != nil {
			t.Fatalf("tools/call %s RPC failed: resp=%+v err=%v", name, resp, err)
		}
		raw, _ := json.Marshal(resp.Result)
		var out ToolCallResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode ToolCallResult: %v", err)
		}
		return out
	}

	// 3. pull_file returns both `base64` (Android/Harmony aligned) and legacy `dataBase64` with identical content
	pullRes := callTool("pull_file", map[string]any{"serial": "UDID-1", "remotePath": "/Downloads/hello.txt"})
	if pullRes.IsError || len(pullRes.Content) == 0 {
		t.Fatalf("pull_file failed: %+v", pullRes)
	}
	var pullPayload struct {
		RemotePath string `json:"remotePath"`
		SizeBytes  int    `json:"sizeBytes"`
		Base64     string `json:"base64"`
		DataBase64 string `json:"dataBase64"`
	}
	if err := json.Unmarshal([]byte(pullRes.Content[0].Text), &pullPayload); err != nil {
		t.Fatalf("unmarshal pull_file response: %v", err)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte("file-bytes"))
	if pullPayload.Base64 != wantB64 || pullPayload.DataBase64 != wantB64 || pullPayload.Base64 != pullPayload.DataBase64 {
		t.Fatalf("pull_file base64 mismatch: got base64=%q dataBase64=%q want %q", pullPayload.Base64, pullPayload.DataBase64, wantB64)
	}

	// 4. push_file via localPath + udid alias
	tmpDir := t.TempDir()
	localFile := filepath.Join(tmpDir, "demo.txt")
	if err := os.WriteFile(localFile, []byte("hello-ios"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	pushLocalRes := callTool("push_file", map[string]any{
		"udid":      "UDID-LOCAL",
		"localPath": localFile,
		"targetDir": "/Downloads",
	})
	if pushLocalRes.IsError || len(fb.pushes) != 1 {
		t.Fatalf("push_file(localPath) failed: res=%+v pushes=%d", pushLocalRes, len(fb.pushes))
	}
	if fb.pushes[0].serial != "UDID-LOCAL" || string(fb.pushes[0].content) != "hello-ios" {
		t.Fatalf("unexpected push_file(localPath) record: %+v", fb.pushes[0])
	}

	// 5. push_file via inline base64 + deviceId alias + fileName (staged file cleaned up after call)
	pushB64Res := callTool("push_file", map[string]any{
		"deviceId":  "UDID-B64",
		"base64":    base64.StdEncoding.EncodeToString([]byte("inline-payload")),
		"fileName":  "report.json",
		"targetDir": "/Downloads/sub",
	})
	if pushB64Res.IsError || len(fb.pushes) != 2 {
		t.Fatalf("push_file(base64) failed: res=%+v pushes=%d", pushB64Res, len(fb.pushes))
	}
	rec := fb.pushes[1]
	if rec.serial != "UDID-B64" || filepath.Base(rec.localPath) != "report.json" || string(rec.content) != "inline-payload" {
		t.Fatalf("unexpected push_file(base64) record: %+v", rec)
	}
	if _, err := os.Stat(rec.localPath); !os.IsNotExist(err) {
		t.Fatalf("expected staged temp file %q to be cleaned up, stat err=%v", rec.localPath, err)
	}

	// 6. push_file security boundaries
	if res := callTool("push_file", map[string]any{"serial": "UDID-1"}); !res.IsError {
		t.Fatal("expected push_file without localPath/base64 to fail")
	}
	if res := callTool("push_file", map[string]any{"serial": "UDID-1", "localPath": localFile, "targetDir": "/Downloads/../etc"}); !res.IsError {
		t.Fatal("expected push_file path traversal targetDir to fail")
	}
	if res := callTool("push_file", map[string]any{"serial": "UDID-1", "base64": "!!!not-base64!!!"}); !res.IsError {
		t.Fatal("expected push_file invalid base64 to fail")
	}
	if res := callTool("push_file", map[string]any{"serial": "UDID-1", "base64": wantB64, "fileName": "../escape.txt"}); !res.IsError {
		t.Fatal("expected push_file traversal fileName to fail")
	}
	if res := callTool("push_file", map[string]any{"serial": "UDID-1", "localPath": tmpDir}); !res.IsError {
		t.Fatal("expected push_file directory localPath to fail")
	}
	symlinkPath := filepath.Join(tmpDir, "link.txt")
	if err := os.Symlink(localFile, symlinkPath); err == nil {
		if res := callTool("push_file", map[string]any{"serial": "UDID-1", "localPath": symlinkPath}); !res.IsError {
			t.Fatal("expected push_file symlink localPath to fail")
		}
	}
}

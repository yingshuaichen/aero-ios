package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestNativeAgentClient_ATIAv2FullSurface(t *testing.T) {
	fakePNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x11, 0x22, 0x33, 0x44}
	var (
		mu      sync.Mutex
		actions []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId": "atia_v2",
				"value": map[string]any{
					"ready":           true,
					"engine":          "atia-v2",
					"protocolVersion": 2,
					"message":         "AeroTest-iOS-Agent v2 ready",
					"capabilities":    []string{"h264", "live-touch", "screenshot", "ui-tree", "actions"},
					"os":              map[string]any{"version": "18.2"},
					"screenSize":      map[string]any{"width": 390, "height": 844},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/screenshot":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": base64.StdEncoding.EncodeToString(fakePNG),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/source":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": map[string]any{
					"type":     "XCUIElementTypeApplication",
					"bundleId": "com.example.demo",
					"label":    "DemoApp",
					"rect":     map[string]any{"x": 0, "y": 0, "width": 390, "height": 844},
					"children": []any{
						map[string]any{
							"type":      "XCUIElementTypeButton",
							"name":      "submit_btn",
							"label":     "Submit",
							"isEnabled": true,
							"rect":      map[string]any{"x": 20, "y": 400, "width": 350, "height": 48},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/atia/action":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if act, ok := body["action"].(string); ok {
				actions = append(actions, act)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"ok": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewNativeAgentClient("00008130-ATIA", nil, srv.URL, 1170, 2532)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st, ok := client.ProbeStatus(ctx)
	if !ok || !st.Ready || st.Engine != "atia-v2" || st.ScreenWidthPt != 390 {
		t.Fatalf("ProbeStatus = (%+v, %v)", st, ok)
	}

	rawShot, mime, err := client.CaptureScreenshot(ctx)
	if err != nil || mime != "image/png" || !bytes.Equal(rawShot, fakePNG) {
		t.Fatalf("CaptureScreenshot = (len=%d, mime=%q, err=%v)", len(rawShot), mime, err)
	}

	tree, err := client.DumpUIHierarchy(ctx, 1170, 2532)
	if err != nil {
		t.Fatalf("DumpUIHierarchy: %v", err)
	}
	if tree.DumpSource != protocol.UIDumpSourceATIA || len(tree.Root.Children) != 1 || tree.Root.Children[0].Text != "Submit" {
		t.Fatalf("unexpected ATIA UI tree: %+v", tree)
	}

	if err := client.Tap(ctx, 585, 1266); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := client.DoubleTap(ctx, 585, 1266); err != nil {
		t.Fatalf("DoubleTap: %v", err)
	}
	if err := client.LongPress(ctx, 585, 1266, 600*time.Millisecond); err != nil {
		t.Fatalf("LongPress: %v", err)
	}
	if err := client.Drag(ctx, 100, 1800, 100, 400, 250*time.Millisecond); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	if err := client.PressKey(ctx, 3); err != nil {
		t.Fatalf("PressKey: %v", err)
	}
	if err := client.InputText(ctx, "hello"); err != nil {
		t.Fatalf("InputText: %v", err)
	}
	if err := client.ClearText(ctx); err != nil {
		t.Fatalf("ClearText: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), actions...)
	mu.Unlock()
	want := []string{"tap", "doubleTap", "longPress", "drag", "pressKey", "typeText", "clearText"}
	if len(got) != len(want) {
		t.Fatalf("actions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("actions[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNativeAgentRunnerPriorityAndProjectDiscovery(t *testing.T) {
	// 1. Battle-tested WebDriverAgentRunner outranks experimental AeroTestAgentRunner when both are installed
	// (macOS CoreMediaIO provides zero-CPU 60fps H.264 + audio while WDA provides reliable W3C touch & full AX tree).
	atia := IOSAppInfo{BundleID: "io.aerotest.agent.AeroTestAgentRunner.xctrunner", Name: "AeroTestAgentRunner-Runner"}
	wda := IOSAppInfo{BundleID: "com.facebook.WebDriverAgentRunner.xctrunner", Name: "WebDriverAgentRunner-Runner"}
	if wdaMatchScore(wda) <= wdaMatchScore(atia) {
		t.Fatalf("expected WebDriverAgentRunner score (%d) > AeroTestAgentRunner score (%d)", wdaMatchScore(wda), wdaMatchScore(atia))
	}
	if wdaMatchScore(atia) <= 30 {
		t.Fatalf("expected AeroTestAgentRunner still discoverable when installed alone, got score %d", wdaMatchScore(atia))
	}

	// 2. Launcher auto-discovers AeroTestAgent.xcodeproj ahead of WebDriverAgent.xcodeproj and selects matching scheme.
	home := t.TempDir()
	for _, rel := range []string{
		filepath.Join("AeroTestAgent", "AeroTestAgent.xcodeproj"),
		filepath.Join("WebDriverAgent", "WebDriverAgent.xcodeproj"),
	} {
		dir := filepath.Join(home, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "project.pbxproj"), []byte("// mock"), 0o644); err != nil {
			t.Fatalf("write pbxproj: %v", err)
		}
	}

	launcher := NewWDALauncher(WDALauncherConfig{HomeDir: home, UserHomeDir: home, HostOS: "darwin"})
	gotProj := launcher.discoverProjectPath()
	wantProj := filepath.Join(home, "AeroTestAgent", "AeroTestAgent.xcodeproj")
	if gotProj != wantProj {
		t.Fatalf("discoverProjectPath() = %q, want %q", gotProj, wantProj)
	}
	if scheme := resolveRunnerSchemeForProject(gotProj); scheme != "AeroTestAgentRunner" {
		t.Fatalf("resolveRunnerSchemeForProject(%q) = %q, want AeroTestAgentRunner", gotProj, scheme)
	}
}

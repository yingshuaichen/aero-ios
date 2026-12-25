package ios

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestWebKit_ListAndEvalJS(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":"page-1","deviceId":"UDID-A","appId":"com.demo.app","type":"page","title":"Checkout H5","url":"https://shop.example/checkout"},
			{"id":"page-2","deviceId":"UDID-B","appId":"com.other.app","type":"page","title":"Other","url":"https://other.example"}
		]`))
	})
	mux.HandleFunc("/devtools/page/page-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, raw, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(raw, &req)
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"id":1,"result":{"result":{"type":"string","value":"Checkout H5"}}}`))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	targets, err := ListWebViews(context.Background(), "UDID-A", ts.URL)
	if err != nil || len(targets) != 1 || targets[0].ID != "page-1" {
		t.Fatalf("expected 1 target for UDID-A, got err=%v targets=%+v", err, targets)
	}

	evalRes, err := EvalWebViewJS(context.Background(), "UDID-A", ts.URL, "page-1", "document.title")
	if err != nil || evalRes.IsError || evalRes.Result != "Checkout H5" {
		t.Fatalf("unexpected EvalWebViewJS result: err=%v res=%+v", err, evalRes)
	}

	// Cross-device target MUST be blocked!
	if _, err := EvalWebViewJS(context.Background(), "UDID-A", ts.URL, "page-2", "1+1"); err == nil || !strings.Contains(err.Error(), "belongs to device") {
		t.Fatalf("expected cross-device target rejection, got: %v", err)
	}
}

func TestWebKit_ExecuteCDPCommand(t *testing.T) {
	var seenMethods []string
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":"page-1","deviceId":"UDID-A","appId":"com.demo.app","type":"page","title":"Checkout H5","url":"https://shop.example/checkout"},
			{"id":"page-2","deviceId":"UDID-B","appId":"com.other.app","type":"page","title":"Other","url":"https://other.example"}
		]`))
	})
	mux.HandleFunc("/devtools/page/page-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, raw, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			seenMethods = append(seenMethods, req.Method)
			// Emit an unsolicited CDP event frame first to verify ID correlation skips events.
			_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"method":"DOM.documentUpdated","params":{}}`))

			switch req.Method {
			case "DOM.enable", "CSS.enable":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			case "DOM.getDocument":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"root": map[string]any{"nodeId": 42}}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			case "Runtime.boom":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "error": map[string]any{"code": -32000, "message": "domain boom"}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			case "Page.hugePayload":
				huge := strings.Repeat("x", maxWebKitCDPCommandResultBytes+64)
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"data": huge}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			case "Page.reload":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			case "Page.navigate":
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"frameId": "frame-99"}})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
			}
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Pre-enable domains (with duplicate deduplication) + structured JSON result
	res, err := ExecuteWebViewCDPCommand(
		context.Background(),
		"UDID-A",
		ts.URL,
		"page-1",
		"DOM.getDocument",
		json.RawMessage(`{"depth":1}`),
		[]string{"DOM", "CSS", "DOM"},
	)
	if err != nil {
		t.Fatalf("ExecuteWebViewCDPCommand(DOM.getDocument): %v", err)
	}
	if res.IsError || res.Method != "DOM.getDocument" || !strings.Contains(string(res.Result), `"nodeId":42`) {
		t.Fatalf("unexpected CDP command result: %+v raw=%s", res, string(res.Result))
	}
	if got := strings.Join(seenMethods, ","); got != "DOM.enable,CSS.enable,DOM.getDocument" {
		t.Fatalf("unexpected method sequence: %s", got)
	}

	// 2. CDP JSON-RPC error surfaced cleanly in WebViewCDPCommandResult
	errRes, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "Runtime.boom", nil, nil)
	if err != nil {
		t.Fatalf("ExecuteWebViewCDPCommand(Runtime.boom) transport err: %v", err)
	}
	if !errRes.IsError || errRes.ErrorCode != -32000 || errRes.ErrorMessage != "domain boom" {
		t.Fatalf("unexpected CDP error result: %+v", errRes)
	}

	// 3. Oversized CDP payload (> 2 MiB) bounded cleanly
	hugeRes, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "Page.hugePayload", nil, nil)
	if err != nil {
		t.Fatalf("ExecuteWebViewCDPCommand(Page.hugePayload) transport err: %v", err)
	}
	if !hugeRes.IsError || !strings.Contains(hugeRes.ErrorMessage, "exceeded maximum size") {
		t.Fatalf("expected bounded payload error, got: %+v", hugeRes)
	}

	// 4. EvalWebViewJS navigation/reload shortcuts
	reloadRes, err := EvalWebViewJS(context.Background(), "UDID-A", ts.URL, "page-1", "__cdp__:Page.reload")
	if err != nil || reloadRes.IsError || reloadRes.Type != "command" || reloadRes.Result != "ok" {
		t.Fatalf("unexpected Page.reload result: err=%v res=%+v", err, reloadRes)
	}
	navRes, err := EvalWebViewJS(context.Background(), "UDID-A", ts.URL, "page-1", "__cdp__:Page.navigate:https://example.com")
	if err != nil || navRes.IsError || navRes.Type != "navigation" || navRes.Result != "frame-99" {
		t.Fatalf("unexpected Page.navigate result: err=%v res=%+v", err, navRes)
	}

	// 5. Validation & security guards
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "badmethod", nil, nil); err == nil {
		t.Fatal("expected invalid CDP method to fail")
	}
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "DOM.getDocument", json.RawMessage(`[1,2]`), nil); err == nil {
		t.Fatal("expected non-object CDP params to fail")
	}
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "DOM.getDocument", nil, []string{"A", "B", "C", "D", "E", "F", "G"}); err == nil {
		t.Fatal("expected >MaxCDPPreEnableDomains to fail")
	}
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-1", "DOM.getDocument", nil, []string{"Bad.Domain"}); err == nil {
		t.Fatal("expected invalid CDP domain to fail")
	}
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", ts.URL, "page-2", "DOM.getDocument", nil, nil); err == nil || !strings.Contains(err.Error(), "belongs to device") {
		t.Fatalf("expected cross-device target rejection, got: %v", err)
	}
	if _, err := ExecuteWebViewCDPCommand(context.Background(), "UDID-A", "http://169.254.169.254:80", "page-1", "DOM.getDocument", nil, nil); err == nil {
		t.Fatal("expected SSRF link-local proxy URL to be blocked")
	}
}

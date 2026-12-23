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

package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func FuzzMCPServerJSONRPC(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":"abc","method":"tools/list"}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tap","arguments":{"ref":"#E1","x":10,"y":20}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"press_key","arguments":{"key":"home"}}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":4,"method":"unknown/method","params":[]}`))
	f.Add([]byte(`{bad json`))
	f.Add([]byte{})

	srv := NewServer("0.3.2", &fakeBackend{
		devices: []protocol.DeviceSnapshot{{Serial: "UDID-1", Model: "iPhone 16 Pro"}},
		snapshot: protocol.UIHierarchyResult{
			Serial:     "UDID-1",
			SnapshotID: "snap_1",
			CompactElements: []protocol.CompactUIElement{
				{Ref: "#E1", Text: "OK", CenterX: 100, CenterY: 200, Clickable: true},
			},
		},
	})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		// 1. Streamable HTTP path
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(data))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		// 2. Stdio line-delimited path
		var out bytes.Buffer
		_ = srv.ServeStdio(context.Background(), bytes.NewReader(data), &out, io.Discard)
	})
}

func TestChaos_MCPStdio_MalformedAndConcurrentCancel(t *testing.T) {
	srv := NewServer("0.3.2", &fakeBackend{})

	// Malformed JSON lines, blank lines, missing trailing newline, and unknown tools.
	input := strings.Join([]string{
		"",
		"not-json-at-all",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":"wrong-type"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tap","arguments":{"x":"nan"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
	}, "\n") // intentionally no trailing newline
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out, io.Discard); err != nil {
		t.Fatalf("ServeStdio unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "-32700") || !strings.Contains(out.String(), `"id":3`) {
		t.Fatalf("expected parse error and ping reply, got: %s", out.String())
	}

	// Abrupt context cancellation while blocked on stdin pipe.
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, pr, io.Discard, io.Discard)
	}()
	_, _ = pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"))
	cancel()
	_ = pw.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStdio did not exit after cancel + pipe close")
	}
}

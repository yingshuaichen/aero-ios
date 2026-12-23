package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultLocalServerURL = "http://127.0.0.1:8787"
	localProbeTimeout     = 350 * time.Millisecond
	proxyRequestTimeout   = 180 * time.Second
)

var errProxyDialFailed = errors.New("proxy dial failed before request dispatch")

// ServeStdioSmart runs `aero-ios mcp` over stdio with automatic local-server sharing:
//   - When `serverURL` points to a running `aero-ios up` instance (verified via `/api/v1/health`),
//     JSON-RPC requests are transparently forwarded to `<serverURL>/api/v1/mcp` so the AI client
//     shares the active USB/CoreMediaIO/WDA sessions with open browser remote tabs without contention.
//   - If no running `aero-ios up` server is detected (or if it shuts down mid-session), it seamlessly
//     falls back to in-process headless execution against `s.backend`.
func (s *Server) ServeStdioSmart(ctx context.Context, serverURL string, directOnly bool, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdin == nil || stdout == nil {
		return errors.New("mcp: stdin and stdout must not be nil")
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if directOnly {
		return s.ServeStdio(ctx, stdin, stdout, stderr)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if baseURL == "" {
		baseURL = DefaultLocalServerURL
	}
	hc := buildSmartHTTPClient(baseURL)
	proxyActive := probeRunningAeroIOSServer(ctx, hc, baseURL)
	if proxyActive {
		_, _ = fmt.Fprintf(stderr, "[aero-ios mcp] attached to running aero-ios server at %s (shared USB/stream pool)\n", baseURL)
	}

	endpoint := baseURL + "/api/v1/mcp"
	br := bufio.NewReaderSize(stdin, 64*1024)
	outW := bufio.NewWriter(stdout)
	defer outW.Flush()

	for {
		if ctx.Err() != nil {
			return nil
		}
		line, readErr := readLineBounded(br, maxStdioLineBytes)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			handledViaProxy := false
			if proxyActive {
				var peek struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				_ = json.Unmarshal(trimmed, &peek)
				if err := forwardOneFrameHTTP(ctx, hc, endpoint, trimmed, outW); err == nil {
					handledViaProxy = true
				} else if errors.Is(err, errProxyDialFailed) || peek.Method != "tools/call" {
					proxyActive = false
					_, _ = fmt.Fprintf(stderr, "[aero-ios mcp] running server at %s disconnected (%v); failing over to local headless mode\n", baseURL, err)
				} else {
					handledViaProxy = true
					proxyActive = false
					_, _ = fmt.Fprintf(stderr, "[aero-ios mcp] proxy error during tools/call (%v); returning error without duplicate replay\n", err)
					if len(peek.ID) > 0 && string(peek.ID) != "null" {
						_ = writeSingleLineJSON(outW, &RPCResponse{
							JSONRPC: "2.0",
							ID:      peek.ID,
							Error:   &RPCError{Code: -32000, Message: "shared aero-ios server request failed: " + err.Error()},
						})
					}
				}
			}
			if !handledViaProxy {
				var req RPCRequest
				if err := json.Unmarshal(trimmed, &req); err != nil {
					_ = writeSingleLineJSON(outW, &RPCResponse{
						JSONRPC: "2.0",
						ID:      json.RawMessage("null"),
						Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
					})
				} else {
					resp, _ := s.HandleRPC(ctx, req)
					if resp != nil {
						if err := writeSingleLineJSON(outW, resp); err != nil {
							return err
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func probeRunningAeroIOSServer(ctx context.Context, hc *http.Client, baseURL string) bool {
	pCtx, cancel := context.WithTimeout(ctx, localProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		OK   bool   `json:"ok"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return false
	}
	return payload.OK && strings.EqualFold(strings.TrimSpace(payload.Name), "aero-ios")
}

func forwardOneFrameHTTP(ctx context.Context, hc *http.Client, endpoint string, payload []byte, outW *bufio.Writer) error {
	rCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := hc.Do(req)
	if err != nil {
		if isConnectionRefusedError(err) {
			return fmt.Errorf("%w: %v", errProxyDialFailed, err)
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusAccepted {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStdioLineBytes*4))
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return err
	}
	compact.WriteByte('\n')
	if _, err := outW.Write(compact.Bytes()); err != nil {
		return err
	}
	return outW.Flush()
}

func isConnectionRefusedError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "connection refused") || strings.Contains(low, "no such host")
}

func buildSmartHTTPClient(baseURL string) *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConnsPerHost: 4,
	}
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		h := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			tr.Proxy = nil
		}
	}
	return &http.Client{Transport: tr, Timeout: proxyRequestTimeout}
}

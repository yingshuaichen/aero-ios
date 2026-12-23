package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
)

const (
	serviceCrashReportMover      = "com.apple.crashreportmover"
	serviceCrashReportCopyMobile = "com.apple.crashreportcopymobile"
	defaultMaxPullBytes          = 32 << 20 // 32 MiB safety cap
	defaultMaxCrashReadBytes     = 2 << 20  // 2 MiB per crash log
)

// CrashReportSummary describes one `.ips` or `.crash` file stored on an iOS device.
type CrashReportSummary struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ReadBytes reads a file from an active AFC connection up to `maxBytes`.
func (a *afcClient) ReadBytes(remotePath string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxPullBytes
	}
	var openData bytes.Buffer
	_ = binary.Write(&openData, binary.LittleEndian, uint64(afcModeRdOnly))
	openData.WriteString(remotePath)
	openData.WriteByte(0)

	op, body, err := a.sendPacket(afcOpFileRefOpen, openData.Bytes(), nil)
	if err != nil {
		return nil, fmt.Errorf("afc open(rd) %s: %w", remotePath, err)
	}
	if op != afcOpFileRefOpenRes || len(body) < 8 {
		return nil, fmt.Errorf("afc open(rd) %s: unexpected op %d", remotePath, op)
	}
	handle := binary.LittleEndian.Uint64(body[:8])
	defer func() {
		var closeBuf [8]byte
		binary.LittleEndian.PutUint64(closeBuf[:], handle)
		_, _, _ = a.sendPacket(afcOpFileRefClose, closeBuf[:], nil)
	}()

	var out bytes.Buffer
	var req [16]byte
	binary.LittleEndian.PutUint64(req[0:8], handle)
	for {
		remaining := maxBytes - int64(out.Len())
		if remaining <= 0 {
			break
		}
		chunkLen := uint64(afcMaxChunkBytes)
		if int64(chunkLen) > remaining {
			chunkLen = uint64(remaining)
		}
		binary.LittleEndian.PutUint64(req[8:16], chunkLen)

		rop, chunk, rErr := a.sendPacket(afcOpFileRefRead, req[:], nil)
		if rErr != nil {
			return nil, fmt.Errorf("afc read %s: %w", remotePath, rErr)
		}
		if rop != afcOpData || len(chunk) == 0 {
			break
		}
		out.Write(chunk)
		if uint64(len(chunk)) < chunkLen {
			break
		}
	}
	return out.Bytes(), nil
}

// PullFile downloads a file from the public Media AFC container on `serial`.
func (c *USBMuxClient) PullFile(ctx context.Context, serial, remotePath string, maxBytes int64) ([]byte, error) {
	clean, err := sanitizeAFCRemotePath(remotePath)
	if err != nil {
		return nil, err
	}
	afc, err := c.OpenAFC(ctx, serial)
	if err != nil {
		return nil, err
	}
	defer afc.Close()
	return afc.ReadBytes(clean, maxBytes)
}

// OpenCrashReportAFC triggers iOS crashreportmover (best-effort) and connects to
// com.apple.crashreportcopymobile for reading `.ips` and `.crash` logs.
func (c *USBMuxClient) OpenCrashReportAFC(ctx context.Context, serial string) (*afcClient, error) {
	// Best-effort trigger of crashreportmover so freshly generated crashes are flushed.
	moverCtx, moverCancel := context.WithTimeout(ctx, 2*time.Second)
	if moverConn, err := c.DialService(moverCtx, serial, serviceCrashReportMover); err == nil {
		_ = moverConn.SetReadDeadline(time.Now().Add(1200 * time.Millisecond))
		var ping [4]byte
		_, _ = io.ReadFull(moverConn, ping[:])
		_ = moverConn.Close()
	}
	moverCancel()

	conn, err := c.DialService(ctx, serial, serviceCrashReportCopyMobile)
	if err != nil {
		return nil, fmt.Errorf("open crashreportcopymobile: %w", err)
	}
	return &afcClient{conn: conn}, nil
}

// ListCrashReports lists `.ips` and `.crash` reports stored on `serial`, newest names first.
func (c *USBMuxClient) ListCrashReports(ctx context.Context, serial string, maxItems int) ([]CrashReportSummary, error) {
	if maxItems <= 0 {
		maxItems = 50
	}
	afc, err := c.OpenCrashReportAFC(ctx, serial)
	if err != nil {
		return nil, err
	}
	defer afc.Close()

	var out []CrashReportSummary
	appendDir := func(dir string) {
		entries, dErr := afc.ReadDir(dir)
		if dErr != nil {
			return
		}
		prefix := "/"
		if dir != "/" {
			prefix = strings.TrimRight(dir, "/") + "/"
		}
		for _, name := range entries {
			lower := strings.ToLower(name)
			if strings.HasSuffix(lower, ".ips") || strings.HasSuffix(lower, ".crash") || strings.HasSuffix(lower, ".ips.synced") {
				out = append(out, CrashReportSummary{
					Name: name,
					Path: prefix + name,
				})
			}
		}
	}
	appendDir("/")
	appendDir("/Retired")
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out, nil
}

// ReadCrashReport reads a single crash log file (e.g. `MyApp-2026-12-23.ips`) from `serial`.
func (c *USBMuxClient) ReadCrashReport(ctx context.Context, serial, name string, maxBytes int64) (string, error) {
	clean, err := sanitizeAFCRemotePath(name)
	if err != nil {
		return "", err
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxCrashReadBytes
	}
	afc, err := c.OpenCrashReportAFC(ctx, serial)
	if err != nil {
		return "", err
	}
	defer afc.Close()

	raw, err := afc.ReadBytes(clean, maxBytes)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func sanitizeAFCRemotePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("ios afc: remote path must not be empty")
	}
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errors.New("ios afc: remote path contains illegal control characters")
	}
	for _, seg := range strings.Split(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("ios afc: path traversal segment '..' not allowed in %q", raw)
		}
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(trimmed, "\\", "/"), "/"))
	return cleaned, nil
}

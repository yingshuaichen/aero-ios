package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	serviceInstallationProxy = "com.apple.mobile.installation_proxy"
	serviceAFC               = "com.apple.afc"
	serviceHouseArrest       = "com.apple.mobile.house_arrest"
	serviceSyslogRelay       = "com.apple.syslog_relay"
	serviceImageMounter      = "com.apple.mobile.mobile_image_mounter"
	serviceSpringBoard       = "com.apple.springboardservices"

	afcMagic            = "CFA6LPAA"
	afcHeaderSize       = 40
	afcOpStatus         = 0x00000001
	afcOpData           = 0x00000002
	afcOpReadDir        = 0x00000003
	afcOpRemovePath     = 0x00000008
	afcOpMakeDir        = 0x00000009
	afcOpFileRefOpen    = 0x0000000d
	afcOpFileRefOpenRes = 0x0000000e
	afcOpFileRefRead    = 0x0000000f
	afcOpFileRefWrite   = 0x00000010
	afcOpFileRefClose   = 0x00000014

	afcModeRdOnly = 0x00000001
	afcModeWr     = 0x00000003 // O_WRONLY | O_CREAT | O_TRUNC

	afcMaxChunkBytes = 256 * 1024
)

// IOSAppInfo describes an installed application returned by com.apple.mobile.installation_proxy.
type IOSAppInfo struct {
	BundleID   string
	Name       string
	Version    string
	Path       string
	Container  string
	Executable string
	IsSystem   bool
}

// ListApps queries installed applications on `serial` via pure-Go com.apple.mobile.installation_proxy.
func (c *USBMuxClient) ListApps(ctx context.Context, serial string, includeSystem bool) ([]IOSAppInfo, error) {
	conn, err := c.DialService(ctx, serial, serviceInstallationProxy)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	dl := time.Now().Add(20 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	appType := "User"
	if includeSystem {
		appType = "Any"
	}
	req := map[string]any{
		"Command": "Browse",
		"ClientOptions": map[string]any{
			"ApplicationType": appType,
			"ReturnAttributes": []any{
				"CFBundleIdentifier",
				"CFBundleDisplayName",
				"CFBundleName",
				"CFBundleShortVersionString",
				"CFBundleVersion",
				"Path",
				"Container",
				"ApplicationType",
				"CFBundleExecutable",
			},
		},
	}
	if err := writePlistFrame(conn, req); err != nil {
		return nil, fmt.Errorf("installation_proxy Browse write: %w", err)
	}

	var apps []IOSAppInfo
	seen := make(map[string]bool)

	for {
		resp, err := readPlistFrame(conn)
		if err != nil {
			if errors.Is(err, io.EOF) && len(apps) > 0 {
				break
			}
			return nil, fmt.Errorf("installation_proxy Browse read: %w", err)
		}
		if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
			return nil, fmt.Errorf("installation_proxy Browse error: %s", errStr)
		}
		if list, ok := resp["CurrentList"].([]any); ok {
			for _, raw := range list {
				entry, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				bid := strings.TrimSpace(asString(entry["CFBundleIdentifier"]))
				if bid == "" || seen[bid] {
					continue
				}
				seen[bid] = true

				name := strings.TrimSpace(asString(entry["CFBundleDisplayName"]))
				if name == "" {
					name = strings.TrimSpace(asString(entry["CFBundleName"]))
				}
				if name == "" {
					name = bid
				}
				ver := strings.TrimSpace(asString(entry["CFBundleShortVersionString"]))
				if ver == "" {
					ver = strings.TrimSpace(asString(entry["CFBundleVersion"]))
				}
				appTypeStr := strings.TrimSpace(asString(entry["ApplicationType"]))
				apps = append(apps, IOSAppInfo{
					BundleID:   bid,
					Name:       name,
					Version:    ver,
					Path:       strings.TrimSpace(asString(entry["Path"])),
					Container:  strings.TrimSpace(asString(entry["Container"])),
					Executable: strings.TrimSpace(asString(entry["CFBundleExecutable"])),
					IsSystem:   !strings.EqualFold(appTypeStr, "User"),
				})
			}
		}
		if strings.EqualFold(strings.TrimSpace(asString(resp["Status"])), "Complete") {
			break
		}
	}

	sort.Slice(apps, func(i, j int) bool {
		return strings.ToLower(apps[i].BundleID) < strings.ToLower(apps[j].BundleID)
	})
	return apps, nil
}

var (
	iosIconCacheMu sync.RWMutex
	iosIconCache   = make(map[string]string)
)

// FetchAppIcons retrieves PNG icons from iOS `com.apple.springboardservices` (`getIconPNGData`)
// over a single TLS lockdownd session and caches results in memory per (serial, bundleID).
func (c *USBMuxClient) FetchAppIcons(ctx context.Context, serial string, bundleIDs []string) map[string]string {
	serial = strings.TrimSpace(serial)
	result := make(map[string]string, len(bundleIDs))
	if serial == "" || len(bundleIDs) == 0 {
		return result
	}

	missing := make([]string, 0, len(bundleIDs))
	iosIconCacheMu.RLock()
	for _, bid := range bundleIDs {
		bid = strings.TrimSpace(bid)
		if bid == "" {
			continue
		}
		if cached, ok := iosIconCache[serial+"\x00"+bid]; ok {
			if cached != "" {
				result[bid] = cached
			}
			continue
		}
		missing = append(missing, bid)
	}
	iosIconCacheMu.RUnlock()

	if len(missing) == 0 {
		return result
	}
	// Cap per-call SpringBoard icon fetches so huge system app lists stay responsive.
	if len(missing) > 48 {
		missing = missing[:48]
	}

	sCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	conn, err := c.DialService(sCtx, serial, serviceSpringBoard)
	if err != nil {
		return result
	}
	defer conn.Close()
	if dl, ok := sCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	iosIconCacheMu.Lock()
	if len(iosIconCache) > 2000 {
		iosIconCache = make(map[string]string)
	}
	iosIconCacheMu.Unlock()

	for _, bid := range missing {
		if sCtx.Err() != nil {
			break
		}
		req := map[string]any{
			"command":  "getIconPNGData",
			"bundleId": bid,
		}
		if err := writePlistFrame(conn, req); err != nil {
			break
		}
		resp, err := readPlistFrame(conn)
		if err != nil {
			break
		}
		var dataURI string
		if rawPNG, ok := resp["pngData"].([]byte); ok && len(rawPNG) > 16 {
			dataURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawPNG)
			result[bid] = dataURI
		}
		iosIconCacheMu.Lock()
		iosIconCache[serial+"\x00"+bid] = dataURI
		iosIconCacheMu.Unlock()
	}
	return result
}

// FindNativeAgentApps discovers installed self-authored AeroTestAgentRunner applications on `serial`.
func (c *USBMuxClient) FindNativeAgentApps(ctx context.Context, serial string) ([]IOSAppInfo, error) {
	apps, err := c.ListApps(ctx, serial, false)
	if err != nil {
		return nil, err
	}
	var matches []IOSAppInfo
	for _, app := range apps {
		if isNativeAgentBundle(app) {
			matches = append(matches, app)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return wdaMatchScore(matches[i]) > wdaMatchScore(matches[j])
	})
	return matches, nil
}

// FindWDAApps discovers installed iOS automation runners on `serial`.
// Prefers battle-tested WebDriverAgentRunner ahead of experimental AeroTestAgentRunner when both
// are installed (on macOS, CoreMediaIO already supplies zero-CPU 60fps H.264 + audio, so WDA gives
// the most reliable W3C touch injection and full Accessibility UI hierarchy across iOS 12-26).
func (c *USBMuxClient) FindWDAApps(ctx context.Context, serial string) ([]IOSAppInfo, error) {
	apps, err := c.ListApps(ctx, serial, false)
	if err != nil {
		return nil, err
	}
	var matches []IOSAppInfo
	for _, app := range apps {
		lowID := strings.ToLower(app.BundleID)
		lowName := strings.ToLower(app.Name)
		if isNativeAgentBundle(app) ||
			strings.Contains(lowID, "webdriveragent") ||
			strings.HasSuffix(lowID, ".xctrunner") ||
			strings.Contains(lowName, "webdriveragent") {
			matches = append(matches, app)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return wdaMatchScore(matches[i]) > wdaMatchScore(matches[j])
	})
	return matches, nil
}

func isNativeAgentBundle(app IOSAppInfo) bool {
	lowID := strings.ToLower(app.BundleID)
	lowName := strings.ToLower(app.Name)
	return strings.Contains(lowID, "aerotestagentrunner") ||
		strings.Contains(lowID, "io.aerotest.agent") ||
		strings.Contains(lowName, "aerotestagent")
}

func wdaMatchScore(app IOSAppInfo) int {
	low := strings.ToLower(app.BundleID)
	score := 0
	if strings.Contains(low, "webdriveragentrunner") {
		score += 200
	} else if strings.Contains(low, "webdriveragent") {
		score += 150
	} else if isNativeAgentBundle(app) {
		score += 100
	}
	if strings.HasSuffix(low, ".xctrunner") {
		score += 30
	}
	return score
}

// InstallIPA uploads `localIPAPath` to PublicStaging via pure-Go AFC and installs it via installation_proxy.
func (c *USBMuxClient) InstallIPA(ctx context.Context, serial, localIPAPath string) error {
	f, err := os.Open(localIPAPath)
	if err != nil {
		return fmt.Errorf("ios InstallIPA open %s: %w", localIPAPath, err)
	}
	defer f.Close()

	afc, err := c.OpenAFC(ctx, serial)
	if err != nil {
		return fmt.Errorf("ios InstallIPA open AFC: %w", err)
	}
	defer afc.Close()

	_ = afc.MakeDir("PublicStaging")
	stagePath := fmt.Sprintf("PublicStaging/aerotest_%d.ipa", time.Now().UnixNano())
	if err := afc.WriteReader(stagePath, f); err != nil {
		return fmt.Errorf("ios InstallIPA upload via AFC: %w", err)
	}
	defer func() { _ = afc.RemovePath(stagePath) }()

	conn, err := c.DialService(ctx, serial, serviceInstallationProxy)
	if err != nil {
		return fmt.Errorf("ios InstallIPA dial installation_proxy: %w", err)
	}
	defer conn.Close()

	dl := time.Now().Add(3 * time.Minute)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	req := map[string]any{
		"Command":       "Install",
		"PackagePath":   stagePath,
		"ClientOptions": map[string]any{"PackageType": "Developer"},
	}
	if err := writePlistFrame(conn, req); err != nil {
		return fmt.Errorf("ios InstallIPA send command: %w", err)
	}
	for {
		resp, err := readPlistFrame(conn)
		if err != nil {
			return fmt.Errorf("ios InstallIPA read progress: %w", err)
		}
		if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
			desc := strings.TrimSpace(asString(resp["ErrorDescription"]))
			if desc != "" {
				return fmt.Errorf("ios InstallIPA failed: %s (%s)", errStr, desc)
			}
			return fmt.Errorf("ios InstallIPA failed: %s", errStr)
		}
		if strings.EqualFold(strings.TrimSpace(asString(resp["Status"])), "Complete") {
			return nil
		}
	}
}

// UninstallApp removes `bundleID` from `serial` via pure-Go installation_proxy.
func (c *USBMuxClient) UninstallApp(ctx context.Context, serial, bundleID string) error {
	conn, err := c.DialService(ctx, serial, serviceInstallationProxy)
	if err != nil {
		return err
	}
	defer conn.Close()

	dl := time.Now().Add(60 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	req := map[string]any{
		"Command":               "Uninstall",
		"ApplicationIdentifier": strings.TrimSpace(bundleID),
	}
	if err := writePlistFrame(conn, req); err != nil {
		return err
	}
	for {
		resp, err := readPlistFrame(conn)
		if err != nil {
			return err
		}
		if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
			return fmt.Errorf("ios UninstallApp(%s): %s", bundleID, errStr)
		}
		if strings.EqualFold(strings.TrimSpace(asString(resp["Status"])), "Complete") {
			return nil
		}
	}
}

// PushFile uploads a local file into the device's AFC Media `/Downloads` directory.
func (c *USBMuxClient) PushFile(ctx context.Context, serial, localPath, targetDir, fileName string) (protocol.FilePushResult, error) {
	info, err := os.Lstat(localPath)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	if !info.Mode().IsRegular() {
		return protocol.FilePushResult{}, fmt.Errorf("ios push file: localPath %q must be a regular non-symlink file", localPath)
	}
	f, err := os.Open(localPath)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	defer f.Close()

	afc, err := c.OpenAFC(ctx, serial)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	defer afc.Close()

	dir := strings.TrimSpace(targetDir)
	if dir == "" || strings.HasPrefix(dir, "/sdcard") {
		dir = "Downloads"
	}
	cleanDir, err := sanitizeAFCRemotePath(dir)
	if err != nil {
		return protocol.FilePushResult{}, fmt.Errorf("ios push file: invalid target dir %q: %w", targetDir, err)
	}
	dir = strings.TrimPrefix(cleanDir, "/")
	if dir == "" {
		dir = "Downloads"
	}
	if _, err := sanitizeAFCRemotePath(fileName); err != nil {
		return protocol.FilePushResult{}, fmt.Errorf("ios push file: invalid file name %q: %w", fileName, err)
	}
	_ = afc.MakeDir(dir)

	name := strings.TrimSpace(fileName)
	if name == "" {
		name = filepath.Base(localPath)
	}
	remotePath := path.Join(dir, name)
	if err := afc.WriteReader(remotePath, f); err != nil {
		return protocol.FilePushResult{}, err
	}
	return protocol.FilePushResult{
		RemotePath: "/" + remotePath,
		SizeBytes:  info.Size(),
	}, nil
}

// LookupMountedDDI returns true if a DeveloperDiskImage is already mounted on `serial`.
func (c *USBMuxClient) LookupMountedDDI(ctx context.Context, serial string) (bool, error) {
	conn, err := c.DialService(ctx, serial, serviceImageMounter)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	dl := time.Now().Add(10 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	resp, err := plistRPC(conn, map[string]any{
		"Command":   "LookupImage",
		"ImageType": "Developer",
	})
	if err != nil {
		return false, err
	}
	if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
		return false, fmt.Errorf("mobile_image_mounter LookupImage: %s", errStr)
	}
	if sigs, ok := resp["ImageSignature"].([]any); ok && len(sigs) > 0 {
		return true, nil
	}
	if sigBytes, ok := resp["ImageSignature"].([]byte); ok && len(sigBytes) > 0 {
		return true, nil
	}
	return false, nil
}

// MountDeveloperDiskImage mounts `dmgPath` + `sigPath` onto `serial` via pure-Go mobile_image_mounter.
// It is idempotent: if a Developer image is already mounted, it returns nil immediately.
func (c *USBMuxClient) MountDeveloperDiskImage(ctx context.Context, serial, dmgPath, sigPath string) error {
	if mounted, err := c.LookupMountedDDI(ctx, serial); err == nil && mounted {
		return nil
	}

	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		return fmt.Errorf("ios MountDDI read signature %s: %w", sigPath, err)
	}
	dmgInfo, err := os.Stat(dmgPath)
	if err != nil {
		return fmt.Errorf("ios MountDDI stat dmg %s: %w", dmgPath, err)
	}
	dmgFile, err := os.Open(dmgPath)
	if err != nil {
		return fmt.Errorf("ios MountDDI open dmg %s: %w", dmgPath, err)
	}
	defer dmgFile.Close()

	conn, err := c.DialService(ctx, serial, serviceImageMounter)
	if err != nil {
		return fmt.Errorf("ios MountDDI dial mobile_image_mounter: %w", err)
	}
	defer conn.Close()

	dl := time.Now().Add(2 * time.Minute)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	// Step 1: ReceiveBytes handshake
	ack, err := plistRPC(conn, map[string]any{
		"Command":        "ReceiveBytes",
		"ImageSignature": sigBytes,
		"ImageSize":      int(dmgInfo.Size()),
		"ImageType":      "Developer",
	})
	if err != nil {
		return fmt.Errorf("ios MountDDI ReceiveBytes: %w", err)
	}
	if errStr := strings.TrimSpace(asString(ack["Error"])); errStr != "" {
		return fmt.Errorf("ios MountDDI ReceiveBytes error: %s", errStr)
	}
	if status := strings.TrimSpace(asString(ack["Status"])); status != "ReceiveBytesAck" {
		return fmt.Errorf("ios MountDDI unexpected ReceiveBytes status %q", status)
	}

	// Step 2: Stream raw DMG bytes directly over the service connection
	if _, err := io.Copy(conn, dmgFile); err != nil {
		return fmt.Errorf("ios MountDDI upload dmg bytes: %w", err)
	}
	recvDone, err := readPlistFrame(conn)
	if err != nil {
		return fmt.Errorf("ios MountDDI wait upload complete: %w", err)
	}
	if errStr := strings.TrimSpace(asString(recvDone["Error"])); errStr != "" {
		return fmt.Errorf("ios MountDDI upload error: %s", errStr)
	}

	// Step 3: MountImage
	mountResp, err := plistRPC(conn, map[string]any{
		"Command":        "MountImage",
		"ImagePath":      "/private/var/mobile/Media/PublicStaging/staging.dimage",
		"ImageSignature": sigBytes,
		"ImageType":      "Developer",
	})
	if err != nil {
		return fmt.Errorf("ios MountDDI MountImage: %w", err)
	}
	if errStr := strings.TrimSpace(asString(mountResp["Error"])); errStr != "" {
		// Re-check if already mounted in race
		if mounted, _ := c.LookupMountedDDI(ctx, serial); mounted {
			return nil
		}
		return fmt.Errorf("ios MountDDI MountImage error: %s", errStr)
	}
	return nil
}

// OpenSyslogStream connects to com.apple.syslog_relay and streams newline-normalized device logs.
func (c *USBMuxClient) OpenSyslogStream(ctx context.Context, serial string) (io.ReadWriteCloser, error) {
	conn, err := c.DialService(ctx, serial, serviceSyslogRelay)
	if err != nil {
		return nil, err
	}
	return &syslogRelayStream{conn: conn}, nil
}

// DumpSyslog captures bounded recent iOS syslog lines over a short collection window.
func (c *USBMuxClient) DumpSyslog(ctx context.Context, serial string, maxLines int, window time.Duration) ([]string, error) {
	if maxLines <= 0 {
		maxLines = 200
	}
	if window <= 0 {
		window = 1200 * time.Millisecond
	}
	dCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	st, err := c.OpenSyslogStream(dCtx, serial)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	stopWatch := context.AfterFunc(dCtx, func() { _ = st.Close() })
	defer stopWatch()

	var buf bytes.Buffer
	tmp := make([]byte, 8192)
	for buf.Len() < 512*1024 {
		n, rErr := st.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rErr != nil {
			break
		}
	}
	rawLines := strings.Split(buf.String(), "\n")
	lines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		trimmed := strings.TrimRight(ln, "\r")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		lines = append(lines, trimmed)
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

type syslogRelayStream struct {
	conn net.Conn
}

func (s *syslogRelayStream) Read(p []byte) (int, error) {
	n, err := s.conn.Read(p)
	if n > 0 {
		// Apple syslog_relay delimits records with NUL bytes; strip NULs cleanly for line consumers.
		out := p[:0]
		for _, b := range p[:n] {
			if b != 0 {
				out = append(out, b)
			}
		}
		n = len(out)
	}
	return n, err
}

func (s *syslogRelayStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *syslogRelayStream) Close() error                { return s.conn.Close() }

// afcClient speaks Apple File Conduit (CFA6LPAA) over com.apple.afc or com.apple.mobile.house_arrest.
type afcClient struct {
	conn   net.Conn
	mu     sync.Mutex
	pktNum atomic.Uint64
}

// OpenAFC connects to com.apple.afc on `serial`.
func (c *USBMuxClient) OpenAFC(ctx context.Context, serial string) (*afcClient, error) {
	conn, err := c.DialService(ctx, serial, serviceAFC)
	if err != nil {
		return nil, err
	}
	return &afcClient{conn: conn}, nil
}

// OpenHouseArrestContainer connects to com.apple.mobile.house_arrest and vends `bundleID`'s sandbox container via AFC.
func (c *USBMuxClient) OpenHouseArrestContainer(ctx context.Context, serial, bundleID string) (*afcClient, error) {
	conn, err := c.DialService(ctx, serial, serviceHouseArrest)
	if err != nil {
		return nil, err
	}
	dl := time.Now().Add(10 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	resp, err := plistRPC(conn, map[string]any{
		"Command":    "VendContainer",
		"Identifier": strings.TrimSpace(bundleID),
	})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("house_arrest VendContainer(%s): %w", bundleID, err)
	}
	if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
		_ = conn.Close()
		return nil, fmt.Errorf("house_arrest VendContainer(%s) error: %s", bundleID, errStr)
	}
	_ = conn.SetDeadline(time.Time{})
	return &afcClient{conn: conn}, nil
}

func (a *afcClient) Close() error {
	if a == nil || a.conn == nil {
		return nil
	}
	return a.conn.Close()
}

func (a *afcClient) sendPacket(op uint64, headerData, payload []byte) (uint64, []byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	num := a.pktNum.Add(1)
	thisLen := uint64(afcHeaderSize + len(headerData))
	entireLen := thisLen + uint64(len(payload))

	var hdr [afcHeaderSize]byte
	copy(hdr[0:8], afcMagic)
	binary.LittleEndian.PutUint64(hdr[8:16], entireLen)
	binary.LittleEndian.PutUint64(hdr[16:24], thisLen)
	binary.LittleEndian.PutUint64(hdr[24:32], num)
	binary.LittleEndian.PutUint64(hdr[32:40], op)

	_ = a.conn.SetDeadline(time.Now().Add(30 * time.Second))
	defer func() { _ = a.conn.SetDeadline(time.Time{}) }()

	if err := writeAll(a.conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	if len(headerData) > 0 {
		if err := writeAll(a.conn, headerData); err != nil {
			return 0, nil, err
		}
	}
	if len(payload) > 0 {
		if err := writeAll(a.conn, payload); err != nil {
			return 0, nil, err
		}
	}

	var respHdr [afcHeaderSize]byte
	if _, err := io.ReadFull(a.conn, respHdr[:]); err != nil {
		return 0, nil, fmt.Errorf("afc read header: %w", err)
	}
	if string(respHdr[0:8]) != afcMagic {
		return 0, nil, fmt.Errorf("afc bad magic %q", string(respHdr[0:8]))
	}
	respEntire := binary.LittleEndian.Uint64(respHdr[8:16])
	respOp := binary.LittleEndian.Uint64(respHdr[32:40])
	if respEntire < afcHeaderSize || respEntire > 64<<20 {
		return 0, nil, fmt.Errorf("afc invalid response length %d", respEntire)
	}
	bodyLen := int(respEntire - afcHeaderSize)
	body := make([]byte, bodyLen)
	if bodyLen > 0 {
		if _, err := io.ReadFull(a.conn, body); err != nil {
			return 0, nil, fmt.Errorf("afc read body: %w", err)
		}
	}
	if respOp == afcOpStatus && len(body) >= 8 {
		code := binary.LittleEndian.Uint64(body[:8])
		if code != 0 {
			return respOp, body, fmt.Errorf("afc status error %d", code)
		}
	}
	return respOp, body, nil
}

func (a *afcClient) MakeDir(dir string) error {
	_, _, err := a.sendPacket(afcOpMakeDir, append([]byte(dir), 0), nil)
	return err
}

func (a *afcClient) RemovePath(p string) error {
	_, _, err := a.sendPacket(afcOpRemovePath, append([]byte(p), 0), nil)
	return err
}

func (a *afcClient) ReadDir(dir string) ([]string, error) {
	op, body, err := a.sendPacket(afcOpReadDir, append([]byte(dir), 0), nil)
	if err != nil {
		return nil, err
	}
	if op != afcOpData {
		return nil, fmt.Errorf("afc ReadDir(%s): unexpected op %d", dir, op)
	}
	parts := bytes.Split(body, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s := string(p)
		if s == "" || s == "." || s == ".." {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (a *afcClient) WriteBytes(remotePath string, data []byte) error {
	return a.WriteReader(remotePath, bytes.NewReader(data))
}

func (a *afcClient) WriteReader(remotePath string, r io.Reader) error {
	var openData bytes.Buffer
	_ = binary.Write(&openData, binary.LittleEndian, uint64(afcModeWr))
	openData.WriteString(remotePath)
	openData.WriteByte(0)

	op, body, err := a.sendPacket(afcOpFileRefOpen, openData.Bytes(), nil)
	if err != nil {
		return fmt.Errorf("afc open %s: %w", remotePath, err)
	}
	if op != afcOpFileRefOpenRes || len(body) < 8 {
		return fmt.Errorf("afc open %s: unexpected op %d", remotePath, op)
	}
	handle := binary.LittleEndian.Uint64(body[:8])
	defer func() {
		var closeBuf [8]byte
		binary.LittleEndian.PutUint64(closeBuf[:], handle)
		_, _, _ = a.sendPacket(afcOpFileRefClose, closeBuf[:], nil)
	}()

	var handleBuf [8]byte
	binary.LittleEndian.PutUint64(handleBuf[:], handle)
	chunk := make([]byte, afcMaxChunkBytes)
	for {
		n, rErr := r.Read(chunk)
		if n > 0 {
			if _, _, wErr := a.sendPacket(afcOpFileRefWrite, handleBuf[:], chunk[:n]); wErr != nil {
				return fmt.Errorf("afc write %s: %w", remotePath, wErr)
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return rErr
		}
	}
	return nil
}

func writePlistFrame(w io.Writer, dict map[string]any) error {
	payload, err := EncodeXMLPlist(dict)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if err := writeAll(w, hdr[:]); err != nil {
		return err
	}
	return writeAll(w, payload)
}

func readPlistFrame(r io.Reader) (map[string]any, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > 16<<20 {
		return nil, fmt.Errorf("plist frame invalid length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return DecodePlist(buf)
}

func plistRPC(conn net.Conn, req map[string]any) (map[string]any, error) {
	if err := writePlistFrame(conn, req); err != nil {
		return nil, err
	}
	return readPlistFrame(conn)
}

package ios

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	defaultDDIDownloadTimeout = 5 * time.Minute
	maxDDIDownloadBytes       = 512 << 20 // 512 MiB safety cap
	defaultDDIMirrorBase      = "https://raw.githubusercontent.com/doronz88/DeveloperDiskImage/main/DeveloperDiskImages"
)

var safeDDIVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9A-Za-z_-]+)*$`)

// DDIConfig configures the on-demand iOS DeveloperDiskImage (DDI) resolver and cache manager.
type DDIConfig struct {
	HomeDir          string
	XcodeAppPath     string
	HTTPClient       *http.Client
	CoreDeviceProber func(ctx context.Context) bool
}

// DDIManager resolves Xcode / CoreDevice DDI availability and manages on-demand DDI caching
// under ~/.aerotest/ddi/<version>/ with SHA-256 verification.
type DDIManager struct {
	cacheRoot        string
	xcodeAppPath     string
	httpClient       *http.Client
	coreDeviceProber func(ctx context.Context) bool
}

// NewDDIManager constructs a DDIManager rooted at ~/.aerotest/ddi.
func NewDDIManager(cfg DDIConfig) *DDIManager {
	home := strings.TrimSpace(cfg.HomeDir)
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		home = os.TempDir()
	}
	xcodePath := strings.TrimSpace(cfg.XcodeAppPath)
	if xcodePath == "" {
		xcodePath = "/Applications/Xcode.app"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Transport:     newSSRFSafeTransport(),
			Timeout:       defaultDDIDownloadTimeout,
			CheckRedirect: ssrfSafeCheckRedirect,
		}
	}
	prober := cfg.CoreDeviceProber
	if prober == nil {
		prober = defaultCoreDeviceProber
	}
	return &DDIManager{
		cacheRoot:        filepath.Join(home, ".aerotest", "ddi"),
		xcodeAppPath:     xcodePath,
		httpClient:       hc,
		coreDeviceProber: prober,
	}
}

// CacheRoot returns the base directory (`~/.aerotest/ddi`) used for cached DDIs.
func (m *DDIManager) CacheRoot() string {
	return m.cacheRoot
}

func defaultCoreDeviceProber(ctx context.Context) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	xcrunBin, err := ResolveBinary("xcrun")
	if err != nil {
		xcrunBin = "xcrun"
	}
	cmd := exec.CommandContext(pCtx, xcrunBin, "devicectl", "--version")
	return cmd.Run() == nil
}

// CheckStatus inspects local ~/.aerotest/ddi/<version>, Xcode iOS DeviceSupport, and macOS CoreDevice DDI readiness.
func (m *DDIManager) CheckStatus(ctx context.Context, serial string, productVersion string) protocol.IOSDDIStatus {
	ver := strings.TrimSpace(productVersion)
	majMin := majorMinorVersion(ver)
	major := parseMajorVersion(ver)

	status := protocol.IOSDDIStatus{
		Serial:         strings.TrimSpace(serial),
		ProductVersion: ver,
	}

	// 1. Check ~/.aerotest/ddi/<version> or ~/.aerotest/ddi/<major.minor>
	for _, candidate := range uniqueNonEmpty(ver, majMin) {
		if !safeDDIVersionPattern.MatchString(candidate) {
			continue
		}
		dir := filepath.Join(m.cacheRoot, candidate)
		if ddiPath, ok := findDDIImageInDir(dir); ok {
			status.Ready = true
			status.Source = "aerotest_cache"
			status.Path = ddiPath
			status.Message = "DeveloperDiskImage cached in ~/.aerotest/ddi"
			return status
		}
	}

	// 2. Check Xcode bundled iPhoneOS.platform/DeviceSupport/<major.minor>*
	devSupportDir := filepath.Join(m.xcodeAppPath, "Contents", "Developer", "Platforms", "iPhoneOS.platform", "DeviceSupport")
	if ddiPath, ok := findXcodeDeviceSupportDDI(devSupportDir, ver, majMin, major); ok {
		status.Ready = true
		status.Source = "xcode_device_support"
		status.Path = ddiPath
		status.Message = "DeveloperDiskImage resolved from local Xcode DeviceSupport"
		return status
	}

	// 3. For iOS 17+, check CoreDevice (`xcrun devicectl`) & personalized DDI directories
	if major >= 17 || ver == "" {
		if m.coreDeviceProber != nil && m.coreDeviceProber(ctx) {
			status.Ready = true
			status.CoreDevice = true
			status.Source = "coredevice"
			status.Message = "macOS CoreDevice (devicectl) available for iOS 17+ personalized DDI"
			return status
		}
	}

	status.Ready = false
	if ver != "" {
		status.Message = fmt.Sprintf("DeveloperDiskImage for iOS %s not cached; provide downloadUrl+sha256 or install Xcode DeviceSupport", ver)
	} else {
		status.Message = "DeveloperDiskImage not found locally"
	}
	return status
}

// ValidateDDIDownloadURL validates an on-demand DDI download URL and blocks link-local / metadata SSRF targets.
func ValidateDDIDownloadURL(rawURL string) error {
	_, err := protocol.ValidateCustomEndpointURL(rawURL)
	if err != nil {
		return fmt.Errorf("ddi: invalid downloadUrl: %w", err)
	}
	return nil
}

// EnsureDDI downloads a DDI .dmg or .zip bundle on demand into ~/.aerotest/ddi/<version>/
// and enforces strict SHA-256 verification before atomic installation.
func (m *DDIManager) EnsureDDI(ctx context.Context, version string, downloadURL string, expectedSHA256 string) (string, error) {
	ver := strings.TrimSpace(version)
	if !safeDDIVersionPattern.MatchString(ver) {
		return "", fmt.Errorf("ddi: invalid iOS version identifier %q", version)
	}
	downloadURL = strings.TrimSpace(downloadURL)
	if downloadURL == "" {
		return "", errors.New("ddi: downloadUrl is required")
	}
	if err := ValidateDDIDownloadURL(downloadURL); err != nil {
		return "", err
	}
	wantHash := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if wantHash == "" {
		return "", errors.New("ddi: expected sha256 checksum is required for verified DDI download")
	}
	if len(wantHash) != 64 {
		return "", fmt.Errorf("ddi: invalid sha256 hex digest length (%d)", len(wantHash))
	}

	targetDir := filepath.Join(m.cacheRoot, ver)
	if existing, ok := findDDIImageInDir(targetDir); ok {
		if wantHash != "" {
			if okHash, _ := fileMatchesSHA256(existing, wantHash); okHash {
				return existing, nil
			}
		}
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", fmt.Errorf("ddi: create cache dir: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("ddi: create request: %w", err)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("ddi: download %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ddi: download %s returned HTTP %d", downloadURL, resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(targetDir, ".ddi-download-*")
	if err != nil {
		return "", fmt.Errorf("ddi: create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxDDIDownloadBytes+1)
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	if err != nil {
		return "", fmt.Errorf("ddi: stream download: %w", err)
	}
	if written > maxDDIDownloadBytes {
		return "", errors.New("ddi: downloaded artifact exceeds 512 MiB limit")
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("ddi: flush temp file: %w", err)
	}

	gotHash := hex.EncodeToString(hasher.Sum(nil))
	if gotHash != wantHash {
		return "", fmt.Errorf("ddi: sha256 mismatch (got %s, want %s)", gotHash, wantHash)
	}

	isZip, err := hasZipMagic(tmpPath)
	if err != nil {
		return "", err
	}
	if isZip {
		if err := extractDDIZip(tmpPath, targetDir); err != nil {
			return "", err
		}
		if ddiPath, ok := findDDIImageInDir(targetDir); ok {
			return ddiPath, nil
		}
		return "", errors.New("ddi: extracted zip archive did not contain DeveloperDiskImage.dmg or BuildManifest.plist")
	}

	finalDMG := filepath.Join(targetDir, "DeveloperDiskImage.dmg")
	if err := os.Rename(tmpPath, finalDMG); err != nil {
		return "", fmt.Errorf("ddi: install DeveloperDiskImage.dmg: %w", err)
	}
	return finalDMG, nil
}

// EnsureCompatibleDDI resolves a matching DeveloperDiskImage.dmg + .signature pair for iOS <= 16.
// Search order:
//  1. Local cache (~/.aerotest/ddi/<ver> or <major.minor>)
//  2. Local Xcode DeviceSupport (if Xcode happens to be installed)
//  3. Automatic download from AERO_IOS_DDI_MIRROR_BASE / AEROTEST_DDI_MIRROR_BASE (default: doronz88/DeveloperDiskImage) into ~/.aerotest/ddi/<major.minor>/
func (m *DDIManager) EnsureCompatibleDDI(ctx context.Context, productVersion string, logf func(string, ...any)) (dmgPath string, sigPath string, err error) {
	ver := strings.TrimSpace(productVersion)
	majMin := majorMinorVersion(ver)
	major := parseMajorVersion(ver)

	// 1. Check local cache first (exact, major.minor, or compatible fallback in same major)
	for _, cand := range uniqueNonEmpty(ver, majMin) {
		if !safeDDIVersionPattern.MatchString(cand) {
			continue
		}
		if dmg, sig, ok := findDDIPairInDir(filepath.Join(m.cacheRoot, cand)); ok {
			return dmg, sig, nil
		}
	}

	// 2. Check local Xcode DeviceSupport if present
	devSupportDir := filepath.Join(m.xcodeAppPath, "Contents", "Developer", "Platforms", "iPhoneOS.platform", "DeviceSupport")
	if dmg, ok := findXcodeDeviceSupportDDI(devSupportDir, ver, majMin, major); ok {
		sig := dmg + ".signature"
		if st, sErr := os.Stat(sig); sErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return dmg, sig, nil
		}
	}

	// 3. Auto-download from configured mirror (supports iOS 11.4 – 16.7)
	if majMin == "" || !safeDDIVersionPattern.MatchString(majMin) {
		return "", "", fmt.Errorf("ddi: cannot determine iOS major.minor version from %q", productVersion)
	}
	var mirrorBase string
	for _, envKey := range []string{"AERO_IOS_DDI_MIRROR_BASE", "AEROTEST_DDI_MIRROR_BASE"} {
		if v := strings.TrimRight(strings.TrimSpace(os.Getenv(envKey)), "/"); v != "" {
			mirrorBase = v
			break
		}
	}
	if mirrorBase == "" {
		mirrorBase = defaultDDIMirrorBase
	}
	if err := ValidateDDIDownloadURL(mirrorBase); err != nil {
		return "", "", fmt.Errorf("ddi: invalid mirror base %q: %w", mirrorBase, err)
	}

	candidates := ddiVersionCandidates(majMin)
	targetDir := filepath.Join(m.cacheRoot, majMin)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", "", fmt.Errorf("ddi: create cache dir: %w", err)
	}

	var lastErr error
	for _, relVer := range candidates {
		dmgURL := fmt.Sprintf("%s/%s/DeveloperDiskImage.dmg", mirrorBase, relVer)
		sigURL := fmt.Sprintf("%s/%s/DeveloperDiskImage.dmg.signature", mirrorBase, relVer)
		if logf != nil {
			logf("Downloading DeveloperDiskImage for iOS %s (mirror version %s)...", majMin, relVer)
		}
		sigDst := filepath.Join(targetDir, "DeveloperDiskImage.dmg.signature")
		if err := m.downloadFileAtomic(ctx, sigURL, sigDst, 1<<20); err != nil {
			lastErr = err
			continue
		}
		dmgDst := filepath.Join(targetDir, "DeveloperDiskImage.dmg")
		if err := m.downloadFileAtomic(ctx, dmgURL, dmgDst, maxDDIDownloadBytes); err != nil {
			_ = os.Remove(sigDst)
			lastErr = err
			continue
		}
		return dmgDst, sigDst, nil
	}

	if lastErr != nil {
		return "", "", fmt.Errorf("ddi: automatic download for iOS %s failed: %w", majMin, lastErr)
	}
	return "", "", fmt.Errorf("ddi: no compatible DeveloperDiskImage found for iOS %s", majMin)
}

func findDDIPairInDir(dir string) (string, string, bool) {
	dmg := filepath.Join(dir, "DeveloperDiskImage.dmg")
	sig := filepath.Join(dir, "DeveloperDiskImage.dmg.signature")
	st1, err1 := os.Stat(dmg)
	st2, err2 := os.Stat(sig)
	if err1 == nil && st1.Mode().IsRegular() && st1.Size() > 0 &&
		err2 == nil && st2.Mode().IsRegular() && st2.Size() > 0 {
		return dmg, sig, true
	}
	return "", "", false
}

func ddiVersionCandidates(majMin string) []string {
	cands := []string{majMin}
	// Known Apple point-release DDI compatibility aliases (e.g. 15.8 <-> 15.7/15.5, 16.7 <-> 16.6)
	fallbacks := map[string][]string{
		"15.8": {"15.7", "15.5"},
		"15.7": {"15.5"},
		"16.7": {"16.6", "16.5"},
		"16.6": {"16.5"},
		"14.8": {"14.7", "14.5"},
		"13.7": {"13.6", "13.5"},
		"12.5": {"12.4"},
	}
	if extra, ok := fallbacks[majMin]; ok {
		cands = append(cands, extra...)
	}
	return uniqueNonEmpty(cands...)
}

func (m *DDIManager) downloadFileAtomic(ctx context.Context, rawURL, dstPath string, maxBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d for %s", resp.StatusCode, rawURL)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".ddi-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("empty download from %s", rawURL)
	}
	if n > maxBytes {
		return fmt.Errorf("download from %s exceeded %d bytes", rawURL, maxBytes)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dstPath)
}

func findDDIImageInDir(dir string) (string, bool) {
	for _, name := range []string{"DeveloperDiskImage.dmg", "Image.dmg", "BuildManifest.plist"} {
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return cand, true
		}
	}
	return "", false
}

func findXcodeDeviceSupportDDI(devSupportDir, exactVer, majMin string, major int) (string, bool) {
	entries, err := os.ReadDir(devSupportDir)
	if err != nil {
		return "", false
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))

	// Pass 1: exact or major.minor prefix match (e.g. "15.8" or "15.8 (19H390)" for "15.8.7")
	for _, name := range dirs {
		if exactVer != "" && (name == exactVer || strings.HasPrefix(name, exactVer+" ")) {
			if p, ok := findDDIImageInDir(filepath.Join(devSupportDir, name)); ok {
				return p, true
			}
		}
		if majMin != "" && (name == majMin || strings.HasPrefix(name, majMin+" ") || strings.HasPrefix(name, majMin+".")) {
			if p, ok := findDDIImageInDir(filepath.Join(devSupportDir, name)); ok {
				return p, true
			}
		}
	}

	// Pass 2: same major version fallback (e.g. Xcode bundles 15.7 DDI which mounts on 15.8.x)
	if major > 0 {
		majPrefix := fmt.Sprintf("%d.", major)
		for _, name := range dirs {
			if strings.HasPrefix(name, majPrefix) {
				if p, ok := findDDIImageInDir(filepath.Join(devSupportDir, name)); ok {
					return p, true
				}
			}
		}
	}
	return "", false
}

func majorMinorVersion(ver string) string {
	parts := strings.Split(strings.TrimSpace(ver), ".")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return parts[0] + "." + parts[1]
	}
	return strings.TrimSpace(ver)
}

func uniqueNonEmpty(vals ...string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func hasZipMagic(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var hdr [4]byte
	n, _ := io.ReadFull(f, hdr[:])
	return n == 4 && hdr[0] == 'P' && hdr[1] == 'K' && hdr[2] == 0x03 && hdr[3] == 0x04, nil
}

func fileMatchesSHA256(path, wantHex string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == wantHex, nil
}

func extractDDIZip(zipPath, targetDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("ddi: open zip: %w", err)
	}
	defer zr.Close()

	allowedBase := map[string]bool{
		"DeveloperDiskImage.dmg":           true,
		"DeveloperDiskImage.dmg.signature": true,
		"Image.dmg":                        true,
		"BuildManifest.plist":              true,
		"Restore.plist":                    true,
	}

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(zf.Name)
		if !allowedBase[base] {
			continue
		}
		dstPath := filepath.Join(targetDir, base)
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		tmpOut, err := os.CreateTemp(targetDir, ".extract-*")
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, copyErr := io.Copy(tmpOut, io.LimitReader(rc, maxDDIDownloadBytes))
		_ = rc.Close()
		closeErr := tmpOut.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmpOut.Name())
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
		if err := os.Rename(tmpOut.Name(), dstPath); err != nil {
			_ = os.Remove(tmpOut.Name())
			return err
		}
	}
	return nil
}

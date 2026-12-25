package ios

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

const (
	defaultWDALaunchInitialWait             = 4 * time.Second
	defaultWDALaunchPollInterval            = 250 * time.Millisecond
	defaultWDALogRingMaxLines               = 80
	defaultWDALogMaxLineChars               = 512
	defaultRecommendedWDAProjectDisplayPath = "~/.aerotest/WebDriverAgent/WebDriverAgent.xcodeproj"
)

var safeIOSUDIDPattern = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,127}$`)

// ManagedProcess abstracts a spawned background process (satisfied directly by *exec.Cmd).
type ManagedProcess interface {
	Wait() error
}

// CommandStarterFunc spawns a background command with discrete argv arguments (never via a shell),
// writing combined stdout/stderr to output and terminating when ctx is canceled.
type CommandStarterFunc func(ctx context.Context, binary string, args []string, output io.Writer) (ManagedProcess, error)

// CommandRunnerFunc executes a discrete one-shot command (never via a shell) and returns combined stdout/stderr.
type CommandRunnerFunc func(ctx context.Context, binary string, args []string) ([]byte, error)

// WDALauncherConfig configures the managed WebDriverAgent launcher
// (pure-Go zero-Xcode DTX first, macOS xcrun devicectl second for iOS 17+/DTX-incompatible devices, macOS xcodebuild fallback).
type WDALauncherConfig struct {
	HomeDir                string
	UserHomeDir            string
	HostOS                 string
	USBMux                 *USBMuxClient
	DDIManager             *DDIManager
	RSDRegistry            *RSDTunnelRegistry
	LookPath               func(file string) (string, error)
	CommandStarter         CommandStarterFunc
	CommandRunner          CommandRunnerFunc
	RunnerBundleID         string
	DeviceMajorVersionFunc func(ctx context.Context, serial string) int
	DiscoverRunnerFunc     func(ctx context.Context, serial string) string
	PureGoLauncher         func(ctx context.Context, opts PureGoWDALaunchOptions) (*PureGoWDASession, error)
	InitialWait            time.Duration
	PollInterval           time.Duration
	MaxLogLines            int
	MaxLogLineChars        int
}

// LauncherInspection reports host xcodebuild capability, resolved WDA project path,
// managed runner status, copy-pasteable fallback command, and recent logs for a device UDID.
type LauncherInspection struct {
	HostOS         string
	XcodeAvailable bool
	WDAProjectPath string
	ManagedRunning bool
	RecommendedCmd string
	RecentLogs     []string
}

// ValidateIOSUDID strictly validates an iOS device UDID against a flag-safe character allowlist.
func ValidateIOSUDID(serial string) error {
	s := strings.TrimSpace(serial)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || !safeIOSUDIDPattern.MatchString(s) {
		return fmt.Errorf("wda: invalid iOS device UDID %q", serial)
	}
	return nil
}

func resolveRunnerSchemeForProject(projectPath string) string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(projectPath)))
	if strings.Contains(base, "aerotestagent") {
		return "AeroTestAgentRunner"
	}
	return "WebDriverAgentRunner"
}

// BuildRecommendedXcodebuildCommand formats a clean, shell-safe xcodebuild command string for manual or guided execution.
func BuildRecommendedXcodebuildCommand(serial string, projectPath string, mjpegPort int) string {
	port := mjpegPort
	if port <= 0 || port > 65535 {
		port = DefaultWDAMJPEGPort
	}
	displayProj := strings.TrimSpace(projectPath)
	if displayProj == "" {
		displayProj = defaultRecommendedWDAProjectDisplayPath
	}
	udid := strings.TrimSpace(serial)
	if ValidateIOSUDID(udid) != nil {
		udid = "<DEVICE_UDID>"
	}
	scheme := resolveRunnerSchemeForProject(displayProj)
	return fmt.Sprintf(
		`xcodebuild -project "%s" -scheme %s -destination "id=%s" USE_PORT=%d MJPEG_SERVER_PORT=%d test`,
		escapeShellDoubleQuoted(displayProj),
		scheme,
		udid,
		DefaultWDAPort,
		port,
	)
}

func escapeShellDoubleQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\r', '\n':
			continue
		case '\\', '"', '$', '`':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// WDALauncher manages background WebDriverAgentRunner sessions per iOS UDID
// (pure-Go DTX zero-Xcode primary, macOS xcrun devicectl secondary, xcodebuild fallback).
type WDALauncher struct {
	homeDir              string
	userHomeDir          string
	configuredOS         string
	usbmux               *USBMuxClient
	ddiManager           *DDIManager
	rsdRegistry          *RSDTunnelRegistry
	lookPath             func(file string) (string, error)
	commandStarter       CommandStarterFunc
	commandRunner        CommandRunnerFunc
	runnerBundleID       string
	deviceMajorVersionFn func(ctx context.Context, serial string) int
	discoverRunnerFn     func(ctx context.Context, serial string) string
	pureGoLauncher       func(ctx context.Context, opts PureGoWDALaunchOptions) (*PureGoWDASession, error)
	initialWait          time.Duration
	pollInterval         time.Duration
	maxLogLines          int
	maxLogLineChars      int

	mu       sync.Mutex
	closed   bool
	starting map[string]bool
	entries  map[string]*managedWDAEntry
}

type managedWDAEntry struct {
	serial      string
	projectPath string
	mjpegPort   int
	cancel      context.CancelFunc
	done        chan struct{}
	logs        *logRingBuffer

	mu      sync.Mutex
	running bool
	exitErr error
}

func (e *managedWDAEntry) isRunning() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

func (e *managedWDAEntry) setExited(err error) {
	e.mu.Lock()
	e.running = false
	e.exitErr = err
	e.mu.Unlock()
}

func (e *managedWDAEntry) getExitErr() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.exitErr
}

// NewWDALauncher creates a managed macOS xcodebuild WDA launcher.
func NewWDALauncher(cfg WDALauncherConfig) *WDALauncher {
	userHome := strings.TrimSpace(cfg.UserHomeDir)
	if userHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			userHome = strings.TrimSpace(h)
		}
	}

	homeDir := strings.TrimSpace(cfg.HomeDir)
	if homeDir == "" {
		for _, envKey := range []string{"AERO_IOS_HOME", "AEROTEST_HOME"} {
			if envHome := strings.TrimSpace(os.Getenv(envKey)); envHome != "" {
				homeDir = envHome
				break
			}
		}
		if homeDir == "" && userHome != "" {
			homeDir = filepath.Join(userHome, ".aerotest")
		}
	}

	hostOS := strings.TrimSpace(cfg.HostOS)
	if hostOS == "" {
		hostOS = runtime.GOOS
	}

	lookPathFn := cfg.LookPath
	if lookPathFn == nil {
		lookPathFn = ResolveBinary
	}

	starterFn := cfg.CommandStarter
	if starterFn == nil {
		starterFn = defaultXcodebuildStarter
	}

	runnerFn := cfg.CommandRunner
	if runnerFn == nil {
		runnerFn = defaultCommandRunner
	}

	initialWait := cfg.InitialWait
	if initialWait <= 0 {
		initialWait = defaultWDALaunchInitialWait
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultWDALaunchPollInterval
	}
	maxLines := cfg.MaxLogLines
	if maxLines <= 0 {
		maxLines = defaultWDALogRingMaxLines
	}
	maxChars := cfg.MaxLogLineChars
	if maxChars <= 0 {
		maxChars = defaultWDALogMaxLineChars
	}

	return &WDALauncher{
		homeDir:              homeDir,
		userHomeDir:          userHome,
		configuredOS:         hostOS,
		usbmux:               cfg.USBMux,
		ddiManager:           cfg.DDIManager,
		rsdRegistry:          cfg.RSDRegistry,
		lookPath:             lookPathFn,
		commandStarter:       starterFn,
		commandRunner:        runnerFn,
		runnerBundleID:       strings.TrimSpace(cfg.RunnerBundleID),
		deviceMajorVersionFn: cfg.DeviceMajorVersionFunc,
		discoverRunnerFn:     cfg.DiscoverRunnerFunc,
		pureGoLauncher:       cfg.PureGoLauncher,
		initialWait:          initialWait,
		pollInterval:         pollInterval,
		maxLogLines:          maxLines,
		maxLogLineChars:      maxChars,
		starting:             make(map[string]bool),
		entries:              make(map[string]*managedWDAEntry),
	}
}

// HasPureGoRunner reports whether pure-Go zero-Xcode DTX launching is configured on this launcher.
func (l *WDALauncher) HasPureGoRunner() bool {
	return l != nil && l.usbmux != nil
}

func defaultXcodebuildStarter(ctx context.Context, binary string, args []string, output io.Writer) (ManagedProcess, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func defaultCommandRunner(ctx context.Context, binary string, args []string) ([]byte, error) {
	return exec.CommandContext(ctx, binary, args...).CombinedOutput()
}

func normalizeUDIDKey(serial string) string {
	return strings.ToLower(strings.TrimSpace(serial))
}

func (l *WDALauncher) resolveXcodebuildBinary() (string, bool) {
	if l.configuredOS != "darwin" || l.lookPath == nil {
		return "", false
	}
	bin, err := l.lookPath("xcodebuild")
	if err != nil || strings.TrimSpace(bin) == "" {
		return "", false
	}
	return bin, true
}

func (l *WDALauncher) resolveXcrunBinary() (string, bool) {
	if l.configuredOS != "darwin" || l.lookPath == nil {
		return "", false
	}
	bin, err := l.lookPath("xcrun")
	if err != nil || strings.TrimSpace(bin) == "" {
		return "", false
	}
	return bin, true
}

func (l *WDALauncher) expandTilde(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || l.userHomeDir == "" {
		return trimmed
	}
	if trimmed == "~" {
		return l.userHomeDir
	}
	if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return filepath.Join(l.userHomeDir, trimmed[2:])
	}
	return trimmed
}

// ValidateExplicitProjectPath validates an explicitly requested WebDriverAgent.xcodeproj directory path.
func (l *WDALauncher) ValidateExplicitProjectPath(rawPath string) (string, error) {
	expanded := l.expandTilde(rawPath)
	if expanded == "" {
		return "", errors.New("wda: projectPath must not be empty")
	}
	if strings.HasPrefix(expanded, "-") {
		return "", fmt.Errorf("wda: invalid projectPath %q", rawPath)
	}
	if !filepath.IsAbs(expanded) {
		return "", fmt.Errorf("wda: projectPath %q must be an absolute path", rawPath)
	}
	cleaned := filepath.Clean(expanded)
	if err := validateXcodeprojBundle(cleaned); err != nil {
		return "", err
	}
	return cleaned, nil
}

func validateXcodeprojBundle(cleanedPath string) error {
	if cleanedPath == "" || strings.HasPrefix(cleanedPath, "-") || !filepath.IsAbs(cleanedPath) {
		return fmt.Errorf("wda: invalid xcodeproj path %q", cleanedPath)
	}
	base := filepath.Base(cleanedPath)
	if !strings.HasSuffix(base, ".xcodeproj") || base == ".xcodeproj" {
		return fmt.Errorf("wda: projectPath %q must end with .xcodeproj", cleanedPath)
	}
	info, err := os.Stat(cleanedPath)
	if err != nil {
		return fmt.Errorf("wda: xcodeproj directory %q not found: %w", cleanedPath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("wda: xcodeproj path %q is not a directory", cleanedPath)
	}
	pbxPath := filepath.Join(cleanedPath, "project.pbxproj")
	pbxInfo, err := os.Stat(pbxPath)
	if err != nil || pbxInfo.IsDir() {
		return fmt.Errorf("wda: xcodeproj bundle %q is missing project.pbxproj", cleanedPath)
	}
	return nil
}

func (l *WDALauncher) discoverProjectPath() string {
	var rawCandidates []string
	for _, envKey := range []string{"AERO_IOS_AGENT_PROJECT_PATH", "AEROTEST_IOS_AGENT_PROJECT_PATH", "AERO_IOS_WDA_PROJECT_PATH", "AEROTEST_WDA_PROJECT_PATH"} {
		if envPath := strings.TrimSpace(os.Getenv(envKey)); envPath != "" {
			rawCandidates = append(rawCandidates, envPath)
		}
	}
	if l.homeDir != "" {
		rawCandidates = append(rawCandidates,
			filepath.Join(l.homeDir, "AeroTestAgent", "AeroTestAgent.xcodeproj"),
			filepath.Join(l.homeDir, "WebDriverAgent", "WebDriverAgent.xcodeproj"),
		)
		if filepath.Base(l.homeDir) != ".aerotest" {
			rawCandidates = append(rawCandidates,
				filepath.Join(l.homeDir, ".aerotest", "AeroTestAgent", "AeroTestAgent.xcodeproj"),
				filepath.Join(l.homeDir, ".aerotest", "WebDriverAgent", "WebDriverAgent.xcodeproj"),
			)
		}
	}
	if l.userHomeDir != "" {
		rawCandidates = append(
			rawCandidates,
			filepath.Join(l.userHomeDir, ".aerotest", "AeroTestAgent", "AeroTestAgent.xcodeproj"),
			filepath.Join(l.userHomeDir, ".aerotest", "WebDriverAgent", "WebDriverAgent.xcodeproj"),
			filepath.Join(l.userHomeDir, "WebDriverAgent", "WebDriverAgent.xcodeproj"),
			filepath.Join(l.userHomeDir, "Documents", "WebDriverAgent", "WebDriverAgent.xcodeproj"),
		)
	}

	seen := make(map[string]struct{}, len(rawCandidates))
	for _, raw := range rawCandidates {
		expanded := l.expandTilde(raw)
		if expanded == "" || !filepath.IsAbs(expanded) {
			continue
		}
		cleaned := filepath.Clean(expanded)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		if validateXcodeprojBundle(cleaned) == nil {
			return cleaned
		}
	}
	return ""
}

// IsRunning reports whether a managed xcodebuild process is currently alive for serial.
func (l *WDALauncher) IsRunning(serial string) bool {
	if l == nil {
		return false
	}
	key := normalizeUDIDKey(serial)
	if key == "" {
		return false
	}
	l.mu.Lock()
	entry := l.entries[key]
	l.mu.Unlock()
	return entry != nil && entry.isRunning()
}

// Inspect returns host capability, resolved project path, managed runner status, fallback command, and recent logs.
func (l *WDALauncher) Inspect(serial string, mjpegPort int) LauncherInspection {
	if l == nil {
		return LauncherInspection{
			HostOS:         runtime.GOOS,
			RecommendedCmd: BuildRecommendedXcodebuildCommand(serial, "", mjpegPort),
		}
	}
	_, xcodeOK := l.resolveXcodebuildBinary()

	key := normalizeUDIDKey(serial)
	l.mu.Lock()
	entry := l.entries[key]
	l.mu.Unlock()

	var (
		managedRunning bool
		projPath       string
		recentLogs     []string
		effectivePort  = mjpegPort
	)
	if entry != nil {
		managedRunning = entry.isRunning()
		recentLogs = entry.logs.Snapshot()
		if entry.projectPath != "" && (managedRunning || validateXcodeprojBundle(entry.projectPath) == nil) {
			projPath = entry.projectPath
		}
		if effectivePort <= 0 && entry.mjpegPort > 0 {
			effectivePort = entry.mjpegPort
		}
	}
	if projPath == "" {
		projPath = l.discoverProjectPath()
	}
	if effectivePort <= 0 {
		effectivePort = DefaultWDAMJPEGPort
	}

	return LauncherInspection{
		HostOS:         l.configuredOS,
		XcodeAvailable: xcodeOK,
		WDAProjectPath: projPath,
		ManagedRunning: managedRunning,
		RecommendedCmd: BuildRecommendedXcodebuildCommand(serial, projPath, effectivePort),
		RecentLogs:     recentLogs,
	}
}

// Launch starts a managed background `xcodebuild` runner for req.Serial or returns guided recovery diagnostics
// when macOS / Xcode / WebDriverAgent.xcodeproj prerequisites are unavailable.
func (l *WDALauncher) Launch(
	ctx context.Context,
	req protocol.IOSWDALaunchPayload,
	probeFn func(context.Context) bool,
) (protocol.IOSWDALaunchResult, error) {
	if l == nil {
		return protocol.IOSWDALaunchResult{}, errors.New("wda: launcher is nil")
	}

	serial := strings.TrimSpace(req.Serial)
	if err := ValidateIOSUDID(serial); err != nil {
		return protocol.IOSWDALaunchResult{}, err
	}

	if req.MJPEGPort < 0 || req.MJPEGPort > 65535 {
		return protocol.IOSWDALaunchResult{}, fmt.Errorf("wda: invalid mjpegPort %d (must be 1..65535)", req.MJPEGPort)
	}
	mjpegPort := req.MJPEGPort
	if mjpegPort == 0 {
		mjpegPort = DefaultWDAMJPEGPort
	}

	var projectPath string
	if explicit := strings.TrimSpace(req.ProjectPath); explicit != "" {
		validated, err := l.ValidateExplicitProjectPath(explicit)
		if err != nil {
			return protocol.IOSWDALaunchResult{}, err
		}
		projectPath = validated
	} else {
		projectPath = l.discoverProjectPath()
	}

	recommendedCmd := BuildRecommendedXcodebuildCommand(serial, projectPath, mjpegPort)

	var fallbackLogs []string
	if strings.TrimSpace(req.ProjectPath) == "" {
		iosMajor := l.resolveDeviceMajorVersion(ctx, serial)

		// On iOS 17+, first check if a pure-Go CoreDevice/RSD tunnel endpoint is available (works on macOS, Windows, and Linux).
		if iosMajor >= 17 {
			ep, ok := l.rsdRegistry.Get(serial)
			if !ok && l.rsdRegistry != nil {
				// Auto-discover active local CoreDevice IPv6 tunnels before falling back to devicectl.
				discCtx, discCancel := context.WithTimeout(ctx, 900*time.Millisecond)
				_ = DiscoverLocalCoreDeviceTunnels(discCtx, nil, DefaultRSDPort, l.rsdRegistry)
				discCancel()
				ep, ok = l.rsdRegistry.Get(serial)
			}
			if ok {
				rsdCtx, rsdCancel := context.WithTimeout(ctx, 4*time.Second)
				rsdInfo, rsdErr := NewRSDClient(ep).Handshake(rsdCtx)
				rsdCancel()
				if rsdErr == nil {
					fallbackLogs = append(fallbackLogs, fmt.Sprintf("[rsd] pure-Go iOS %s RSD handshake succeeded on %s:%d (%d services discovered)", rsdInfo.ProductVersion, ep.Address, ep.RSDPort, len(rsdInfo.Services)))
					if probeFn != nil && probeFn(ctx) {
						return protocol.IOSWDALaunchResult{
							Started:        true,
							Reachable:      true,
							WDAProjectPath: projectPath,
							RecommendedCmd: recommendedCmd,
							RecentLogs:     fallbackLogs,
							Message:        "WebDriverAgent / AeroTest iOS runner is reachable over pure-Go iOS 17+ RSD tunnel.",
						}, nil
					}
				} else {
					fallbackLogs = append(fallbackLogs, fmt.Sprintf("[rsd] pure-Go RSD handshake failed on %s:%d (%v); falling back.", ep.Address, ep.RSDPort, rsdErr))
				}
			}
		}

		// On macOS with iOS 17+ devices, legacy lockdown DTX (testmanagerd/instruments) is deprecated;
		// try the lightweight `xcrun devicectl` channel directly before falling back to xcodebuild.
		if l.configuredOS == "darwin" && iosMajor >= 17 {
			res, handled, dLogs, devErr := l.launchViaDevicectl(ctx, serial, DefaultWDAPort, mjpegPort, "", projectPath, recommendedCmd, probeFn)
			if devErr != nil {
				return protocol.IOSWDALaunchResult{}, devErr
			}
			if handled {
				return res, nil
			}
			fallbackLogs = append(fallbackLogs, dLogs...)
		} else if l.usbmux != nil || l.pureGoLauncher != nil {
			// Primary path: 100% pure-Go zero-Xcode DTX launcher (works on macOS, Windows, and Linux)
			// whenever a signed WebDriverAgentRunner (.xctrunner) is already installed on the iOS device.
			res, handled, dtxIncompat, discoveredBundle, pureLogs, pureErr := l.tryLaunchPureGo(ctx, serial, mjpegPort, projectPath, recommendedCmd, probeFn)
			if pureErr != nil {
				return protocol.IOSWDALaunchResult{}, pureErr
			}
			if handled {
				return res, nil
			}
			fallbackLogs = append(fallbackLogs, pureLogs...)

			// Second-priority path on macOS: when pure-Go DTX fails with InvalidService or similar
			// iOS 17+ incompatibility errors, try `xcrun devicectl` before falling back to xcodebuild.
			if l.configuredOS == "darwin" && dtxIncompat {
				dRes, dHandled, dLogs, devErr := l.launchViaDevicectl(ctx, serial, DefaultWDAPort, mjpegPort, discoveredBundle, projectPath, recommendedCmd, probeFn)
				if devErr != nil {
					return protocol.IOSWDALaunchResult{}, devErr
				}
				if dHandled {
					return dRes, nil
				}
				fallbackLogs = append(fallbackLogs, dLogs...)
			}
		} else if l.configuredOS == "darwin" && (l.runnerBundleID != "" || l.discoverRunnerFn != nil) {
			// Second-priority path on macOS when a pre-installed runner bundle is explicitly configured/discoverable.
			dRes, dHandled, dLogs, devErr := l.launchViaDevicectl(ctx, serial, DefaultWDAPort, mjpegPort, "", projectPath, recommendedCmd, probeFn)
			if devErr != nil {
				return protocol.IOSWDALaunchResult{}, devErr
			}
			if dHandled {
				return dRes, nil
			}
			fallbackLogs = append(fallbackLogs, dLogs...)
		}
	}

	if l.configuredOS != "darwin" {
		return protocol.IOSWDALaunchResult{
			Started:        false,
			Reachable:      false,
			WDAProjectPath: projectPath,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     fallbackLogs,
			Message: fmt.Sprintf(
				"Managed xcodebuild launcher requires macOS (current host OS: %s). Run the recommended xcodebuild command on a Mac or configure an existing wdaUrl.",
				l.configuredOS,
			),
		}, nil
	}

	xcodeBin, xcodeOK := l.resolveXcodebuildBinary()
	if !xcodeOK {
		return protocol.IOSWDALaunchResult{
			Started:        false,
			Reachable:      false,
			WDAProjectPath: projectPath,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     fallbackLogs,
			Message:        "xcodebuild is not available on this macOS host. Install full Xcode, select it via `sudo xcode-select -s /Applications/Xcode.app/Contents/Developer`, or run the recommended command manually.",
		}, nil
	}

	if projectPath == "" {
		return protocol.IOSWDALaunchResult{
			Started:        false,
			Reachable:      false,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     fallbackLogs,
			Message:        "WebDriverAgent.xcodeproj was not found in ~/.aerotest/WebDriverAgent, ~/WebDriverAgent, or ~/Documents/WebDriverAgent. Clone WebDriverAgent, configure Team Signing in Xcode, or specify projectPath.",
		}, nil
	}

	key := normalizeUDIDKey(serial)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return protocol.IOSWDALaunchResult{}, errors.New("wda: launcher is closed")
	}
	if existing := l.entries[key]; (existing != nil && existing.isRunning()) || l.starting[key] {
		l.mu.Unlock()
		reachable := false
		if probeFn != nil {
			reachable = probeFn(ctx)
		}
		var (
			existingProj = projectPath
			existingCmd  = recommendedCmd
			existingLogs []string
		)
		if existing != nil {
			existingProj = existing.projectPath
			existingCmd = BuildRecommendedXcodebuildCommand(serial, existing.projectPath, existing.mjpegPort)
			existingLogs = existing.logs.Snapshot()
		}
		return protocol.IOSWDALaunchResult{
			Started:        false,
			AlreadyRunning: true,
			Reachable:      reachable,
			WDAProjectPath: existingProj,
			RecommendedCmd: existingCmd,
			RecentLogs:     existingLogs,
			Message:        "Managed xcodebuild WebDriverAgentRunner is already running for this device.",
		}, nil
	}
	l.starting[key] = true
	l.mu.Unlock()

	args := []string{
		"-project", projectPath,
		"-scheme", resolveRunnerSchemeForProject(projectPath),
		"-destination", "id=" + serial,
		fmt.Sprintf("USE_PORT=%d", DefaultWDAPort),
		fmt.Sprintf("MJPEG_SERVER_PORT=%d", mjpegPort),
		"test",
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	logs := newLogRingBuffer(l.maxLogLines)
	for _, line := range fallbackLogs {
		logs.Append(line)
	}

	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		defer pr.Close()
		streamLinesToRingBuffer(pr, logs, l.maxLogLineChars)
	}()

	proc, startErr := l.commandStarter(procCtx, xcodeBin, args, pw)
	if startErr != nil {
		procCancel()
		_ = pw.Close()
		readerWG.Wait()
		l.mu.Lock()
		delete(l.starting, key)
		l.mu.Unlock()
		return protocol.IOSWDALaunchResult{}, fmt.Errorf("wda: start xcodebuild: %w", startErr)
	}

	entry := &managedWDAEntry{
		serial:      serial,
		projectPath: projectPath,
		mjpegPort:   mjpegPort,
		cancel:      procCancel,
		done:        make(chan struct{}),
		logs:        logs,
		running:     true,
	}

	go func() {
		waitErr := proc.Wait()
		_ = pw.Close()
		readerWG.Wait()
		entry.setExited(waitErr)
		close(entry.done)
	}()

	l.mu.Lock()
	delete(l.starting, key)
	if l.closed {
		l.mu.Unlock()
		entry.cancel()
		<-entry.done
		return protocol.IOSWDALaunchResult{}, errors.New("wda: launcher is closed")
	}
	l.entries[key] = entry
	l.mu.Unlock()

	// Poll readiness up to l.initialWait while keeping the background runner alive if still compiling/booting.
	waitTimer := time.NewTimer(l.initialWait)
	defer waitTimer.Stop()
	pollTicker := time.NewTicker(l.pollInterval)
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return protocol.IOSWDALaunchResult{
				Started:        true,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        "xcodebuild started in background; readiness probe canceled before completion.",
			}, ctx.Err()

		case <-entry.done:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     entry.logs.Snapshot(),
					Message:        "WebDriverAgent started and is reachable.",
				}, nil
			}
			exitErr := entry.getExitErr()
			msg := "xcodebuild exited before WebDriverAgent became reachable. Check signing and Developer Mode on the iPhone."
			if exitErr != nil {
				msg = fmt.Sprintf("xcodebuild exited before WebDriverAgent became reachable (%v). Check signing and Developer Mode on the iPhone.", exitErr)
			}
			return protocol.IOSWDALaunchResult{
				Started:        false,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        msg,
			}, nil

		case <-pollTicker.C:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     entry.logs.Snapshot(),
					Message:        "WebDriverAgent started and is reachable.",
				}, nil
			}

		case <-waitTimer.C:
			reachable := false
			if probeFn != nil {
				reachable = probeFn(ctx)
			}
			msg := "xcodebuild started in background; WebDriverAgent is still compiling or booting on the device."
			if reachable {
				msg = "WebDriverAgent started and is reachable."
			}
			return protocol.IOSWDALaunchResult{
				Started:        true,
				Reachable:      reachable,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        msg,
			}, nil
		}
	}
}

// Stop terminates any managed xcodebuild process for serial and waits for clean exit.
func (l *WDALauncher) Stop(serial string) {
	if l == nil {
		return
	}
	key := normalizeUDIDKey(serial)
	if key == "" {
		return
	}
	l.mu.Lock()
	entry := l.entries[key]
	l.mu.Unlock()
	if entry != nil {
		entry.cancel()
		<-entry.done
	}
}

// Close terminates all managed xcodebuild processes and prevents further launches.
func (l *WDALauncher) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	active := make([]*managedWDAEntry, 0, len(l.entries))
	for _, entry := range l.entries {
		if entry != nil {
			active = append(active, entry)
		}
	}
	l.mu.Unlock()

	for _, entry := range active {
		entry.cancel()
	}
	for _, entry := range active {
		<-entry.done
	}
}

type logRingBuffer struct {
	mu       sync.Mutex
	maxLines int
	lines    []string
	start    int
	count    int
}

func newLogRingBuffer(maxLines int) *logRingBuffer {
	if maxLines <= 0 {
		maxLines = defaultWDALogRingMaxLines
	}
	return &logRingBuffer{
		maxLines: maxLines,
		lines:    make([]string, maxLines),
	}
}

func (b *logRingBuffer) Append(line string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.count < b.maxLines {
		idx := (b.start + b.count) % b.maxLines
		b.lines[idx] = line
		b.count++
		return
	}
	b.lines[b.start] = line
	b.start = (b.start + 1) % b.maxLines
}

func (b *logRingBuffer) Snapshot() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.count == 0 {
		return nil
	}
	out := make([]string, b.count)
	for i := 0; i < b.count; i++ {
		out[i] = b.lines[(b.start+i)%b.maxLines]
	}
	return out
}

func streamLinesToRingBuffer(r io.Reader, buf *logRingBuffer, maxChars int) {
	if maxChars <= 0 {
		maxChars = defaultWDALogMaxLineChars
	}
	maxCapBytes := maxChars * 4
	br := bufio.NewReaderSize(r, 4096)

	var lineBuf []byte
	flushLine := func(raw []byte) {
		s := strings.TrimRight(string(raw), "\r\n")
		if strings.TrimSpace(s) == "" {
			return
		}
		// Split any embedded carriage-return progress segments into clean lines.
		for _, seg := range strings.Split(s, "\r") {
			if strings.TrimSpace(seg) == "" {
				continue
			}
			runes := []rune(seg)
			if len(runes) > maxChars {
				seg = string(runes[:maxChars])
			}
			buf.Append(seg)
		}
	}

	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && len(lineBuf) < maxCapBytes {
			rem := maxCapBytes - len(lineBuf)
			if len(chunk) > rem {
				lineBuf = append(lineBuf, chunk[:rem]...)
			} else {
				lineBuf = append(lineBuf, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(lineBuf) > 0 {
			flushLine(lineBuf)
			lineBuf = lineBuf[:0]
		}
		if err != nil {
			return
		}
	}
}

func (l *WDALauncher) resolveDeviceMajorVersion(ctx context.Context, serial string) int {
	if l.deviceMajorVersionFn != nil {
		return l.deviceMajorVersionFn(ctx, serial)
	}
	if l.usbmux == nil {
		return 0
	}
	vCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	devID, err := l.usbmux.ResolveDeviceID(vCtx, serial)
	if err != nil {
		return 0
	}
	vals, err := l.usbmux.QueryLockdowndValues(vCtx, devID)
	if err != nil {
		return 0
	}
	return parseMajorVersion(vals.ProductVersion)
}

func (l *WDALauncher) resolveInstalledRunnerBundleID(ctx context.Context, serial string, preferred string) string {
	if b := strings.TrimSpace(preferred); b != "" {
		return b
	}
	if l.runnerBundleID != "" {
		return l.runnerBundleID
	}
	if l.discoverRunnerFn != nil {
		if b := strings.TrimSpace(l.discoverRunnerFn(ctx, serial)); b != "" {
			return b
		}
	}
	if l.usbmux != nil {
		findCtx, findCancel := context.WithTimeout(ctx, 8*time.Second)
		wdaApps, findErr := l.usbmux.FindWDAApps(findCtx, serial)
		findCancel()
		if findErr == nil && len(wdaApps) > 0 {
			return strings.TrimSpace(wdaApps[0].BundleID)
		}
	}
	return ""
}

func validateRunnerBundleID(bundleID string) error {
	b := strings.TrimSpace(bundleID)
	if b == "" || strings.HasPrefix(b, "-") {
		return fmt.Errorf("wda: invalid runner bundleID %q", bundleID)
	}
	for _, r := range b {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("wda: invalid runner bundleID %q", bundleID)
		}
	}
	return nil
}

func isDTXIncompatibleError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"invalidservice",
		"invalid_service",
		"servicenotfound",
		"dial testmanagerd",
		"dial instruments",
		"remoted",
		"coredevice",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// launchViaDevicectl attempts to launch a pre-installed WDA `.xctrunner` on macOS using
// `xcrun devicectl device process launch` (avoiding full Xcode source compilation on iOS 17–26).
// When WDA becomes reachable it returns handled=true; otherwise it returns diagnostic logs
// explaining common causes and handled=false so the caller can fall back to xcodebuild.
func (l *WDALauncher) launchViaDevicectl(
	ctx context.Context,
	serial string,
	wdaPort int,
	mjpegPort int,
	preferredBundleID string,
	projectPath string,
	recommendedCmd string,
	probeFn func(context.Context) bool,
) (protocol.IOSWDALaunchResult, bool, []string, error) {
	if l.configuredOS != "darwin" {
		return protocol.IOSWDALaunchResult{}, false, nil, nil
	}

	logs := newLogRingBuffer(l.maxLogLines)
	logf := func(format string, args ...any) {
		logs.Append(fmt.Sprintf("[devicectl] "+format, args...))
	}

	xcrunBin, ok := l.resolveXcrunBinary()
	if !ok {
		logf("xcrun not found on macOS host; falling back to xcodebuild.")
		return protocol.IOSWDALaunchResult{}, false, logs.Snapshot(), nil
	}

	runnerBundleID := l.resolveInstalledRunnerBundleID(ctx, serial, preferredBundleID)
	if err := validateRunnerBundleID(runnerBundleID); err != nil {
		logf("no pre-installed WDA .xctrunner bundle detected on %s (install a pre-built Runner with XC*.framework stripped and trust the developer certificate on device); falling back to xcodebuild.", serial)
		return protocol.IOSWDALaunchResult{}, false, logs.Snapshot(), nil
	}

	// Verify `xcrun devicectl` is available on this macOS host.
	probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
	verOut, verErr := l.commandRunner(probeCtx, xcrunBin, []string{"devicectl", "--version"})
	probeCancel()
	if verErr != nil {
		logf("xcrun devicectl unavailable (%v: %s); falling back to xcodebuild.", verErr, summarizeText(string(verOut)))
		return protocol.IOSWDALaunchResult{}, false, logs.Snapshot(), nil
	}

	if wdaPort <= 0 || wdaPort > 65535 {
		wdaPort = DefaultWDAPort
	}
	if mjpegPort <= 0 || mjpegPort > 65535 {
		mjpegPort = DefaultWDAMJPEGPort
	}

	envJSON := fmt.Sprintf(`{"USE_PORT":"%d","MJPEG_SERVER_PORT":"%d"}`, wdaPort, mjpegPort)
	args := []string{
		"devicectl", "device", "process", "launch",
		"--device", serial,
		"--environment-variables", envJSON,
		runnerBundleID,
	}

	logf("launching pre-installed WDA runner %s on %s via xcrun devicectl (USE_PORT=%d, MJPEG_SERVER_PORT=%d)", runnerBundleID, serial, wdaPort, mjpegPort)
	launchCtx, launchCancel := context.WithTimeout(ctx, 20*time.Second)
	out, launchErr := l.commandRunner(launchCtx, xcrunBin, args)
	launchCancel()
	if len(out) > 0 {
		streamLinesToRingBuffer(strings.NewReader(string(out)), logs, l.maxLogLineChars)
	}
	if launchErr != nil {
		logf("xcrun devicectl launch failed for %s: %v. Common causes: pre-installed WDA Runner missing or XC*.framework not stripped, or developer certificate not trusted on device; falling back to xcodebuild.", runnerBundleID, launchErr)
		return protocol.IOSWDALaunchResult{}, false, logs.Snapshot(), nil
	}

	// Probe WDA readiness after devicectl process launch.
	if probeFn != nil && probeFn(ctx) {
		return protocol.IOSWDALaunchResult{
			Started:        true,
			Reachable:      true,
			WDAProjectPath: projectPath,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     logs.Snapshot(),
			Message:        fmt.Sprintf("WebDriverAgent (%s) started via xcrun devicectl and is reachable.", runnerBundleID),
		}, true, nil, nil
	}

	waitTimer := time.NewTimer(l.initialWait)
	defer waitTimer.Stop()
	pollTicker := time.NewTicker(l.pollInterval)
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return protocol.IOSWDALaunchResult{
				Started:        true,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     logs.Snapshot(),
				Message:        "xcrun devicectl launch succeeded; readiness probe canceled before completion.",
			}, true, nil, ctx.Err()

		case <-pollTicker.C:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     logs.Snapshot(),
					Message:        fmt.Sprintf("WebDriverAgent (%s) started via xcrun devicectl and is reachable.", runnerBundleID),
				}, true, nil, nil
			}

		case <-waitTimer.C:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     logs.Snapshot(),
					Message:        fmt.Sprintf("WebDriverAgent (%s) started via xcrun devicectl and is reachable.", runnerBundleID),
				}, true, nil, nil
			}
			logf("WDA (%s) did not become reachable on port %d after xcrun devicectl launch. Common causes: pre-installed Runner did not strip XC*.framework (only host shell launched) or developer certificate is not trusted on device; falling back to xcodebuild.", runnerBundleID, wdaPort)
			return protocol.IOSWDALaunchResult{}, false, logs.Snapshot(), nil
		}
	}
}

func (l *WDALauncher) tryLaunchPureGo(
	ctx context.Context,
	serial string,
	mjpegPort int,
	projectPath string,
	recommendedCmd string,
	probeFn func(context.Context) bool,
) (protocol.IOSWDALaunchResult, bool, bool, string, []string, error) {
	key := normalizeUDIDKey(serial)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return protocol.IOSWDALaunchResult{}, false, false, "", nil, errors.New("wda: launcher is closed")
	}
	if existing := l.entries[key]; (existing != nil && existing.isRunning()) || l.starting[key] {
		l.mu.Unlock()
		reachable := false
		if probeFn != nil {
			reachable = probeFn(ctx)
		}
		var existingLogs []string
		if existing != nil {
			existingLogs = existing.logs.Snapshot()
		}
		return protocol.IOSWDALaunchResult{
			Started:        false,
			AlreadyRunning: true,
			Reachable:      reachable,
			WDAProjectPath: projectPath,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     existingLogs,
			Message:        "Managed zero-Xcode WebDriverAgentRunner is already running for this device.",
		}, true, false, "", nil, nil
	}
	l.starting[key] = true
	l.mu.Unlock()

	releaseStarting := func() {
		l.mu.Lock()
		delete(l.starting, key)
		l.mu.Unlock()
	}

	// Quick check whether a signed WDA (.xctrunner) app is installed on the device.
	bundleID := l.resolveInstalledRunnerBundleID(ctx, serial, "")
	if bundleID == "" {
		releaseStarting()
		// Fall back cleanly to xcodebuild path (if macOS + Xcode + project exists) or return guided recovery.
		return protocol.IOSWDALaunchResult{}, false, false, "", nil, nil
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	logs := newLogRingBuffer(l.maxLogLines)

	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		defer pr.Close()
		streamLinesToRingBuffer(pr, logs, l.maxLogLineChars)
	}()

	launchOpts := PureGoWDALaunchOptions{
		Serial:     serial,
		BundleID:   bundleID,
		WDAPort:    DefaultWDAPort,
		MJPEGPort:  mjpegPort,
		DDIManager: l.ddiManager,
		LogOutput:  pw,
	}
	var (
		sess     *PureGoWDASession
		startErr error
	)
	if l.pureGoLauncher != nil {
		sess, startErr = l.pureGoLauncher(procCtx, launchOpts)
	} else {
		sess, startErr = l.usbmux.LaunchPureGoWDA(procCtx, launchOpts)
	}
	if startErr != nil {
		procCancel()
		_ = pw.Close()
		readerWG.Wait()
		releaseStarting()
		if l.configuredOS == "darwin" && isDTXIncompatibleError(startErr) {
			logs.Append(fmt.Sprintf("[pure-go-wda] DTX launch incompatible for %s (%v); will attempt xcrun devicectl fallback.", bundleID, startErr))
			return protocol.IOSWDALaunchResult{}, false, true, bundleID, logs.Snapshot(), nil
		}
		return protocol.IOSWDALaunchResult{
			Started:        false,
			Reachable:      false,
			WDAProjectPath: projectPath,
			RecommendedCmd: recommendedCmd,
			RecentLogs:     logs.Snapshot(),
			Message:        fmt.Sprintf("Zero-Xcode WDA launch failed for %s: %v", bundleID, startErr),
		}, true, false, bundleID, nil, nil
	}

	entry := &managedWDAEntry{
		serial:      serial,
		projectPath: projectPath,
		mjpegPort:   mjpegPort,
		cancel:      procCancel,
		done:        make(chan struct{}),
		logs:        logs,
		running:     true,
	}

	go func() {
		waitErr := sess.Wait()
		_ = pw.Close()
		readerWG.Wait()
		entry.setExited(waitErr)
		close(entry.done)
	}()

	l.mu.Lock()
	delete(l.starting, key)
	if l.closed {
		l.mu.Unlock()
		entry.cancel()
		<-entry.done
		return protocol.IOSWDALaunchResult{}, false, false, bundleID, nil, errors.New("wda: launcher is closed")
	}
	l.entries[key] = entry
	l.mu.Unlock()

	waitDur := l.initialWait
	if waitDur < 12*time.Second {
		waitDur = 12 * time.Second
	}
	waitTimer := time.NewTimer(waitDur)
	defer waitTimer.Stop()
	pollTicker := time.NewTicker(l.pollInterval)
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return protocol.IOSWDALaunchResult{
				Started:        true,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        "Zero-Xcode WDA started in background; readiness probe canceled.",
			}, true, false, bundleID, nil, ctx.Err()

		case <-entry.done:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     entry.logs.Snapshot(),
					Message:        fmt.Sprintf("WebDriverAgent (%s) started without Xcode and is reachable.", bundleID),
				}, true, false, bundleID, nil, nil
			}
			msg := fmt.Sprintf("Zero-Xcode WDA (%s) exited before port %d became reachable.", bundleID, DefaultWDAPort)
			if exitErr := entry.getExitErr(); exitErr != nil {
				msg = fmt.Sprintf("%s (%v)", msg, exitErr)
			}
			return protocol.IOSWDALaunchResult{
				Started:        false,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        msg,
			}, true, false, bundleID, nil, nil

		case <-pollTicker.C:
			if probeFn != nil && probeFn(ctx) {
				return protocol.IOSWDALaunchResult{
					Started:        true,
					Reachable:      true,
					WDAProjectPath: projectPath,
					RecommendedCmd: recommendedCmd,
					RecentLogs:     entry.logs.Snapshot(),
					Message:        fmt.Sprintf("WebDriverAgent (%s) started without Xcode and is reachable.", bundleID),
				}, true, false, bundleID, nil, nil
			}

		case <-waitTimer.C:
			return protocol.IOSWDALaunchResult{
				Started:        true,
				Reachable:      false,
				WDAProjectPath: projectPath,
				RecommendedCmd: recommendedCmd,
				RecentLogs:     entry.logs.Snapshot(),
				Message:        fmt.Sprintf("Zero-Xcode WDA (%s) is still booting in the background; probe again in a few seconds.", bundleID),
			}, true, false, bundleID, nil, nil
		}
	}
}

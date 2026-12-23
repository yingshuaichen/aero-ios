package ios

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type fakeManagedProc struct {
	ctx       context.Context
	waitCh    chan error
	stoppedCh chan struct{}
	once      sync.Once
}

func newFakeManagedProc(ctx context.Context) *fakeManagedProc {
	p := &fakeManagedProc{
		ctx:       ctx,
		waitCh:    make(chan error, 1),
		stoppedCh: make(chan struct{}),
	}
	go func() {
		<-ctx.Done()
		p.once.Do(func() {
			close(p.stoppedCh)
		})
	}()
	return p
}

func (p *fakeManagedProc) Wait() error {
	select {
	case err := <-p.waitCh:
		return err
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
}

func createValidXcodeproj(t *testing.T, dir string) string {
	t.Helper()
	projDir := filepath.Join(dir, "WebDriverAgent.xcodeproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", projDir, err)
	}
	pbx := filepath.Join(projDir, "project.pbxproj")
	if err := os.WriteFile(pbx, []byte("// !$*UTF8*$!\n{\n}\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", pbx, err)
	}
	return projDir
}

func TestWDALauncher_BuildRecommendedXcodebuildCommand(t *testing.T) {
	const udid = "00008140-000209400EF3001C"

	got := BuildRecommendedXcodebuildCommand(udid, "/Users/dev/WebDriverAgent/WebDriverAgent.xcodeproj", 9100)
	want := `xcodebuild -project "/Users/dev/WebDriverAgent/WebDriverAgent.xcodeproj" -scheme WebDriverAgentRunner -destination "id=00008140-000209400EF3001C" USE_PORT=8100 MJPEG_SERVER_PORT=9100 test`
	if got != want {
		t.Fatalf("BuildRecommendedXcodebuildCommand() =\n  %s\nwant:\n  %s", got, want)
	}

	gotFallback := BuildRecommendedXcodebuildCommand(udid, "", 0)
	wantFallback := `xcodebuild -project "~/.aerotest/WebDriverAgent/WebDriverAgent.xcodeproj" -scheme WebDriverAgentRunner -destination "id=00008140-000209400EF3001C" USE_PORT=8100 MJPEG_SERVER_PORT=9100 test`
	if gotFallback != wantFallback {
		t.Fatalf("BuildRecommendedXcodebuildCommand(empty, 0) =\n  %s\nwant:\n  %s", gotFallback, wantFallback)
	}

	// Ensure shell metacharacters in untrusted serials never escape double quotes
	gotUnsafeSerial := BuildRecommendedXcodebuildCommand(`bad"; rm -rf /`, "", -1)
	if strings.Contains(gotUnsafeSerial, "rm -rf") {
		t.Fatalf("expected invalid serial to be replaced with safe placeholder, got: %s", gotUnsafeSerial)
	}
}

func TestWDALauncher_LaunchLifecycleRingBufferDuplicateStopAndClose(t *testing.T) {
	const udid = "00008140-000209400EF3001C"
	tmpRoot := t.TempDir()
	aeroHome := filepath.Join(tmpRoot, ".aerotest")
	projPath := createValidXcodeproj(t, filepath.Join(aeroHome, "WebDriverAgent"))

	var (
		startCalls atomic.Int32
		mu         sync.Mutex
		gotBinary  string
		gotArgs    []string
		activeProc *fakeManagedProc
	)

	starter := func(ctx context.Context, binary string, args []string, output io.Writer) (ManagedProcess, error) {
		startCalls.Add(1)
		p := newFakeManagedProc(ctx)
		mu.Lock()
		gotBinary = binary
		gotArgs = append([]string(nil), args...)
		activeProc = p
		mu.Unlock()

		// Write 95 log lines including one >600-char line to verify bounded ring buffer (80 lines, 512 chars max)
		for i := 1; i <= 94; i++ {
			_, _ = fmt.Fprintf(output, "line-%03d: Compiling WebDriverAgentRunner...\n", i)
		}
		longLine := "line-095: " + strings.Repeat("X", 620) + "\n"
		_, _ = io.WriteString(output, longLine)
		return p, nil
	}

	launcher := NewWDALauncher(WDALauncherConfig{
		HomeDir:        aeroHome,
		UserHomeDir:    tmpRoot,
		HostOS:         "darwin",
		LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
		CommandStarter: starter,
		InitialWait:    30 * time.Millisecond,
		PollInterval:   5 * time.Millisecond,
	})
	defer launcher.Close()

	// 1. Probe becomes true on 2nd poll -> Started: true, Reachable: true
	var probeAttempts atomic.Int32
	res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial: udid,
	}, func(_ context.Context) bool {
		return probeAttempts.Add(1) >= 2
	})
	if err != nil {
		t.Fatalf("Launch() unexpected error: %v", err)
	}
	if !res.Started || res.AlreadyRunning || !res.Reachable {
		t.Fatalf("unexpected Launch result: %+v", res)
	}
	if res.WDAProjectPath != projPath {
		t.Fatalf("WDAProjectPath = %q, want %q", res.WDAProjectPath, projPath)
	}
	if !launcher.IsRunning(udid) {
		t.Fatal("expected launcher.IsRunning(udid) == true")
	}

	mu.Lock()
	binCopy := gotBinary
	argsCopy := append([]string(nil), gotArgs...)
	firstProc := activeProc
	mu.Unlock()

	if binCopy != "/usr/bin/xcodebuild" {
		t.Fatalf("expected binary /usr/bin/xcodebuild, got %q", binCopy)
	}
	wantArgs := []string{
		"-project", projPath,
		"-scheme", "WebDriverAgentRunner",
		"-destination", "id=" + udid,
		"USE_PORT=8100",
		"MJPEG_SERVER_PORT=9100",
		"test",
	}
	if strings.Join(argsCopy, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("xcodebuild argv = %q, want %q", argsCopy, wantArgs)
	}

	// Wait briefly for log reader goroutine to drain all 95 lines into ring buffer
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		insp := launcher.Inspect(udid, 9100)
		if len(insp.RecentLogs) == 80 && strings.HasPrefix(insp.RecentLogs[len(insp.RecentLogs)-1], "line-095:") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	insp := launcher.Inspect(udid, 9100)
	if insp.HostOS != "darwin" || !insp.XcodeAvailable || !insp.ManagedRunning || insp.WDAProjectPath != projPath {
		t.Fatalf("unexpected Inspect(): %+v", insp)
	}
	if len(insp.RecentLogs) != 80 {
		t.Fatalf("expected ring buffer capped at 80 lines, got %d", len(insp.RecentLogs))
	}
	if !strings.HasPrefix(insp.RecentLogs[0], "line-016:") {
		t.Fatalf("expected oldest retained line to be line-016, got %q", insp.RecentLogs[0])
	}
	lastLine := insp.RecentLogs[len(insp.RecentLogs)-1]
	if len([]rune(lastLine)) > 512 {
		t.Fatalf("expected line truncated to <= 512 chars, got %d", len([]rune(lastLine)))
	}

	// 2. Duplicate Launch for same serial returns AlreadyRunning: true without spawning a new process
	dupRes, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial: udid,
	}, func(_ context.Context) bool { return true })
	if err != nil {
		t.Fatalf("duplicate Launch() error: %v", err)
	}
	if dupRes.Started || !dupRes.AlreadyRunning || !dupRes.Reachable {
		t.Fatalf("expected AlreadyRunning=true Started=false Reachable=true, got %+v", dupRes)
	}
	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected CommandStarter called once, got %d", got)
	}

	// 3. Stop(udid) terminates managed process cleanly
	launcher.Stop(udid)
	select {
	case <-firstProc.stoppedCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Stop(udid) to cancel managed process")
	}
	if launcher.IsRunning(udid) {
		t.Fatal("expected IsRunning(udid) == false after Stop")
	}

	// 4. Launch again while still compiling (probe returns false) -> Started: true, Reachable: false, stays running; Close() cleans up
	resCompiling, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:    udid,
		MJPEGPort: 9200,
	}, func(_ context.Context) bool { return false })
	if err != nil {
		t.Fatalf("re-Launch() error: %v", err)
	}
	if !resCompiling.Started || resCompiling.AlreadyRunning || resCompiling.Reachable {
		t.Fatalf("expected Started=true Reachable=false while compiling in background, got %+v", resCompiling)
	}
	if !launcher.IsRunning(udid) {
		t.Fatal("expected background compiling process to remain running after initial wait")
	}

	mu.Lock()
	secondProc := activeProc
	mu.Unlock()

	launcher.Close()
	select {
	case <-secondProc.stoppedCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Close() to terminate managed process")
	}
	if launcher.IsRunning(udid) {
		t.Fatal("expected IsRunning(udid) == false after Close()")
	}
}

func TestWDALauncher_ValidationAndGuidedRecovery(t *testing.T) {
	const validUDID = "00008140-000209400EF3001C"
	tmpRoot := t.TempDir()
	validProj := createValidXcodeproj(t, tmpRoot)

	var spawned atomic.Int32
	neverStart := func(_ context.Context, _ string, _ []string, _ io.Writer) (ManagedProcess, error) {
		spawned.Add(1)
		return nil, errors.New("should never be executed")
	}

	launcher := NewWDALauncher(WDALauncherConfig{
		HomeDir:        filepath.Join(tmpRoot, "empty-aero-home"),
		UserHomeDir:    filepath.Join(tmpRoot, "empty-user-home"),
		HostOS:         "darwin",
		LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
		CommandStarter: neverStart,
		InitialWait:    20 * time.Millisecond,
	})
	defer launcher.Close()

	// 1. Reject invalid UDIDs (flag injection, empty, shell chars, traversal)
	for _, badUDID := range []string{"", "-destination", "--help", "abc;id", "../0001", "..", "udid with spaces"} {
		if _, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
			Serial:      badUDID,
			ProjectPath: validProj,
		}, nil); err == nil {
			t.Fatalf("expected invalid UDID %q to be rejected", badUDID)
		}
	}

	// 2. Reject invalid explicit ProjectPath (non-.xcodeproj, relative path, missing dir, missing project.pbxproj)
	notXcodeDir := filepath.Join(tmpRoot, "FakeProject")
	_ = os.MkdirAll(notXcodeDir, 0o755)
	emptyXcodeDir := filepath.Join(tmpRoot, "Incomplete.xcodeproj")
	_ = os.MkdirAll(emptyXcodeDir, 0o755)
	fileXcode := filepath.Join(tmpRoot, "File.xcodeproj")
	_ = os.WriteFile(fileXcode, []byte("not-a-dir"), 0o644)

	for _, badPath := range []string{
		notXcodeDir,
		"relative/WebDriverAgent.xcodeproj",
		filepath.Join(tmpRoot, "Missing.xcodeproj"),
		emptyXcodeDir,
		fileXcode,
	} {
		if _, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
			Serial:      validUDID,
			ProjectPath: badPath,
		}, nil); err == nil {
			t.Fatalf("expected invalid explicit ProjectPath %q to return error", badPath)
		}
	}

	// 3. Reject invalid out-of-range MJPEGPort
	if _, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:      validUDID,
		ProjectPath: validProj,
		MJPEGPort:   70000,
	}, nil); err == nil {
		t.Fatal("expected out-of-range mjpegPort=70000 to return error")
	}

	// 4. Auto-discovered project missing -> returns Started: false with helpful RecommendedCmd & Message (no error, zero spawns)
	missingAutoRes, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial: validUDID,
	}, nil)
	if err != nil {
		t.Fatalf("expected guided recovery result when auto-discovered project is missing, got err: %v", err)
	}
	if missingAutoRes.Started || missingAutoRes.RecommendedCmd == "" || missingAutoRes.Message == "" {
		t.Fatalf("expected Started=false with RecommendedCmd and Message, got %+v", missingAutoRes)
	}

	// 5. Non-darwin host -> returns Started: false with helpful RecommendedCmd & Message
	linuxLauncher := NewWDALauncher(WDALauncherConfig{
		HomeDir:        tmpRoot,
		UserHomeDir:    tmpRoot,
		HostOS:         "linux",
		LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
		CommandStarter: neverStart,
	})
	defer linuxLauncher.Close()
	linuxRes, err := linuxLauncher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:      validUDID,
		ProjectPath: validProj,
	}, nil)
	if err != nil {
		t.Fatalf("expected guided recovery on non-darwin host, got err: %v", err)
	}
	if linuxRes.Started || linuxRes.RecommendedCmd == "" || !strings.Contains(strings.ToLower(linuxRes.Message), "macos") {
		t.Fatalf("unexpected non-darwin guided recovery result: %+v", linuxRes)
	}

	// 6. darwin host without xcodebuild -> returns Started: false with helpful RecommendedCmd & Message
	noXcodeLauncher := NewWDALauncher(WDALauncherConfig{
		HomeDir:        tmpRoot,
		UserHomeDir:    tmpRoot,
		HostOS:         "darwin",
		LookPath:       func(string) (string, error) { return "", errors.New("executable file not found in $PATH") },
		CommandStarter: neverStart,
	})
	defer noXcodeLauncher.Close()
	noXcodeRes, err := noXcodeLauncher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:      validUDID,
		ProjectPath: validProj,
	}, nil)
	if err != nil {
		t.Fatalf("expected guided recovery when xcodebuild is missing, got err: %v", err)
	}
	if noXcodeRes.Started || noXcodeRes.RecommendedCmd == "" || !strings.Contains(strings.ToLower(noXcodeRes.Message), "xcode") {
		t.Fatalf("unexpected missing-xcodebuild guided recovery result: %+v", noXcodeRes)
	}

	if spawned.Load() != 0 {
		t.Fatalf("expected 0 processes spawned across all validation & guided recovery cases, got %d", spawned.Load())
	}
}

func TestWDALauncher_CandidateDiscoveryOrderAndEarlyExitDiagnostics(t *testing.T) {
	const udid = "00008140-000209400EF3001C"
	userHome := t.TempDir()
	aeroHome := filepath.Join(userHome, ".aerotest")

	docsProj := createValidXcodeproj(t, filepath.Join(userHome, "Documents", "WebDriverAgent"))
	launcher := NewWDALauncher(WDALauncherConfig{
		HomeDir:     aeroHome,
		UserHomeDir: userHome,
		HostOS:      "darwin",
		LookPath:    func(file string) (string, error) { return "/usr/bin/" + file, nil },
		CommandStarter: func(_ context.Context, _ string, _ []string, output io.Writer) (ManagedProcess, error) {
			_, _ = io.WriteString(output, "Signing for \"WebDriverAgentRunner\" requires a development team.\n")
			p := &fakeManagedProc{
				ctx:       context.Background(),
				waitCh:    make(chan error, 1),
				stoppedCh: make(chan struct{}),
			}
			p.waitCh <- errors.New("exit status 65")
			return p, nil
		},
		InitialWait:  200 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
	})
	defer launcher.Close()

	// 1. Falls back to ~/Documents/WebDriverAgent/WebDriverAgent.xcodeproj
	if got := launcher.Inspect(udid, 9100).WDAProjectPath; got != docsProj {
		t.Fatalf("expected ~/Documents fallback %q, got %q", docsProj, got)
	}

	// 2. ~/WebDriverAgent/WebDriverAgent.xcodeproj takes precedence over ~/Documents
	homeProj := createValidXcodeproj(t, filepath.Join(userHome, "WebDriverAgent"))
	if got := launcher.Inspect(udid, 9100).WDAProjectPath; got != homeProj {
		t.Fatalf("expected ~/WebDriverAgent precedence %q, got %q", homeProj, got)
	}

	// 3. <homeDir>/WebDriverAgent/WebDriverAgent.xcodeproj takes precedence over ~/WebDriverAgent
	aeroProj := createValidXcodeproj(t, filepath.Join(aeroHome, "WebDriverAgent"))
	if got := launcher.Inspect(udid, 9100).WDAProjectPath; got != aeroProj {
		t.Fatalf("expected <homeDir>/WebDriverAgent precedence %q, got %q", aeroProj, got)
	}

	// 4. AEROTEST_WDA_PROJECT_PATH takes precedence over <homeDir>/WebDriverAgent
	envProj := createValidXcodeproj(t, filepath.Join(t.TempDir(), "EnvWDA"))
	t.Setenv("AEROTEST_WDA_PROJECT_PATH", envProj)
	if got := launcher.Inspect(udid, 9100).WDAProjectPath; got != envProj {
		t.Fatalf("expected AEROTEST_WDA_PROJECT_PATH precedence %q, got %q", envProj, got)
	}

	// 5. Explicit ~/WebDriverAgent/WebDriverAgent.xcodeproj expands ~ and early signing failure captures RecentLogs
	res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:      udid,
		ProjectPath: "~/WebDriverAgent/WebDriverAgent.xcodeproj",
	}, func(_ context.Context) bool { return false })
	if err != nil {
		t.Fatalf("Launch() error: %v", err)
	}
	if res.Started || res.Reachable || res.WDAProjectPath != homeProj {
		t.Fatalf("expected Started=false Reachable=false WDAProjectPath=%q on early exit, got %+v", homeProj, res)
	}
	if len(res.RecentLogs) != 1 || !strings.Contains(res.RecentLogs[0], "development team") {
		t.Fatalf("expected signing error in RecentLogs, got %+v", res.RecentLogs)
	}
	if launcher.IsRunning(udid) {
		t.Fatal("expected IsRunning == false after early process exit")
	}
}

func TestWDALauncher_ConcurrentLaunchInspectStopAndCloseRaceFree(t *testing.T) {
	const udid = "00008140-000209400EF3001C"
	tmpDir := t.TempDir()
	projDir := createValidXcodeproj(t, filepath.Join(tmpDir, "WebDriverAgent"))

	launcher := NewWDALauncher(WDALauncherConfig{
		HomeDir:     tmpDir,
		UserHomeDir: tmpDir,
		HostOS:      "darwin",
		LookPath:    func(file string) (string, error) { return "/usr/bin/" + file, nil },
		CommandStarter: func(ctx context.Context, _ string, _ []string, output io.Writer) (ManagedProcess, error) {
			go func() {
				for i := 0; i < 10; i++ {
					select {
					case <-ctx.Done():
						return
					default:
						_, _ = fmt.Fprintf(output, "stream-log-%d\n", i)
						time.Sleep(time.Millisecond)
					}
				}
			}()
			return newFakeManagedProc(ctx), nil
		},
		InitialWait:  15 * time.Millisecond,
		PollInterval: 3 * time.Millisecond,
	})

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			switch id % 3 {
			case 0:
				_, _ = launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
					Serial:      udid,
					ProjectPath: projDir,
				}, func(_ context.Context) bool { return id%2 == 0 })
			case 1:
				_ = launcher.Inspect(udid, 9100)
				_ = launcher.IsRunning(udid)
			case 2:
				time.Sleep(5 * time.Millisecond)
				launcher.Stop(udid)
			}
		}(g)
	}
	wg.Wait()
	launcher.Close()
	if launcher.IsRunning(udid) {
		t.Fatal("expected IsRunning == false after Close()")
	}
}

func TestWDALauncher_DevicectlForIOS17PlusAndProbeSuccess(t *testing.T) {
	const (
		udid     = "00008140-000209400EF3001C"
		bundleID = "com.facebook.WebDriverAgentRunner.xctrunner"
	)
	tmpRoot := t.TempDir()
	_ = createValidXcodeproj(t, filepath.Join(tmpRoot, ".aerotest", "WebDriverAgent"))

	var (
		mu             sync.Mutex
		runnerCalls    [][]string
		xcodebuildHits atomic.Int32
		probeHits      atomic.Int32
	)

	launcher := NewWDALauncher(WDALauncherConfig{
		HomeDir:        filepath.Join(tmpRoot, ".aerotest"),
		UserHomeDir:    tmpRoot,
		HostOS:         "darwin",
		LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
		RunnerBundleID: bundleID,
		DeviceMajorVersionFunc: func(_ context.Context, _ string) int {
			return 18 // iOS 18 (within iOS 17-26)
		},
		CommandRunner: func(_ context.Context, binary string, args []string) ([]byte, error) {
			mu.Lock()
			call := append([]string{binary}, args...)
			runnerCalls = append(runnerCalls, call)
			mu.Unlock()
			if len(args) >= 2 && args[0] == "devicectl" && args[1] == "--version" {
				return []byte("355.28\n"), nil
			}
			return []byte("Launched process with pid 4321\n"), nil
		},
		CommandStarter: func(_ context.Context, _ string, _ []string, _ io.Writer) (ManagedProcess, error) {
			xcodebuildHits.Add(1)
			return nil, errors.New("xcodebuild should not be invoked when devicectl succeeds")
		},
		InitialWait:  40 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
	})
	defer launcher.Close()

	res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
		Serial:    udid,
		MJPEGPort: 9200,
	}, func(_ context.Context) bool {
		return probeHits.Add(1) >= 2
	})
	if err != nil {
		t.Fatalf("Launch() unexpected error: %v", err)
	}
	if !res.Started || !res.Reachable {
		t.Fatalf("expected Started=true Reachable=true via devicectl, got %+v", res)
	}
	if xcodebuildHits.Load() != 0 {
		t.Fatalf("expected 0 xcodebuild invocations, got %d", xcodebuildHits.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(runnerCalls) != 2 {
		t.Fatalf("expected 2 xcrun calls (--version + process launch), got %d: %+v", len(runnerCalls), runnerCalls)
	}
	wantLaunch := []string{
		"/usr/bin/xcrun",
		"devicectl", "device", "process", "launch",
		"--device", udid,
		"--environment-variables", `{"USE_PORT":"8100","MJPEG_SERVER_PORT":"9200"}`,
		bundleID,
	}
	if strings.Join(runnerCalls[1], "\x00") != strings.Join(wantLaunch, "\x00") {
		t.Fatalf("devicectl launch argv =\n  %q\nwant:\n  %q", runnerCalls[1], wantLaunch)
	}
}

func TestWDALauncher_PureGoInvalidServiceFallsBackToDevicectlAndXcodebuild(t *testing.T) {
	const (
		udid     = "00008140-000209400EF3001C"
		bundleID = "com.aerotest.WebDriverAgentRunner.xctrunner"
	)

	t.Run("purego_invalid_service_succeeds_via_devicectl", func(t *testing.T) {
		tmpRoot := t.TempDir()
		var (
			pureCalls      atomic.Int32
			devicectlCalls atomic.Int32
			xcodeCalls     atomic.Int32
		)

		launcher := NewWDALauncher(WDALauncherConfig{
			HomeDir:     filepath.Join(tmpRoot, ".aerotest"),
			UserHomeDir: tmpRoot,
			HostOS:      "darwin",
			LookPath:    func(file string) (string, error) { return "/usr/bin/" + file, nil },
			DiscoverRunnerFunc: func(_ context.Context, _ string) string {
				return bundleID
			},
			PureGoLauncher: func(_ context.Context, opts PureGoWDALaunchOptions) (*PureGoWDASession, error) {
				pureCalls.Add(1)
				return nil, errors.New("pure-go wda: dial testmanagerd control: lockdownd StartService failed: InvalidService")
			},
			CommandRunner: func(_ context.Context, _ string, args []string) ([]byte, error) {
				devicectlCalls.Add(1)
				if len(args) >= 2 && args[1] == "--version" {
					return []byte("397.24\n"), nil
				}
				return []byte("Launched WDA runner\n"), nil
			},
			CommandStarter: func(_ context.Context, _ string, _ []string, _ io.Writer) (ManagedProcess, error) {
				xcodeCalls.Add(1)
				return nil, errors.New("should not fall back to xcodebuild")
			},
			InitialWait:  30 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
		})
		defer launcher.Close()

		res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
			Serial: udid,
		}, func(_ context.Context) bool { return true })
		if err != nil {
			t.Fatalf("Launch() error: %v", err)
		}
		if !res.Started || !res.Reachable {
			t.Fatalf("expected Started=true Reachable=true via devicectl fallback, got %+v", res)
		}
		if pureCalls.Load() != 1 || devicectlCalls.Load() != 2 || xcodeCalls.Load() != 0 {
			t.Fatalf("unexpected call counts pure=%d devicectl=%d xcode=%d",
				pureCalls.Load(), devicectlCalls.Load(), xcodeCalls.Load())
		}
	})

	t.Run("devicectl_failure_logs_causes_and_falls_back_to_xcodebuild", func(t *testing.T) {
		tmpRoot := t.TempDir()
		aeroHome := filepath.Join(tmpRoot, ".aerotest")
		projPath := createValidXcodeproj(t, filepath.Join(aeroHome, "WebDriverAgent"))

		var (
			devicectlCalls atomic.Int32
			xcodeCalls     atomic.Int32
			probeCalls     atomic.Int32
		)

		launcher := NewWDALauncher(WDALauncherConfig{
			HomeDir:        aeroHome,
			UserHomeDir:    tmpRoot,
			HostOS:         "darwin",
			LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
			RunnerBundleID: bundleID,
			DeviceMajorVersionFunc: func(_ context.Context, _ string) int {
				return 26 // iOS 26
			},
			CommandRunner: func(_ context.Context, _ string, args []string) ([]byte, error) {
				devicectlCalls.Add(1)
				if len(args) >= 2 && args[1] == "--version" {
					return []byte("420.1\n"), nil
				}
				return []byte("ERROR: Unable to launch bundle (Untrusted Developer)"), errors.New("exit status 1")
			},
			CommandStarter: func(ctx context.Context, binary string, _ []string, output io.Writer) (ManagedProcess, error) {
				xcodeCalls.Add(1)
				if binary != "/usr/bin/xcodebuild" {
					return nil, fmt.Errorf("expected /usr/bin/xcodebuild, got %s", binary)
				}
				_, _ = io.WriteString(output, "xcodebuild fallback started\n")
				return newFakeManagedProc(ctx), nil
			},
			InitialWait:  30 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
		})
		defer launcher.Close()

		res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
			Serial: udid,
		}, func(_ context.Context) bool {
			return probeCalls.Add(1) >= 1
		})
		if err != nil {
			t.Fatalf("Launch() fallback error: %v", err)
		}
		if !res.Started || !res.Reachable || res.WDAProjectPath != projPath {
			t.Fatalf("expected xcodebuild fallback success, got %+v", res)
		}
		if devicectlCalls.Load() != 2 || xcodeCalls.Load() != 1 {
			t.Fatalf("expected devicectl=2 xcode=1, got devicectl=%d xcode=%d", devicectlCalls.Load(), xcodeCalls.Load())
		}
		joinedLogs := strings.Join(res.RecentLogs, "\n")
		if !strings.Contains(joinedLogs, "XC*.framework") || !strings.Contains(strings.ToLower(joinedLogs), "trust") {
			t.Fatalf("expected devicectl failure logs to mention XC*.framework and trusting certificate, got:\n%s", joinedLogs)
		}
	})

	t.Run("devicectl_host_shell_not_ready_falls_back_to_xcodebuild", func(t *testing.T) {
		tmpRoot := t.TempDir()
		aeroHome := filepath.Join(tmpRoot, ".aerotest")
		_ = createValidXcodeproj(t, filepath.Join(aeroHome, "WebDriverAgent"))

		var xcodeStarted atomic.Bool

		launcher := NewWDALauncher(WDALauncherConfig{
			HomeDir:        aeroHome,
			UserHomeDir:    tmpRoot,
			HostOS:         "darwin",
			LookPath:       func(file string) (string, error) { return "/usr/bin/" + file, nil },
			RunnerBundleID: bundleID,
			DeviceMajorVersionFunc: func(_ context.Context, _ string) int {
				return 17
			},
			CommandRunner: func(_ context.Context, _ string, args []string) ([]byte, error) {
				if len(args) >= 2 && args[1] == "--version" {
					return []byte("355.28\n"), nil
				}
				return []byte("Launched host app shell"), nil
			},
			CommandStarter: func(ctx context.Context, _ string, _ []string, _ io.Writer) (ManagedProcess, error) {
				xcodeStarted.Store(true)
				return newFakeManagedProc(ctx), nil
			},
			InitialWait:  25 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
		})
		defer launcher.Close()

		// Probe stays false during devicectl wait, then returns true once xcodebuild starts
		res, err := launcher.Launch(context.Background(), protocol.IOSWDALaunchPayload{
			Serial: udid,
		}, func(_ context.Context) bool {
			return xcodeStarted.Load()
		})
		if err != nil {
			t.Fatalf("Launch() error: %v", err)
		}
		if !xcodeStarted.Load() || !res.Started || !res.Reachable {
			t.Fatalf("expected fallback to xcodebuild after devicectl host-shell timeout, got %+v", res)
		}
		joinedLogs := strings.Join(res.RecentLogs, "\n")
		if !strings.Contains(joinedLogs, "XC*.framework") || !strings.Contains(strings.ToLower(joinedLogs), "trust") {
			t.Fatalf("expected diagnostic logs explaining XC*.framework and certificate trust, got:\n%s", joinedLogs)
		}
	})
}

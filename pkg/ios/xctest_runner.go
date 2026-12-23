package ios

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	serviceTestmanagerdSecure = "com.apple.testmanagerd.lockdown.secure"
	serviceTestmanagerdPlain  = "com.apple.testmanagerd.lockdown"
	serviceInstrumentsSecure  = "com.apple.instruments.remoteserver.DVTSecureSocketProxy"
	serviceInstrumentsPlain   = "com.apple.instruments.remoteserver"
	dtxProxyChannelIdentifier = "dtxproxy:XCTestManager_IDEInterface:XCTestManager_DaemonConnectionInterface"
	dtxProcessControlChannel  = "com.apple.instruments.server.services.processcontrol"
	xctestProtocolVersion     = int64(36)
)

// PureGoWDASession represents a live, zero-Xcode WebDriverAgent runner managed over pure-Go DTX channels.
// It satisfies ManagedProcess so WDALauncher can supervise its lifecycle identically to xcodebuild.
type PureGoWDASession struct {
	BundleID string
	PID      int64

	doneCh    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	exitErr   error
	closers   []io.Closer
}

// Wait blocks until the WDA runner stops or ctx is canceled.
func (s *PureGoWDASession) Wait() error {
	<-s.doneCh
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitErr
}

func (s *PureGoWDASession) close(err error) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.exitErr = err
		closers := append([]io.Closer(nil), s.closers...)
		s.mu.Unlock()
		for _, cl := range closers {
			if cl != nil {
				_ = cl.Close()
			}
		}
		close(s.doneCh)
	})
}

// PureGoWDALaunchOptions configures launching an installed WDA `.xctrunner` via pure-Go DTX without Xcode.
type PureGoWDALaunchOptions struct {
	Serial         string
	ProductVersion string
	BundleID       string // optional; auto-discovered via installation_proxy if empty
	WDAPort        int    // default 8100
	MJPEGPort      int    // default 9100
	DDIManager     *DDIManager
	LogOutput      io.Writer
}

// LaunchPureGoWDA starts an already-installed WebDriverAgentRunner on `opts.Serial` using 100% pure Go:
// 1. Ensures DeveloperDiskImage is mounted (auto-downloads iOS 12–16 DDI if missing);
// 2. Discovers the installed WDA `.xctrunner` bundle via installation_proxy;
// 3. Writes XCTestConfiguration into the WDA sandbox via house_arrest;
// 4. Launches WDA via DTX instruments processcontrol and authorizes/starts the test plan via testmanagerd.
func (c *USBMuxClient) LaunchPureGoWDA(ctx context.Context, opts PureGoWDALaunchOptions) (*PureGoWDASession, error) {
	serial := strings.TrimSpace(opts.Serial)
	if serial == "" {
		return nil, errors.New("pure-go wda: serial must not be empty")
	}
	wdaPort := opts.WDAPort
	if wdaPort <= 0 || wdaPort > 65535 {
		wdaPort = DefaultWDAPort
	}
	mjpegPort := opts.MJPEGPort
	if mjpegPort <= 0 || mjpegPort > 65535 {
		mjpegPort = DefaultWDAMJPEGPort
	}
	logf := func(format string, args ...any) {
		if opts.LogOutput != nil {
			_, _ = fmt.Fprintf(opts.LogOutput, "[pure-go-wda] "+format+"\n", args...)
		}
	}

	// Step 1: Discover product version if omitted & ensure DDI is mounted (iOS <= 16)
	ver := strings.TrimSpace(opts.ProductVersion)
	if ver == "" {
		if devID, err := c.ResolveDeviceID(ctx, serial); err == nil {
			if vals, qErr := c.QueryLockdowndValues(ctx, devID); qErr == nil {
				ver = strings.TrimSpace(vals.ProductVersion)
			}
		}
	}
	major := parseMajorVersion(ver)
	if major > 0 && major < 17 {
		mounted, mErr := c.LookupMountedDDI(ctx, serial)
		if mErr != nil || !mounted {
			logf("DeveloperDiskImage not mounted for iOS %s; resolving & mounting automatically...", ver)
			ddiMgr := opts.DDIManager
			if ddiMgr == nil {
				ddiMgr = NewDDIManager(DDIConfig{})
			}
			dmgPath, sigPath, dErr := ddiMgr.EnsureCompatibleDDI(ctx, ver, logf)
			if dErr != nil {
				return nil, fmt.Errorf("pure-go wda: ensure DDI for iOS %s: %w", ver, dErr)
			}
			if mountErr := c.MountDeveloperDiskImage(ctx, serial, dmgPath, sigPath); mountErr != nil {
				return nil, fmt.Errorf("pure-go wda: mount DDI for iOS %s: %w", ver, mountErr)
			}
			logf("DeveloperDiskImage mounted successfully (%s)", dmgPath)
		} else {
			logf("DeveloperDiskImage already mounted on device")
		}
	}

	// Step 2: Locate installed WDA app via installation_proxy
	var targetApp IOSAppInfo
	wantBundle := strings.TrimSpace(opts.BundleID)
	if wantBundle != "" {
		apps, err := c.ListApps(ctx, serial, false)
		if err != nil {
			return nil, fmt.Errorf("pure-go wda: list installed apps: %w", err)
		}
		found := false
		for _, app := range apps {
			if strings.EqualFold(app.BundleID, wantBundle) {
				targetApp = app
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("pure-go wda: bundle %q is not installed on device %s", wantBundle, serial)
		}
	} else {
		wdaApps, err := c.FindWDAApps(ctx, serial)
		if err != nil {
			return nil, fmt.Errorf("pure-go wda: discover WDA app: %w", err)
		}
		if len(wdaApps) == 0 {
			return nil, fmt.Errorf("pure-go wda: no WebDriverAgentRunner (.xctrunner) app installed on %s", serial)
		}
		targetApp = wdaApps[0]
	}
	logf("Resolved installed WDA bundle: %s (path=%s)", targetApp.BundleID, targetApp.Path)

	// Step 3: Write XCTestConfiguration into WDA container /tmp/ via house_arrest
	sessUUID := randomNSUUID()
	sessUUIDStr := formatNSUUID(sessUUID)
	xctestName := "WebDriverAgentRunner.xctest"
	prodModule := "WebDriverAgentRunner"

	// Derive xctest bundle name from app path if customized
	if base := path.Base(targetApp.Path); strings.HasSuffix(base, "-Runner.app") {
		prefix := strings.TrimSuffix(base, "-Runner.app")
		if prefix != "" {
			xctestName = prefix + ".xctest"
			prodModule = prefix
		}
	}

	testBundlePath := path.Join(targetApp.Path, "PlugIns", xctestName)
	cfgObj := xcTestConfiguration{
		SessionIdentifier:         sessUUID,
		TestBundleURL:             "file://" + testBundlePath,
		TestBundleRelativePath:    "PlugIns/" + xctestName,
		TargetApplicationBundleID: "",
		ProductModuleName:         prodModule,
	}
	cfgBytes, err := ArchiveNSKeyedObject(cfgObj)
	if err != nil {
		return nil, fmt.Errorf("pure-go wda: archive XCTestConfiguration: %w", err)
	}

	relCfgPath := fmt.Sprintf("/tmp/WebDriverAgentRunner-%s.xctestconfiguration", sessUUIDStr)
	haAFC, err := c.OpenHouseArrestContainer(ctx, serial, targetApp.BundleID)
	if err != nil {
		return nil, fmt.Errorf("pure-go wda: open house_arrest for %s: %w", targetApp.BundleID, err)
	}
	_ = haAFC.MakeDir("/tmp")
	writeErr := haAFC.WriteBytes(relCfgPath, cfgBytes)
	_ = haAFC.Close()
	if writeErr != nil {
		return nil, fmt.Errorf("pure-go wda: write %s into WDA container: %w", relCfgPath, writeErr)
	}

	deviceCfgPath := relCfgPath
	if targetApp.Container != "" {
		deviceCfgPath = path.Join(targetApp.Container, "tmp", path.Base(relCfgPath))
	}
	logf("Wrote XCTestConfiguration -> %s", deviceCfgPath)

	// Step 4: Connect to testmanagerd (control + test sessions) and instruments processcontrol
	dialFirst := func(services ...string) (net.Conn, string, error) {
		var lastErr error
		for _, svc := range services {
			conn, dErr := c.DialService(ctx, serial, svc)
			if dErr == nil {
				return conn, svc, nil
			}
			lastErr = dErr
		}
		return nil, "", lastErr
	}

	var closers []io.Closer
	cleanupOnErr := func() {
		for _, cl := range closers {
			if cl != nil {
				_ = cl.Close()
			}
		}
	}

	ctrlRawConn, tmSvc, err := dialFirst(serviceTestmanagerdSecure, serviceTestmanagerdPlain)
	if err != nil {
		return nil, fmt.Errorf("pure-go wda: dial testmanagerd control: %w", err)
	}
	closers = append(closers, ctrlRawConn)

	testRawConn, _, err := dialFirst(tmSvc)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: dial testmanagerd test session: %w", err)
	}
	closers = append(closers, testRawConn)

	instRawConn, _, err := dialFirst(serviceInstrumentsSecure, serviceInstrumentsPlain)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: dial instruments processcontrol: %w", err)
	}
	closers = append(closers, instRawConn)

	var testReadyOnce sync.Once
	testReadyCh := make(chan uint32, 1)
	var remoteChanCodeMu sync.Mutex
	remoteChanCode := uint32(1)

	var testDTX *dtxConn
	var testChan uint32

	handleTestManagerCallback := func(connName string, connRef func() *dtxConn) func(dtxIncomingMsg) {
		return func(msg dtxIncomingMsg) {
			sel := msg.Selector
			switch {
			case strings.Contains(sel, "_XCT_logDebugMessage:") || strings.Contains(sel, "_XCT_logMessage:"):
				if len(msg.AuxArgs) > 0 {
					line := strings.TrimSpace(fmt.Sprint(msg.AuxArgs[0]))
					if line != "" {
						logf("%s", line)
					}
				}
			case sel == "_requestChannelWithCode:identifier:":
				if len(msg.AuxArgs) > 0 {
					if code := asInt(msg.AuxArgs[0]); code > 0 {
						remoteChanCodeMu.Lock()
						remoteChanCode = uint32(code)
						remoteChanCodeMu.Unlock()
					}
				}
			case strings.Contains(sel, "_XCT_testRunnerReadyWithCapabilities:"):
				logf("WDA test runner ready (%s chan=%d), sending XCTestConfiguration", connName, msg.ChannelCode)
				if msg.ExpectsReply {
					if dc := connRef(); dc != nil {
						_ = dc.SendReply(msg, cfgObj)
					}
				}
				// iOS 14+ starts executing the test plan right after loading the bundle (~250ms after config reply).
				go func() {
					select {
					case <-time.After(350 * time.Millisecond):
						remoteChanCodeMu.Lock()
						rc := remoteChanCode
						remoteChanCodeMu.Unlock()
						testReadyOnce.Do(func() {
							testReadyCh <- uint32(-int32(rc))
							close(testReadyCh)
						})
					case <-ctx.Done():
					}
				}()
				return
			case strings.Contains(sel, "_XCT_testBundleReadyWithProtocolVersion:"):
				logf("WDA test bundle ready (%s chan=%d)", connName, msg.ChannelCode)
				if msg.ExpectsReply {
					if dc := connRef(); dc != nil {
						_ = dc.SendReply(msg, nil)
					}
				}
				remoteChanCodeMu.Lock()
				rc := remoteChanCode
				remoteChanCodeMu.Unlock()
				testReadyOnce.Do(func() {
					testReadyCh <- uint32(-int32(rc))
					close(testReadyCh)
				})
				return
			}
			if msg.ExpectsReply {
				if dc := connRef(); dc != nil {
					_ = dc.SendReply(msg, nil)
				}
			}
		}
	}

	var ctrlDTX *dtxConn
	ctrlDTX = newDTXConn(ctx, ctrlRawConn, handleTestManagerCallback("ctrl", func() *dtxConn { return ctrlDTX }))
	testDTX = newDTXConn(ctx, testRawConn, handleTestManagerCallback("test", func() *dtxConn { return testDTX }))
	instDTX := newDTXConn(ctx, instRawConn, func(msg dtxIncomingMsg) {
		if strings.Contains(msg.Selector, "outputReceived:fromProcess:atTime:") && len(msg.AuxArgs) > 0 {
			line := strings.TrimSpace(fmt.Sprint(msg.AuxArgs[0]))
			if line != "" {
				logf("%s", line)
			}
		}
		if msg.ExpectsReply {
			_ = msg.Identifier
		}
	})
	closers = append(closers, ctrlDTX, testDTX, instDTX)

	setupCtx, setupCancel := context.WithTimeout(ctx, 25*time.Second)
	defer setupCancel()

	// Initialize DTX capabilities & channels
	_ = ctrlDTX.NotifyCapabilities(setupCtx)
	_ = testDTX.NotifyCapabilities(setupCtx)
	_ = instDTX.NotifyCapabilities(setupCtx)

	ctrlChan, err := ctrlDTX.RequestChannel(setupCtx, dtxProxyChannelIdentifier)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: request ctrl channel: %w", err)
	}
	testChan, err = testDTX.RequestChannel(setupCtx, dtxProxyChannelIdentifier)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: request test channel: %w", err)
	}
	procChan, err := instDTX.RequestChannel(setupCtx, dtxProcessControlChannel)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: request processcontrol channel: %w", err)
	}

	// Step 5: Initiate testmanagerd sessions
	if _, err := ctrlDTX.Invoke(setupCtx, ctrlChan, "_IDE_initiateControlSessionWithProtocolVersion:", true, dtxObjArg(xctestProtocolVersion)); err != nil {
		logf("control session init note: %v", err)
	}

	clientID := formatNSUUID(randomNSUUID())
	if _, err := testDTX.Invoke(
		setupCtx,
		testChan,
		"_IDE_initiateSessionWithIdentifier:forClient:atPath:protocolVersion:",
		true,
		dtxObjArg(sessUUID),
		dtxObjArg(clientID),
		dtxObjArg("/Applications/Xcode.app"),
		dtxObjArg(xctestProtocolVersion),
	); err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: initiate test session: %w", err)
	}

	// Step 6: Launch WDA Runner process via instruments processcontrol
	envVars := map[string]string{
		"CA_ASSERT_MAIN_THREAD_TRANSACTIONS":  "0",
		"CA_DEBUG_TRANSACTIONS":               "0",
		"DYLD_FRAMEWORK_PATH":                 path.Join(targetApp.Path, "Frameworks") + ":/Developer/Library/Frameworks:/Developer/Library/PrivateFrameworks",
		"DYLD_LIBRARY_PATH":                   path.Join(targetApp.Path, "Frameworks") + ":/Developer/usr/lib",
		"MJPEG_SERVER_PORT":                   fmt.Sprintf("%d", mjpegPort),
		"NSUnbufferedIO":                      "YES",
		"OS_ACTIVITY_DT_MODE":                 "YES",
		"SQLITE_ENABLE_THREAD_ASSERTIONS":     "1",
		"USE_PORT":                            fmt.Sprintf("%d", wdaPort),
		"XCTestBundlePath":                    "PlugIns/" + xctestName,
		"XCTestConfigurationFilePath":         deviceCfgPath,
		"XCTestSessionIdentifier":             sessUUIDStr,
	}
	launchArgs := []string{
		"-NSTreatUnknownArgumentsAsOpen", "NO",
		"-ApplePersistenceIgnoreState", "YES",
	}
	launchOpts := map[string]any{
		"StartSuspendedKey": false,
		"ActivateSuspended": true,
	}

	pidMsg, err := instDTX.Invoke(
		setupCtx,
		procChan,
		"launchSuspendedProcessWithDevicePath:bundleIdentifier:environment:arguments:options:",
		true,
		dtxObjArg(""),
		dtxObjArg(targetApp.BundleID),
		dtxObjArg(envVars),
		dtxObjArg(launchArgs),
		dtxObjArg(launchOpts),
	)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("pure-go wda: launch %s failed: %w", targetApp.BundleID, err)
	}

	pid := int64(asInt(pidMsg.Object))
	logf("Launched %s (PID=%d, USE_PORT=%d, MJPEG=%d)", targetApp.BundleID, pid, wdaPort, mjpegPort)

	// Step 7: Authorize PID & start test plan execution
	if pid > 0 {
		if _, err := ctrlDTX.Invoke(setupCtx, ctrlChan, "_IDE_authorizeTestSessionWithProcessID:", true, dtxObjArg(pid)); err != nil {
			logf("authorizeTestSessionWithProcessID note: %v", err)
		}
		if _, err := ctrlDTX.Invoke(setupCtx, ctrlChan, "_IDE_initiateControlSessionForTestProcessID:protocolVersion:", true, dtxObjArg(pid), dtxObjArg(xctestProtocolVersion)); err != nil {
			// Best-effort for newer iOS versions; ignore if device already accepted control session
			_ = err
		}
	}

	// Kick off startExecutingTestPlan on the daemon's reverse proxy channel (0xFFFFFFFF)
	go func() {
		targetChan := uint32(-int32(testChan))
		select {
		case ch, ok := <-testReadyCh:
			if ok && ch != 0 {
				targetChan = ch
			}
		case <-time.After(4 * time.Second):
		case <-ctx.Done():
			return
		}
		execCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := testDTX.Invoke(execCtx, targetChan, "_IDE_startExecutingTestPlanWithProtocolVersion:", true, dtxObjArg(xctestProtocolVersion)); err != nil {
			if _, err2 := testDTX.Invoke(execCtx, testChan, "_IDE_startExecutingTestPlanWithProtocolVersion:", true, dtxObjArg(xctestProtocolVersion)); err2 != nil {
				logf("startExecutingTestPlan failed: %v / %v", err, err2)
			} else {
				logf("WDA test plan execution started")
			}
		} else {
			logf("WDA test plan execution started")
		}
	}()

	session := &PureGoWDASession{
		BundleID: targetApp.BundleID,
		PID:      pid,
		doneCh:   make(chan struct{}),
		closers:  closers,
	}

	// Supervise DTX channels until canceled or device disconnects
	go func() {
		select {
		case <-ctx.Done():
			if pid > 0 {
				kCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = instDTX.Invoke(kCtx, procChan, "killPid:", false, dtxObjArg(pid))
				cancel()
			}
			session.close(ctx.Err())
		case <-testDTX.Done():
			session.close(errors.New("testmanagerd connection closed"))
		case <-instDTX.Done():
			session.close(errors.New("instruments connection closed"))
		}
	}()

	return session, nil
}

func randomNSUUID() nsUUID {
	var u nsUUID
	_, _ = rand.Read(u[:])
	u[6] = (u[6] & 0x0f) | 0x40 // UUID v4
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

func formatNSUUID(u nsUUID) string {
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

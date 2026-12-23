package ios

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEncodeBinaryPlistRoundTripAndNSKeyedArchiver(t *testing.T) {
	u := randomNSUUID()
	cfg := xcTestConfiguration{
		SessionIdentifier:         u,
		TestBundleURL:             "file:///private/var/containers/Bundle/Application/1234/WebDriverAgentRunner-Runner.app/PlugIns/WebDriverAgentRunner.xctest",
		TestBundleRelativePath:    "PlugIns/WebDriverAgentRunner.xctest",
		TargetApplicationBundleID: "",
		ProductModuleName:         "WebDriverAgentRunner",
	}
	raw, err := ArchiveNSKeyedObject(cfg)
	if err != nil {
		t.Fatalf("ArchiveNSKeyedObject(xcTestConfiguration): %v", err)
	}
	if !bytes.HasPrefix(raw, []byte("bplist00")) {
		t.Fatalf("expected bplist00 magic prefix, got %q", string(raw[:min(8, len(raw))]))
	}
	decoded, err := decodeBinaryPlist(raw)
	if err != nil {
		t.Fatalf("decodeBinaryPlist roundtrip failed: %v", err)
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("expected root dict, got %T", decoded)
	}
	if root["$archiver"] != "NSKeyedArchiver" {
		t.Fatalf("unexpected $archiver: %v", root["$archiver"])
	}
	objs, ok := root["$objects"].([]any)
	if !ok || len(objs) < 5 {
		t.Fatalf("unexpected $objects length: %v", root["$objects"])
	}

	// Verify auxiliary encoding + decoding roundtrip
	auxBytes, err := encodeDTXAux([]dtxArg{
		dtxInt32Arg(1),
		dtxObjArg("com.apple.instruments.server.services.processcontrol"),
		dtxObjArg(map[string]string{"USE_PORT": "8100", "MJPEG_SERVER_PORT": "9100"}),
	})
	if err != nil {
		t.Fatalf("encodeDTXAux: %v", err)
	}
	args := decodeDTXAux(auxBytes)
	if len(args) != 3 {
		t.Fatalf("decodeDTXAux got %d args, want 3: %+v", len(args), args)
	}
	if args[0] != int64(1) {
		t.Fatalf("aux[0] = %v, want 1", args[0])
	}
	if args[1] != "com.apple.instruments.server.services.processcontrol" {
		t.Fatalf("aux[1] = %v", args[1])
	}
	envMap, ok := args[2].(map[string]any)
	if !ok || envMap["USE_PORT"] != "8100" {
		t.Fatalf("aux[2] = %#v, want USE_PORT=8100", args[2])
	}
}

// TestLiveIOSZeroXcodeLaunch is an opt-in live hardware test (set AEROTEST_LIVE_IOS_UDID=<udid>)
// verifying PairRecord -> TLS lockdownd -> installation_proxy -> syslog -> DDI mount -> pure-Go WDA launch -> WDA /status + screenshot.
func TestLiveIOSZeroXcodeLaunch(t *testing.T) {
	udid := strings.TrimSpace(os.Getenv("AEROTEST_LIVE_IOS_UDID"))
	if udid == "" {
		t.Skip("set AEROTEST_LIVE_IOS_UDID to run live USB iOS hardware verification")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	mux := NewUSBMuxClient("")

	// 1. ReadPairRecord & Lockdownd TLS
	pr, err := mux.ReadPairRecord(ctx, udid)
	if err != nil {
		t.Fatalf("ReadPairRecord(%s): %v", udid, err)
	}
	t.Logf("ReadPairRecord OK: HostID=%s certLen=%d", pr.HostID, len(pr.HostCertificate))

	// 2. installation_proxy ListApps & FindWDAApps
	apps, err := mux.ListApps(ctx, udid, false)
	if err != nil {
		t.Fatalf("ListApps(%s): %v", udid, err)
	}
	t.Logf("ListApps OK: found %d user apps", len(apps))
	wdaApps, err := mux.FindWDAApps(ctx, udid)
	if err != nil {
		t.Fatalf("FindWDAApps(%s): %v", udid, err)
	}
	for _, a := range wdaApps {
		t.Logf("  Discovered WDA candidate: bundle=%s name=%s path=%s container=%s", a.BundleID, a.Name, a.Path, a.Container)
	}
	if len(wdaApps) == 0 {
		t.Fatalf("no WDA app found on device %s", udid)
	}

	// 3. syslog_relay quick capture
	sysLines, err := mux.DumpSyslog(ctx, udid, 10, 1200*time.Millisecond)
	if err != nil {
		t.Logf("DumpSyslog note: %v", err)
	} else {
		t.Logf("DumpSyslog OK: captured %d lines", len(sysLines))
	}

	// 4. Launch WDA via pure-Go DTX (NO Xcode!)
	var logBuf bytes.Buffer
	launchCtx, launchCancel := context.WithCancel(ctx)
	defer launchCancel()

	sess, err := mux.LaunchPureGoWDA(launchCtx, PureGoWDALaunchOptions{
		Serial:     udid,
		DDIManager: NewDDIManager(DDIConfig{}),
		LogOutput:  &logBuf,
	})
	if err != nil {
		t.Fatalf("LaunchPureGoWDA failed: %v\nLogs:\n%s", err, logBuf.String())
	}
	t.Logf("LaunchPureGoWDA returned: bundle=%s pid=%d", sess.BundleID, sess.PID)

	// 5. Poll WDA /status directly over pure-Go usbmuxd port 8100!
	wda := NewWDAClient(udid, mux, WDAEndpoint{})
	deadline := time.Now().Add(25 * time.Second)
	var ready bool
	for time.Now().Before(deadline) {
		st, pErr := wda.ProbeStatus(ctx)
		if pErr == nil && st.Reachable {
			t.Logf("WDA REACHABLE ZERO-XCODE! os=%s session=%s msg=%s", st.OSVersion, st.SessionID, st.Message)
			ready = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("Pure-Go WDA Logs:\n%s", logBuf.String())
	if !ready {
		t.Fatalf("WDA did not become reachable on USB port 8100 within 25s")
	}

	// 6. Verify live screenshot capture from WDA!
	shotB64, err := wda.Screenshot(ctx)
	if err != nil {
		t.Fatalf("WDA Screenshot failed: %v", err)
	}
	t.Logf("WDA Screenshot OK: %d base64 chars!", len(shotB64))

	// Clean shutdown
	launchCancel()
	_ = sess.Wait()
}

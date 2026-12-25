package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/ios"
	"github.com/yingshuaichen/aero-ios/pkg/mcp"
	"github.com/yingshuaichen/aero-ios/pkg/protocol"
	"github.com/yingshuaichen/aero-ios/pkg/server"
)

// version can be overridden at build time via -ldflags "-X main.version=0.3.3".
var version = "0.3.3"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch cmd {
	case "up", "serve":
		return runServe(ctx, rest)
	case "mcp":
		return runMCP(ctx, rest)
	case "devices", "device", "ls":
		return runDevices(ctx, rest)
	case "doctor":
		return runDoctor(ctx, rest)
	case "status":
		return runStatus(ctx, rest)
	case "screenshot", "shot":
		return runScreenshot(ctx, rest)
	case "ui-tree", "tree":
		return runUITree(ctx, rest)
	case "tap":
		return runTap(ctx, rest)
	case "swipe":
		return runSwipe(ctx, rest)
	case "input":
		return runInput(ctx, rest)
	case "key":
		return runKey(ctx, rest)
	case "app", "apps":
		return runApp(ctx, rest)
	case "logs":
		return runLogs(ctx, rest)
	case "crashes", "crash":
		return runCrashes(ctx, rest)
	case "file", "files":
		return runFile(ctx, rest)
	case "webview", "webviews":
		return runWebView(ctx, rest)
	case "skill":
		return runSkill(rest)
	case "wda":
		return runWDA(ctx, rest)
	case "version", "-v", "--version":
		fmt.Printf("aero-ios %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	case "help", "-h", "--help":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-ios: unknown command %q (run `aero-ios help`)\n", cmd)
		return 2
	}
}

func runServe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios up", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8787", "HTTP/WebSocket listen address")
	noOpen := fs.Bool("no-open", false, "Do not auto-open browser")
	cmioBin := fs.String("cmio-bin", "", "Optional path to aero-ios-cmio helper binary")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr := ios.NewManager(ios.ManagerConfig{
		EnableCMIO:     runtime.GOOS == "darwin",
		CMIOHelperPath: *cmioBin,
	})
	srv, err := server.New(server.Config{
		Version: version,
		Manager: mgr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios up: %v\n", err)
		return 1
	}
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	urlStr := "http://" + *listen
	if strings.HasPrefix(*listen, ":") {
		urlStr = "http://127.0.0.1" + *listen
	} else if strings.HasPrefix(*listen, "0.0.0.0:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "0.0.0.0:")
	} else if strings.HasPrefix(*listen, "[::]:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "[::]:")
	}
	fmt.Printf("aero-ios %s listening on %s\n", version, urlStr)
	fmt.Printf("  Web Remote (60fps H.264 + 48kHz Audio · Multi-Tab Pool): %s\n", urlStr)
	fmt.Printf("  Streamable HTTP MCP Endpoint:                            %s/api/v1/mcp\n", urlStr)

	if !*noOpen && !strings.EqualFold(os.Getenv("CI"), "true") {
		go func() {
			time.Sleep(350 * time.Millisecond)
			openBrowser(urlStr)
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios up: %v\n", err)
			return 1
		}
		return 0
	}
}

func runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 && strings.EqualFold(args[0], "install") {
		fs := flag.NewFlagSet("aero-ios mcp install", flag.ContinueOnError)
		client := fs.String("client", "print", "Target client: "+mcp.SupportedMCPClients)
		configPath := fs.String("config", "", "Explicit target MCP JSON config file path")
		name := fs.String("name", "aero-ios", "Entry name under mcpServers")
		dryRun := fs.Bool("dry-run", false, "Preview without modifying files")
		useNPX := fs.Bool("npx", false, "Register portable 'npx -y aero-ios mcp' command instead of absolute binary path")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		res, err := mcp.InstallClientConfig(mcp.InstallOptions{
			Client:     *client,
			ConfigPath: *configPath,
			Name:       *name,
			DryRun:     *dryRun,
			UseNPX:     *useNPX,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios mcp install: %v\n", err)
			return 1
		}
		return printJSON(res)
	}

	fs := flag.NewFlagSet("aero-ios mcp", flag.ContinueOnError)
	defaultServer := strings.TrimSpace(os.Getenv("AERO_IOS_SERVER_URL"))
	if defaultServer == "" {
		defaultServer = mcp.DefaultLocalServerURL
	}
	serverURL := fs.String("server", defaultServer, "Running aero-ios server URL to share USB/stream pool if available (env: AERO_IOS_SERVER_URL)")
	direct := fs.Bool("direct", false, "Force headless direct USB/Simulator mode without probing running aero-ios up server")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	srv := mcp.NewServer(version, mgr)
	if err := srv.ServeStdioSmart(ctx, *serverURL, *direct, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios mcp: %v\n", err)
		return 1
	}
	return 0
}

func runDevices(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios devices", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	list, err := mgr.DiscoverDevices(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios devices: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(map[string]any{"devices": list, "count": len(list)})
	}
	if len(list) == 0 {
		fmt.Println("No iOS devices or booted simulators found.")
		return 0
	}
	for _, d := range list {
		fmt.Printf("%-42s  %-18s  iOS %-7s  %-6s  %dx%d\n",
			d.Serial, d.Model, d.EffectiveOSVersion(), d.EffectiveConnectionType(), d.Width, d.Height)
	}
	return 0
}

func runDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios doctor", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	checks := mgr.Doctor(ctx)
	if *jsonOut {
		return printJSON(map[string]any{"version": version, "checks": checks})
	}
	for _, c := range checks {
		fmt.Printf("[%s] %-12s %s\n", strings.ToUpper(c.Status), c.ID, c.Summary)
		if c.Hint != "" {
			fmt.Printf("      hint: %s\n", c.Hint)
		}
	}
	return 0
}

func runStatus(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios status", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID (optional if 1 device online)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	st, err := mgr.InspectControlStatus(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios status: %v\n", err)
		return 1
	}
	return printJSON(st)
}

func runScreenshot(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios screenshot", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	outPath := fs.String("out", "screenshot.png", "Output image file path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	raw, mime, err := mgr.Screenshot(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios screenshot: %v\n", err)
		return 1
	}
	if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios screenshot: %v\n", err)
		return 1
	}
	fmt.Printf("saved %d bytes (%s) -> %s\n", len(raw), mime, *outPath)
	return 0
}

func runUITree(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios ui-tree", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	jsonOut := fs.Bool("json", false, "Emit full JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	tree, err := mgr.DumpUI(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios ui-tree: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(tree)
	}
	fmt.Printf("snapshot=%s source=%s size=%dx%d elements=%d\n",
		tree.SnapshotID, tree.DumpSource, tree.Width, tree.Height, len(tree.CompactElements))
	for _, el := range tree.CompactElements {
		label := el.Text
		if label == "" {
			label = el.ContentDesc
		}
		if label == "" {
			label = el.ResourceID
		}
		fmt.Printf("  %-5s  (%4d,%4d)  %-28s  %s\n", el.Ref, el.CenterX, el.CenterY, el.ClassName, label)
	}
	return 0
}

func runTap(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios tap", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	snapID := fs.String("snapshot", "", "Expected snapshotId anti-popup guard")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios tap [--serial UDID] [--snapshot snap_xxx] <#E1 | x y>")
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	if len(pos) == 1 && (strings.HasPrefix(pos[0], "#") || strings.HasPrefix(strings.ToUpper(pos[0]), "E")) {
		el, err := mgr.TapRef(ctx, *serial, pos[0], *snapID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios tap: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "tapped": el})
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios tap <#E1 | x y>")
		return 2
	}
	x, err1 := strconv.Atoi(pos[0])
	y, err2 := strconv.Atoi(pos[1])
	if err1 != nil || err2 != nil {
		fmt.Fprintln(os.Stderr, "aero-ios tap: invalid coordinates")
		return 2
	}
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: *serial,
		Action: protocol.AutomationActionTap,
		X:      x,
		Y:      y,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios tap: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "x": x, "y": y, "message": res.Message})
}

func runSwipe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios swipe", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	dur := fs.Int("duration", 300, "Swipe duration in ms")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) != 4 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios swipe [--serial UDID] [--duration 300] <x1> <y1> <x2> <y2>")
		return 2
	}
	vals := make([]int, 4)
	for i := 0; i < 4; i++ {
		v, err := strconv.Atoi(pos[i])
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios swipe: invalid integer %q\n", pos[i])
			return 2
		}
		vals[i] = v
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial:     *serial,
		Action:     protocol.AutomationActionSwipe,
		X:          vals[0],
		Y:          vals[1],
		EndX:       vals[2],
		EndY:       vals[3],
		DurationMs: *dur,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios swipe: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "message": res.Message})
}

func runInput(ctx context.Context, args []string) int {
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	return runInputWith(ctx, args, mgr.InputRef)
}

func runInputWith(
	ctx context.Context,
	args []string,
	inputFn func(ctx context.Context, serial, ref, expectedSnapshotID, text string) error,
) int {
	fs := flag.NewFlagSet("aero-ios input", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	ref := fs.String("ref", "", "Optional compact element ref (#E1) to tap and focus before typing")
	snap := fs.String("snapshot", "", "Optional expected snapshotId anti-popup guard")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	text := strings.Join(fs.Args(), " ")
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(os.Stderr, "usage: aero-ios input [--serial UDID] [--ref #E1] [--snapshot snap_xxx] <text>")
		return 2
	}
	if err := inputFn(ctx, *serial, *ref, *snap, text); err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios input: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true})
}

func runKey(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios key", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios key [--serial UDID] <home|volume_up|volume_down|lock>")
		return 2
	}
	code := 3
	switch strings.ToLower(fs.Arg(0)) {
	case "home":
		code = 3
	case "volume_up", "volup":
		code = 24
	case "volume_down", "voldown":
		code = 25
	case "lock", "power":
		code = 26
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial:  *serial,
		Action:  protocol.AutomationActionKeyEvent,
		KeyCode: code,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios key: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "keyCode": code, "message": res.Message})
}

func runApp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios app <list|install|launch|stop|uninstall> [flags] [arg]")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-ios app "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	includeSys := fs.Bool("system", false, "Include system apps (for list)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	switch sub {
	case "list", "ls":
		apps, err := mgr.ListApps(ctx, *serial, *includeSys)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios app list: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"apps": apps, "count": len(apps)})
	case "install":
		if fs.NArg() == 0 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios app install [--serial UDID] <path.ipa|path.app>")
			return 2
		}
		if err := mgr.InstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios app install: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "installed": fs.Arg(0)})
	case "launch", "start":
		if fs.NArg() == 0 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios app launch [--serial UDID] <bundleId>")
			return 2
		}
		if err := mgr.LaunchApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios app launch: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "bundleId": fs.Arg(0)})
	case "stop", "terminate":
		if fs.NArg() == 0 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios app stop [--serial UDID] <bundleId>")
			return 2
		}
		if err := mgr.TerminateApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios app stop: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "bundleId": fs.Arg(0)})
	case "uninstall", "rm":
		if fs.NArg() == 0 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios app uninstall [--serial UDID] <bundleId>")
			return 2
		}
		if err := mgr.UninstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios app uninstall: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "bundleId": fs.Arg(0)})
	default:
		fmt.Fprintf(os.Stderr, "aero-ios app: unknown subcommand %q\n", sub)
		return 2
	}
}

func runLogs(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-ios logs", flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	maxLines := fs.Int("lines", 100, "Max syslog lines to capture")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	lines, err := mgr.DumpLogs(ctx, *serial, *maxLines, 2*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios logs: %v\n", err)
		return 1
	}
	for _, ln := range lines {
		fmt.Println(ln)
	}
	return 0
}

func runCrashes(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios crashes <list|read> [--serial UDID] [crashName]")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-ios crashes "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	maxItems := fs.Int("limit", 30, "Max crash reports to list")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	switch sub {
	case "list", "ls":
		list, err := mgr.ListCrashes(ctx, *serial, *maxItems)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios crashes list: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"crashes": list, "count": len(list)})
	case "read", "cat":
		if fs.NArg() == 0 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios crashes read [--serial UDID] <name.ips>")
			return 2
		}
		content, err := mgr.ReadCrash(ctx, *serial, fs.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios crashes read: %v\n", err)
			return 1
		}
		fmt.Println(content)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-ios crashes: unknown subcommand %q\n", sub)
		return 2
	}
}

func runSkill(args []string) int {
	if len(args) == 0 || !strings.EqualFold(args[0], "install") {
		fmt.Fprintln(os.Stderr, "usage: aero-ios skill install --target <"+mcp.SupportedSkillTargets+"> [--dir <path>]")
		return 2
	}
	fs := flag.NewFlagSet("aero-ios skill install", flag.ContinueOnError)
	target := fs.String("target", "", "AI tool target: "+mcp.SupportedSkillTargets)
	dir := fs.String("dir", "", "Target directory when --target=dir")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	res, err := mcp.InstallSkill(mcp.SkillInstallOptions{Target: *target, Dir: *dir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-ios skill install: %v\n", err)
		return 1
	}
	return printJSON(res)
}

func runFile(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios file <ls|push|pull> [flags] [args]")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-ios file "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	switch sub {
	case "ls", "list":
		dir := "/"
		if fs.NArg() > 0 {
			dir = fs.Arg(0)
		}
		entries, err := mgr.ListFiles(ctx, *serial, dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios file ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"path": dir, "entries": entries})
	case "push":
		if fs.NArg() < 2 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios file push [--serial UDID] <localFile> <remoteDir>")
			return 2
		}
		res, err := mgr.PushFile(ctx, *serial, fs.Arg(0), fs.Arg(1))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios file push: %v\n", err)
			return 1
		}
		return printJSON(res)
	case "pull":
		if fs.NArg() < 2 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios file pull [--serial UDID] <remotePath> <localOutPath>")
			return 2
		}
		raw, err := mgr.PullFile(ctx, *serial, fs.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios file pull: %v\n", err)
			return 1
		}
		if err := os.WriteFile(fs.Arg(1), raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios file pull: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "remotePath": fs.Arg(0), "localPath": fs.Arg(1), "sizeBytes": len(raw)})
	default:
		fmt.Fprintf(os.Stderr, "aero-ios file: unknown subcommand %q\n", sub)
		return 2
	}
}

func runWebView(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios webview <list|eval> [--serial UDID] [--proxy http://127.0.0.1:9222] [targetId] [expression]")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-ios webview "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	proxy := fs.String("proxy", "", "Optional ios_webkit_debug_proxy URL")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	switch sub {
	case "list", "ls":
		list, err := mgr.ListWebViews(ctx, *serial, *proxy)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios webview list: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"webviews": list, "count": len(list)})
	case "eval":
		if fs.NArg() < 2 {
			fmt.Fprintln(os.Stderr, "usage: aero-ios webview eval [--serial UDID] <targetId> <jsExpression>")
			return 2
		}
		res, err := mgr.EvalWebViewJS(ctx, *serial, *proxy, fs.Arg(0), strings.Join(fs.Args()[1:], " "))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios webview eval: %v\n", err)
			return 1
		}
		return printJSON(res)
	default:
		fmt.Fprintf(os.Stderr, "aero-ios webview: unknown subcommand %q\n", sub)
		return 2
	}
}

func runWDA(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-ios wda <status|up> [--serial UDID] [--project /path/to/WebDriverAgent.xcodeproj]")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-ios wda "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "Device UDID")
	project := fs.String("project", "", "Optional WebDriverAgent.xcodeproj path")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := ios.NewManager(ios.ManagerConfig{EnableCMIO: runtime.GOOS == "darwin"})
	switch sub {
	case "status":
		st, err := mgr.WDAStatus(ctx, *serial)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios wda status: %v\n", err)
			return 1
		}
		return printJSON(st)
	case "up", "launch":
		res, err := mgr.LaunchWDA(ctx, protocol.IOSWDALaunchPayload{
			Serial:      *serial,
			ProjectPath: *project,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-ios wda up: %v\n", err)
			return 1
		}
		return printJSON(res)
	default:
		fmt.Fprintf(os.Stderr, "aero-ios wda: unknown subcommand %q\n", sub)
		return 2
	}
}

func printJSON(v any) int {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "json encode error: %v\n", err)
		return 1
	}
	return 0
}

func openBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Start()
}

func printUsage() {
	fmt.Printf(`aero-ios %s — Pure-Go iOS 15–27+ CLI, 60fps H.264 + 48kHz Audio Remote Pool, Go SDK & MCP Server

Usage:
  aero-ios up [--listen 127.0.0.1:8787] [--no-open]   Start 60fps WebCodecs + 48kHz Audio Remote UI, Multi-Tab Pool, Grid Wall & HTTP MCP
  aero-ios mcp [--server URL] [--direct]              Run stdio MCP Server (auto-shares running 'aero-ios up' pool or runs headless)
  aero-ios mcp install --client <cursor|claude-code|codex|antigravity|trae|trae-cn|windsurf|vscode|cline|roo-code|kiro|gemini-cli|qwen-code|opencode|cherry-studio|print> [--npx]
  aero-ios skill install --target <codex|claude-code|antigravity|cursor|trae|windsurf|gemini-cli|qwen-code|opencode|agents|dir>
  aero-ios devices [--json]                           List attached iOS physical devices & booted Xcode Simulators
  aero-ios doctor [--json]                            Check usbmuxd, CoreMediaIO helper, xcrun & online devices
  aero-ios status [--serial UDID]                     Inspect active zero-WDA / CoreDevice / CMIO / WDA engine status
  aero-ios screenshot [--serial UDID] [--out a.png]   Capture zero-WDA CoreMediaIO / screenshotr / WDA / Simulator PNG
  aero-ios ui-tree [--serial UDID] [--json]           Dump compact #E1..#En UI tree + snapshotId (SpringBoard OOM safe)
  aero-ios tap [--serial UDID] [--snapshot ID] <#E1 | x y>
  aero-ios swipe [--serial UDID] <x1> <y1> <x2> <y2>
  aero-ios input [--serial UDID] [--ref #E1] [--snapshot ID] <text>
  aero-ios key [--serial UDID] <home|volume_up|volume_down|lock>
  aero-ios app <list|install|launch|stop|uninstall>
  aero-ios logs [--serial UDID] [--lines 100]
  aero-ios crashes <list|read> [--serial UDID] [name.ips]
  aero-ios file <ls|push|pull>
  aero-ios webview <list|eval> [--serial UDID]
  aero-ios wda <status|up>
  aero-ios version
`, version)
}

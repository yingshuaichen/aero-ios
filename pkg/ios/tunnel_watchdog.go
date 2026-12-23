package ios

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// IOSHealthIssue categorizes iOS 15-18+ CoreDevice / RemoteXPC / WDA watchdog probe failures.
type IOSHealthIssue string

const (
	IOSIssueNone                  IOSHealthIssue = ""
	IOSIssueDeviceLocked          IOSHealthIssue = "device_locked"
	IOSIssueDeveloperModeDisabled IOSHealthIssue = "developer_mode_disabled"
	IOSIssueUntrustedPairing      IOSHealthIssue = "untrusted_pairing"
	IOSIssueTunnelDown            IOSHealthIssue = "tunnel_down"
	IOSIssueWDADown               IOSHealthIssue = "wda_down"
)

const (
	defaultWatchdogInitialBackoff = 1 * time.Second
	defaultWatchdogMaxBackoff     = 30 * time.Second
	defaultWatchdogPollInterval   = 5 * time.Second
)

// TunnelWatchdogConfig configures the pure-Go iOS 15-18+ CoreDevice/RemoteXPC tunnel & WDA watchdog.
type TunnelWatchdogConfig struct {
	Now            func() time.Time
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	ProbeTunnel    func(ctx context.Context, udid string) error
	ProbeWDA       func(ctx context.Context, udid string) (bool, error)
	RelaunchWDA    func(ctx context.Context, udid string) error
}

// TunnelWatchdogStatus represents the real-time health & self-healing state for a single iOS UDID.
type TunnelWatchdogStatus struct {
	UDID             string                         `json:"udid"`
	SupervisorState  protocol.DeviceSupervisorState `json:"supervisorState"`
	Issue            IOSHealthIssue                 `json:"issue,omitempty"`
	Reason           string                         `json:"reason,omitempty"`
	TunnelHealthy    bool                           `json:"tunnelHealthy"`
	WDAReachable     bool                           `json:"wdaReachable"`
	RecoveryAttempts int                            `json:"recoveryAttempts,omitempty"`
	NextRetryAt      int64                          `json:"nextRetryAt,omitempty"`
	CheckedAt        int64                          `json:"checkedAt"`
}

type watchdogDeviceState struct {
	status      TunnelWatchdogStatus
	nextRetryAt time.Time
	relaunching bool
}

// TunnelWatchdog continuously monitors iOS 17/18+ CoreDevice/RemoteXPC tunnels and WDA `/status`
// in pure Go (zero Python dependencies), distinguishes lock-screen / developer-mode / untrusted states,
// and triggers exponential-backoff WDA relaunch when WDA drops.
type TunnelWatchdog struct {
	nowFn          func() time.Time
	initialBackoff time.Duration
	maxBackoff     time.Duration
	probeTunnel    func(ctx context.Context, udid string) error
	probeWDA       func(ctx context.Context, udid string) (bool, error)
	relaunchWDA    func(ctx context.Context, udid string) error

	mu      sync.RWMutex
	devices map[string]*watchdogDeviceState
}

// NewTunnelWatchdog constructs a pure-Go iOS tunnel and WDA watchdog.
func NewTunnelWatchdog(cfg TunnelWatchdogConfig) *TunnelWatchdog {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = defaultWatchdogInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultWatchdogMaxBackoff
	}
	return &TunnelWatchdog{
		nowFn:          nowFn,
		initialBackoff: initBackoff,
		maxBackoff:     maxBackoff,
		probeTunnel:    cfg.ProbeTunnel,
		probeWDA:       cfg.ProbeWDA,
		relaunchWDA:    cfg.RelaunchWDA,
		devices:        make(map[string]*watchdogDeviceState),
	}
}

// ClassifyIOSHealthError maps low-level lockdownd / CoreDevice / RemoteXPC / WDA errors
// into actionable issue codes, supervisor states, and clear Chinese user guidance.
func ClassifyIOSHealthError(err error) (IOSHealthIssue, protocol.DeviceSupervisorState, string) {
	if err == nil {
		return IOSIssueNone, protocol.SupervisorStateReady, ""
	}
	lower := strings.ToLower(err.Error())

	switch {
	case strings.Contains(lower, "passwordprotected") ||
		strings.Contains(lower, "devicelocked") ||
		strings.Contains(lower, "device_locked") ||
		strings.Contains(lower, "passcode") ||
		strings.Contains(lower, "locked"):
		return IOSIssueDeviceLocked, protocol.SupervisorStateUnauthorized, "iOS 设备当前处于锁屏状态，请先在真机上解锁屏幕以恢复投屏与自动化"

	case strings.Contains(lower, "developermode") ||
		strings.Contains(lower, "developer mode") ||
		strings.Contains(lower, "developer_mode"):
		return IOSIssueDeveloperModeDisabled, protocol.SupervisorStateUnauthorized, "iOS 16+ 尚未开启开发者模式，请在手机「设置 → 隐私与安全性 → 开发者模式」中开启并重启设备"

	case strings.Contains(lower, "invalidhostid") ||
		strings.Contains(lower, "userdeniedpairing") ||
		strings.Contains(lower, "pairrecord") ||
		strings.Contains(lower, "not paired") ||
		strings.Contains(lower, "untrusted") ||
		strings.Contains(lower, "trust"):
		return IOSIssueUntrustedPairing, protocol.SupervisorStateUnauthorized, "iOS 设备尚未信任此电脑，请在手机弹窗点击「信任」并输入锁屏密码完成配对"

	default:
		return IOSIssueTunnelDown, protocol.SupervisorStateRecovering, "iOS CoreDevice / RemoteXPC 隧道连接异常，正在指数退避自动恢复"
	}
}

// CheckOnce runs one pure-Go health check cycle for udid (tunnel probe -> WDA probe -> backoff relaunch if needed).
// Context cancellation is never misclassified as a hardware fault.
func (w *TunnelWatchdog) CheckOnce(ctx context.Context, udid string) TunnelWatchdogStatus {
	key := strings.ToLower(strings.TrimSpace(udid))
	if ctx.Err() != nil {
		if existing, ok := w.Status(udid); ok {
			return existing
		}
		return TunnelWatchdogStatus{UDID: udid, SupervisorState: protocol.SupervisorStateProbing}
	}

	now := w.nowFn()
	_ = w.getOrCreateState(key, udid)

	// Step 1: Probe CoreDevice / RemoteXPC / usbmuxd tunnel health.
	if w.probeTunnel != nil {
		if err := w.probeTunnel(ctx, udid); err != nil {
			if ctx.Err() != nil {
				if existing, ok := w.Status(udid); ok {
					return existing
				}
				return TunnelWatchdogStatus{UDID: udid, SupervisorState: protocol.SupervisorStateProbing}
			}
			issue, supState, reason := ClassifyIOSHealthError(err)
			return w.recordIssue(key, udid, now, false, false, issue, supState, reason, supState == protocol.SupervisorStateRecovering)
		}
	}

	// Step 2: Probe WDA /status health.
	if w.probeWDA != nil {
		reachable, err := w.probeWDA(ctx, udid)
		if ctx.Err() != nil {
			if existing, ok := w.Status(udid); ok {
				return existing
			}
			return TunnelWatchdogStatus{UDID: udid, SupervisorState: protocol.SupervisorStateProbing}
		}
		if err == nil && reachable {
			return w.recordReady(key, udid, now)
		}
		if err != nil {
			issue, supState, reason := ClassifyIOSHealthError(err)
			if supState == protocol.SupervisorStateUnauthorized {
				return w.recordIssue(key, udid, now, true, false, issue, supState, reason, false)
			}
		}

		// WDA is down while tunnel is healthy -> trigger exponential-backoff auto-relaunch with per-UDID concurrency guard.
		shouldRelaunch := false
		w.mu.Lock()
		cur := w.devices[key]
		if cur != nil && !cur.relaunching && (cur.nextRetryAt.IsZero() || !now.Before(cur.nextRetryAt)) && w.relaunchWDA != nil {
			cur.relaunching = true
			shouldRelaunch = true
		}
		w.mu.Unlock()

		if shouldRelaunch {
			launchErr := w.relaunchWDA(ctx, udid)
			w.mu.Lock()
			if cur := w.devices[key]; cur != nil {
				cur.relaunching = false
			}
			w.mu.Unlock()

			if ctx.Err() != nil {
				if existing, ok := w.Status(udid); ok {
					return existing
				}
				return TunnelWatchdogStatus{UDID: udid, SupervisorState: protocol.SupervisorStateProbing}
			}
			if launchErr == nil {
				// Re-probe WDA immediately after successful relaunch.
				okNow, probeErr := w.probeWDA(ctx, udid)
				if ctx.Err() != nil {
					if existing, ok := w.Status(udid); ok {
						return existing
					}
					return TunnelWatchdogStatus{UDID: udid, SupervisorState: protocol.SupervisorStateProbing}
				}
				if probeErr == nil && okNow {
					return w.recordReady(key, udid, now)
				}
			} else {
				issue, supState, reason := ClassifyIOSHealthError(launchErr)
				if supState == protocol.SupervisorStateUnauthorized {
					return w.recordIssue(key, udid, now, true, false, issue, supState, reason, false)
				}
			}
			return w.recordIssue(key, udid, now, true, false, IOSIssueWDADown, protocol.SupervisorStateRecovering, "WDA 服务掉线，正在按指数退避自动重拉起", true)
		}

		// Still inside backoff cooldown or concurrent relaunch in progress: preserve existing recovering status.
		w.mu.Lock()
		cur = w.devices[key]
		if cur == nil {
			cur = &watchdogDeviceState{status: TunnelWatchdogStatus{UDID: udid}}
			w.devices[key] = cur
		}
		cur.status.TunnelHealthy = true
		cur.status.WDAReachable = false
		cur.status.Issue = IOSIssueWDADown
		cur.status.SupervisorState = protocol.SupervisorStateRecovering
		if cur.status.Reason == "" {
			cur.status.Reason = "WDA 服务掉线，等待退避窗口自动重拉起"
		}
		cur.status.CheckedAt = now.UnixMilli()
		out := cur.status
		w.mu.Unlock()
		return out
	}

	return w.recordReady(key, udid, now)
}

// Run executes a periodic background watchdog loop for all UDIDs returned by listUDIDs until ctx is canceled.
func (w *TunnelWatchdog) Run(
	ctx context.Context,
	interval time.Duration,
	listUDIDs func() []string,
	onUpdate func(TunnelWatchdogStatus),
) {
	if listUDIDs == nil {
		return
	}
	if interval <= 0 {
		interval = defaultWatchdogPollInterval
	}

	poll := func() {
		for _, udid := range listUDIDs() {
			if ctx.Err() != nil {
				return
			}
			if strings.TrimSpace(udid) == "" {
				continue
			}
			st := w.CheckOnce(ctx, udid)
			if ctx.Err() != nil {
				return
			}
			if onUpdate != nil {
				onUpdate(st)
			}
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

// Remove deletes cached watchdog state for a disconnected iOS device UDID.
func (w *TunnelWatchdog) Remove(udid string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	delete(w.devices, strings.ToLower(strings.TrimSpace(udid)))
	w.mu.Unlock()
}

// Status returns the last recorded watchdog status for udid.
func (w *TunnelWatchdog) Status(udid string) (TunnelWatchdogStatus, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	st, ok := w.devices[strings.ToLower(strings.TrimSpace(udid))]
	if !ok {
		return TunnelWatchdogStatus{}, false
	}
	return st.status, true
}

func (w *TunnelWatchdog) getOrCreateState(key, udid string) *watchdogDeviceState {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.devices[key]; ok {
		return st
	}
	st := &watchdogDeviceState{
		status: TunnelWatchdogStatus{
			UDID:            udid,
			SupervisorState: protocol.SupervisorStateProbing,
		},
	}
	w.devices[key] = st
	return st
}

func (w *TunnelWatchdog) recordReady(key, udid string, now time.Time) TunnelWatchdogStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.devices[key]
	if st == nil {
		st = &watchdogDeviceState{}
		w.devices[key] = st
	}
	st.nextRetryAt = time.Time{}
	st.status = TunnelWatchdogStatus{
		UDID:             udid,
		SupervisorState:  protocol.SupervisorStateReady,
		Issue:            IOSIssueNone,
		Reason:           "",
		TunnelHealthy:    true,
		WDAReachable:     true,
		RecoveryAttempts: 0,
		NextRetryAt:      0,
		CheckedAt:        now.UnixMilli(),
	}
	return st.status
}

func (w *TunnelWatchdog) recordIssue(
	key, udid string,
	now time.Time,
	tunnelHealthy, wdaReachable bool,
	issue IOSHealthIssue,
	supState protocol.DeviceSupervisorState,
	reason string,
	advanceBackoff bool,
) TunnelWatchdogStatus {
	w.mu.Lock()
	defer w.mu.Unlock()

	st := w.devices[key]
	if st == nil {
		st = &watchdogDeviceState{}
		w.devices[key] = st
	}

	attempts := st.status.RecoveryAttempts
	var nextRetryMs int64
	if advanceBackoff {
		attempts++
		delay := computeWatchdogBackoff(attempts, w.initialBackoff, w.maxBackoff)
		st.nextRetryAt = now.Add(delay)
		nextRetryMs = st.nextRetryAt.UnixMilli()
	} else {
		st.nextRetryAt = time.Time{}
		attempts = 0
	}

	st.status = TunnelWatchdogStatus{
		UDID:             udid,
		SupervisorState:  supState,
		Issue:            issue,
		Reason:           reason,
		TunnelHealthy:    tunnelHealthy,
		WDAReachable:     wdaReachable,
		RecoveryAttempts: attempts,
		NextRetryAt:      nextRetryMs,
		CheckedAt:        now.UnixMilli(),
	}
	return st.status
}

func computeWatchdogBackoff(attempt int, initial, maxDelay time.Duration) time.Duration {
	if initial > maxDelay {
		return maxDelay
	}
	if attempt <= 1 {
		return initial
	}
	delay := initial
	for i := 1; i < attempt; i++ {
		if delay >= maxDelay {
			return maxDelay
		}
		delay *= 2
		if delay >= maxDelay {
			return maxDelay
		}
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

package ios

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

type fakeWatchdogClock struct {
	now time.Time
}

func (c *fakeWatchdogClock) Now() time.Time {
	return c.now
}

func (c *fakeWatchdogClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func TestTunnelWatchdog_HealthyAndIssueClassification(t *testing.T) {
	clk := &fakeWatchdogClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}

	t.Run("tunnel and WDA healthy -> ready", func(t *testing.T) {
		wd := NewTunnelWatchdog(TunnelWatchdogConfig{
			Now:         clk.Now,
			ProbeTunnel: func(ctx context.Context, udid string) error { return nil },
			ProbeWDA:    func(ctx context.Context, udid string) (bool, error) { return true, nil },
		})
		st := wd.CheckOnce(context.Background(), "00008120-0011223344556677")
		if st.SupervisorState != protocol.SupervisorStateReady || !st.TunnelHealthy || !st.WDAReachable {
			t.Fatalf("expected ready status, got %+v", st)
		}
	})

	cases := []struct {
		name      string
		tunnelErr error
		wantIssue IOSHealthIssue
		wantState protocol.DeviceSupervisorState
		wantHint  string
	}{
		{
			name:      "device locked",
			tunnelErr: errors.New("lockdownd StartSession failed: PasswordProtected (DeviceLocked)"),
			wantIssue: IOSIssueDeviceLocked,
			wantState: protocol.SupervisorStateUnauthorized,
			wantHint:  "锁屏",
		},
		{
			name:      "developer mode disabled",
			tunnelErr: errors.New("RemoteXPC DTX service unavailable: DeveloperMode is disabled"),
			wantIssue: IOSIssueDeveloperModeDisabled,
			wantState: protocol.SupervisorStateUnauthorized,
			wantHint:  "开发者模式",
		},
		{
			name:      "untrusted pairing",
			tunnelErr: errors.New("lockdownd ValidatePair failed: InvalidHostID / UserDeniedPairing"),
			wantIssue: IOSIssueUntrustedPairing,
			wantState: protocol.SupervisorStateUnauthorized,
			wantHint:  "信任",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := NewTunnelWatchdog(TunnelWatchdogConfig{
				Now:         clk.Now,
				ProbeTunnel: func(ctx context.Context, udid string) error { return tc.tunnelErr },
				ProbeWDA:    func(ctx context.Context, udid string) (bool, error) { return false, nil },
			})
			st := wd.CheckOnce(context.Background(), "00008120-0011223344556677")
			if st.Issue != tc.wantIssue || st.SupervisorState != tc.wantState {
				t.Fatalf("got issue=%q state=%q, want issue=%q state=%q", st.Issue, st.SupervisorState, tc.wantIssue, tc.wantState)
			}
			if !strings.Contains(st.Reason, tc.wantHint) {
				t.Fatalf("reason %q does not contain expected Chinese hint %q", st.Reason, tc.wantHint)
			}
		})
	}
}

func TestTunnelWatchdog_WDADropAutoRelaunchWithBackoff(t *testing.T) {
	clk := &fakeWatchdogClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	udid := "00008130-00AABBCCDDEEFF00"

	wdaUp := false
	relaunchCalls := 0
	relaunchErr := errors.New("dtx launch failed")

	wd := NewTunnelWatchdog(TunnelWatchdogConfig{
		Now:         clk.Now,
		ProbeTunnel: func(ctx context.Context, _ string) error { return nil },
		ProbeWDA: func(ctx context.Context, _ string) (bool, error) {
			if wdaUp {
				return true, nil
			}
			return false, errors.New("connection refused")
		},
		RelaunchWDA: func(ctx context.Context, _ string) error {
			relaunchCalls++
			if relaunchErr == nil {
				wdaUp = true
			}
			return relaunchErr
		},
	})

	// Attempt 1: WDA down -> relaunch attempted immediately, fails -> recovering with 1s backoff.
	st1 := wd.CheckOnce(context.Background(), udid)
	if st1.SupervisorState != protocol.SupervisorStateRecovering || st1.Issue != IOSIssueWDADown {
		t.Fatalf("st1 = %+v, want recovering/wda_down", st1)
	}
	if relaunchCalls != 1 || st1.RecoveryAttempts != 1 {
		t.Fatalf("expected 1 relaunch attempt, calls=%d attempts=%d", relaunchCalls, st1.RecoveryAttempts)
	}
	if st1.NextRetryAt != clk.Now().Add(1*time.Second).UnixMilli() {
		t.Fatalf("st1 NextRetryAt = %d, want +1s", st1.NextRetryAt)
	}

	// Within backoff (500ms) -> must NOT spam RelaunchWDA.
	clk.Advance(500 * time.Millisecond)
	_ = wd.CheckOnce(context.Background(), udid)
	if relaunchCalls != 1 {
		t.Fatalf("relaunch should be suppressed during backoff, got %d calls", relaunchCalls)
	}

	// After 1s total -> Attempt 2 triggers relaunch, brings WDA back up -> ready!
	clk.Advance(500 * time.Millisecond)
	relaunchErr = nil
	st2 := wd.CheckOnce(context.Background(), udid)
	if st2.SupervisorState != protocol.SupervisorStateReady || !st2.WDAReachable || st2.RecoveryAttempts != 0 {
		t.Fatalf("expected ready after successful WDA recovery, got %+v", st2)
	}
	if relaunchCalls != 2 {
		t.Fatalf("expected 2 relaunch calls total, got %d", relaunchCalls)
	}
}

func TestTunnelWatchdog_ContextCancelNotHardwareFault(t *testing.T) {
	clk := &fakeWatchdogClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	udid := "00008140-CANCELTEST"

	wd := NewTunnelWatchdog(TunnelWatchdogConfig{
		Now: clk.Now,
		ProbeTunnel: func(ctx context.Context, _ string) error {
			return ctx.Err()
		},
		ProbeWDA: func(ctx context.Context, _ string) (bool, error) {
			return true, nil
		},
	})

	// Establish ready state first.
	if st := wd.CheckOnce(context.Background(), udid); st.SupervisorState != protocol.SupervisorStateReady {
		t.Fatalf("expected initial ready state, got %+v", st)
	}

	// Canceled context must preserve ready state and NOT mark recovering/fault.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	st := wd.CheckOnce(canceledCtx, udid)
	if st.SupervisorState != protocol.SupervisorStateReady || st.RecoveryAttempts != 0 {
		t.Fatalf("canceled ctx misclassified as fault: %+v", st)
	}
}

func TestTunnelWatchdog_ConcurrentRelaunchGuardRemoveAndRun(t *testing.T) {
	clk := &fakeWatchdogClock{now: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	udid := "00008140-CONCURRENT"

	started := make(chan struct{})
	release := make(chan struct{})
	var relaunchCount int
	var mu = make(chan struct{}, 1)

	wd := NewTunnelWatchdog(TunnelWatchdogConfig{
		Now:         clk.Now,
		ProbeTunnel: func(ctx context.Context, _ string) error { return nil },
		ProbeWDA:    func(ctx context.Context, _ string) (bool, error) { return false, errors.New("connection refused") },
		RelaunchWDA: func(ctx context.Context, _ string) error {
			mu <- struct{}{}
			relaunchCount++
			first := relaunchCount == 1
			<-mu
			if first {
				close(started)
				<-release
			}
			return errors.New("still starting")
		},
	})

	done1 := make(chan TunnelWatchdogStatus, 1)
	go func() {
		done1 <- wd.CheckOnce(context.Background(), udid)
	}()

	<-started
	// Second concurrent CheckOnce for the same UDID must NOT trigger a duplicate RelaunchWDA.
	_ = wd.CheckOnce(context.Background(), udid)
	close(release)
	<-done1

	mu <- struct{}{}
	gotCount := relaunchCount
	<-mu
	if gotCount != 1 {
		t.Fatalf("expected single relaunch call under concurrency, got %d", gotCount)
	}

	// Remove cleans up device state.
	wd.Remove(udid)
	if _, ok := wd.Status(udid); ok {
		t.Fatalf("expected device state to be removed")
	}

	// Run polls in background and exits cleanly on ctx cancel.
	runCtx, cancel := context.WithCancel(context.Background())
	updated := make(chan TunnelWatchdogStatus, 4)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		wd.Run(runCtx, 10*time.Millisecond, func() []string { return []string{udid} }, func(st TunnelWatchdogStatus) {
			select {
			case updated <- st:
			default:
			}
		})
	}()
	select {
	case <-updated:
	case <-time.After(1 * time.Second):
		t.Fatalf("timed out waiting for watchdog Run update")
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(1 * time.Second):
		t.Fatalf("watchdog Run did not exit after cancel")
	}
}

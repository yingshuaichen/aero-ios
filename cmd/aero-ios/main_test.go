package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/yingshuaichen/aero-ios/pkg/ios"
)

func TestRunInputWith_FlagsAndSemantics(t *testing.T) {
	t.Run("passes serial ref snapshot and multi-word text", func(t *testing.T) {
		var gotSerial, gotRef, gotSnap, gotText string
		code := runInputWith(
			context.Background(),
			[]string{"--serial", "UDID-1", "--ref", "#E3", "--snapshot", "snap_001", "hello", "world"},
			func(_ context.Context, serial, ref, snap, text string) error {
				gotSerial, gotRef, gotSnap, gotText = serial, ref, snap, text
				return nil
			},
		)
		if code != 0 {
			t.Fatalf("runInputWith exit code = %d, want 0", code)
		}
		if gotSerial != "UDID-1" || gotRef != "#E3" || gotSnap != "snap_001" || gotText != "hello world" {
			t.Fatalf("unexpected args: serial=%q ref=%q snap=%q text=%q", gotSerial, gotRef, gotSnap, gotText)
		}
	})

	t.Run("works without ref or snapshot", func(t *testing.T) {
		var called bool
		code := runInputWith(
			context.Background(),
			[]string{"plain-text"},
			func(_ context.Context, serial, ref, snap, text string) error {
				called = true
				if serial != "" || ref != "" || snap != "" || text != "plain-text" {
					t.Errorf("unexpected args: serial=%q ref=%q snap=%q text=%q", serial, ref, snap, text)
				}
				return nil
			},
		)
		if code != 0 || !called {
			t.Fatalf("expected exit 0 and callback invoked, got code=%d called=%v", code, called)
		}
	})

	t.Run("missing text returns exit code 2", func(t *testing.T) {
		code := runInputWith(
			context.Background(),
			[]string{"--ref", "#E1"},
			func(context.Context, string, string, string, string) error {
				t.Fatal("inputFn must not be called when text is empty")
				return nil
			},
		)
		if code != 2 {
			t.Fatalf("expected exit code 2 for empty text, got %d", code)
		}
	})

	t.Run("stale snapshot error returns exit code 1", func(t *testing.T) {
		code := runInputWith(
			context.Background(),
			[]string{"--ref", "#E1", "--snapshot", "snap_old", "secret"},
			func(context.Context, string, string, string, string) error {
				return fmt.Errorf("%w: expected snap_old, got snap_new", ios.ErrStaleSnapshot)
			},
		)
		if code != 1 {
			t.Fatalf("expected exit code 1 on stale snapshot, got %d", code)
		}
	})

	t.Run("generic error returns exit code 1", func(t *testing.T) {
		code := runInputWith(
			context.Background(),
			[]string{"abc"},
			func(context.Context, string, string, string, string) error {
				return errors.New("boom")
			},
		)
		if code != 1 {
			t.Fatalf("expected exit code 1 on error, got %d", code)
		}
	})
}

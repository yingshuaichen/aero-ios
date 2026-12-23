package ios

import (
	"context"
	"time"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

// ScreenProvider captures raw PNG/JPEG frames from an iOS device using any zero-WDA or agent backend.
type ScreenProvider interface {
	Name() string
	CaptureScreenshot(ctx context.Context) (raw []byte, mime string, err error)
}

// TouchProvider injects discrete automation actions and real-time binary canvas frames into an iOS device.
type TouchProvider interface {
	Name() string
	Tap(ctx context.Context, x, y float64) error
	DoubleTap(ctx context.Context, x, y float64) error
	LongPress(ctx context.Context, x, y float64, duration time.Duration) error
	Drag(ctx context.Context, fromX, fromY, toX, toY float64, duration time.Duration) error
	PressKey(ctx context.Context, keyCode uint32) error
	InputText(ctx context.Context, text string) error
	ClearText(ctx context.Context) error
	HandleLiveBinaryFrame(ctx context.Context, frameType protocol.FrameType, flags uint16, payload []byte) error
}

// UITreeProvider exports a normalized UI hierarchy tree from an iOS device.
type UITreeProvider interface {
	Name() string
	DumpUIHierarchy(ctx context.Context, fallbackWidth, fallbackHeight int) (protocol.UIHierarchyResult, error)
}

package protocol

import (
	"bytes"
	"testing"
)

func FuzzDecodeFrame(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 2, 3})
	f.Add(EncodeScreenMetaFrame(123456, ScreenMeta{Rotation: 90, CodedWidth: 1170, CodedHeight: 2532, PhysicalWidth: 1170, PhysicalHeight: 2532}))
	f.Add(EncodeAudioConfigFrame(100, AudioConfig{SampleRate: 48000, Channels: 2, Codec: AudioCodecPCMS16LE}))
	f.Add(EncodeTouchFrame(200, TouchEvent{Action: TouchActionDown, PointerID: 1, X: 300, Y: 400, ScreenWidth: 1170, ScreenHeight: 2532, Pressure: 65535}))
	f.Add(EncodeScrollFrame(300, ScrollEvent{X: 100, Y: 200, ScreenWidth: 1170, ScreenHeight: 2532, HScroll: -5, VScroll: 12}))
	f.Add(EncodeKeyFrame(400, KeyEvent{Action: KeyActionClick, KeyCode: 3, MetaState: 0}))
	f.Add(EncodeTextInjectFrame(500, "hello 世界"))
	f.Add(EncodeSetClipboardFrame(600, true, "clip"))
	f.Add(EncodeSetQualityFrame(700, QualityConfig{MaxSize: 1088, BitRate: 4_000_000, MaxFPS: 60}))
	f.Add(EncodeDeviceCommandFrame(800, DeviceCmdRotate))
	f.Add(EncodeClipboardEventFrame(900, "device clip"))
	f.Add(EncodePingFrame(1000))
	f.Add(EncodePongFrame(1000))

	f.Fuzz(func(t *testing.T, raw []byte) {
		hdr, payload, err := DecodeFrame(raw)
		if err != nil {
			return
		}
		// Round-trip header + payload bytes identically.
		reencoded := EncodeFrame(hdr.Type, hdr.Flags, hdr.TimestampUs, payload)
		if !bytes.Equal(reencoded, raw) {
			t.Fatalf("EncodeFrame round-trip mismatch: got %x want %x", reencoded, raw)
		}

		// Exercise every typed decoder without panicking.
		if meta, err := DecodeScreenMeta(hdr, payload); err == nil {
			if !bytes.Equal(EncodeScreenMetaFrame(hdr.TimestampUs, meta), raw) {
				t.Fatalf("ScreenMeta round-trip mismatch")
			}
		}
		if acfg, err := DecodeAudioConfig(hdr, payload); err == nil {
			if hdr.Flags == 0 && !bytes.Equal(EncodeAudioConfigFrame(hdr.TimestampUs, acfg), raw) {
				t.Fatalf("AudioConfig round-trip mismatch")
			}
		}
		if tev, err := DecodeTouchEvent(hdr, payload); err == nil {
			if !bytes.Equal(EncodeTouchFrame(hdr.TimestampUs, tev), raw) {
				t.Fatalf("TouchEvent round-trip mismatch")
			}
		}
		if sev, err := DecodeScrollEvent(hdr, payload); err == nil {
			if hdr.Flags == 0 && !bytes.Equal(EncodeScrollFrame(hdr.TimestampUs, sev), raw) {
				t.Fatalf("ScrollEvent round-trip mismatch")
			}
		}
		if kev, err := DecodeKeyEvent(hdr, payload); err == nil {
			if !bytes.Equal(EncodeKeyFrame(hdr.TimestampUs, kev), raw) {
				t.Fatalf("KeyEvent round-trip mismatch")
			}
		}
		_, _ = DecodeClipboardEvent(hdr, payload)
		_, _ = DecodeTextInject(hdr, payload)
		_, _, _ = DecodeSetClipboard(hdr, payload)
		if q, err := DecodeSetQuality(hdr, payload); err == nil {
			if !bytes.Equal(EncodeSetQualityFrame(hdr.TimestampUs, q), raw) {
				t.Fatalf("SetQuality round-trip mismatch")
			}
		}
		_, _ = DecodeDeviceCommand(hdr, payload)
	})
}

func BenchmarkEncodeFrame(b *testing.B) {
	payload := make([]byte, 4096)
	b.SetBytes(int64(FrameHeaderSize + len(payload)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = EncodeFrame(FrameVideoPFrame, 0, uint64(i), payload)
	}
}

func BenchmarkDecodeFrame(b *testing.B) {
	raw := EncodeTouchFrame(123456789, TouchEvent{
		Action:       TouchActionMove,
		PointerID:    1,
		X:            540,
		Y:            1200,
		ScreenWidth:  1170,
		ScreenHeight: 2532,
		Pressure:     32768,
	})
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		hdr, pl, err := DecodeFrame(raw)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := DecodeTouchEvent(hdr, pl); err != nil {
			b.Fatal(err)
		}
	}
}

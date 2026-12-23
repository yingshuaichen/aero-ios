package protocol_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestGoldenHexScreenMetaAndTouch(t *testing.T) {
	// Golden Vector 1: SCREEN_META (Qin 2 Pro 576x1440 rotated 90 deg at ts=1,000,000 us)
	metaFrame := protocol.EncodeScreenMetaFrame(1_000_000, protocol.ScreenMeta{
		Rotation:       90,
		CodedWidth:     576,
		CodedHeight:    1440,
		PhysicalWidth:  576,
		PhysicalHeight: 1440,
	})
	const wantMetaHex = "0104005a00000000000f4240024005a0024005a0"
	if gotHex := hex.EncodeToString(metaFrame); gotHex != wantMetaHex {
		t.Fatalf("ScreenMeta hex = %s, want %s", gotHex, wantMetaHex)
	}

	hdr, payload, err := protocol.DecodeFrame(metaFrame)
	if err != nil {
		t.Fatalf("DecodeFrame(metaFrame) error: %v", err)
	}
	if hdr.Version != protocol.ProtocolVersion || hdr.Type != protocol.FrameScreenMeta || hdr.Flags != 90 || hdr.TimestampUs != 1_000_000 {
		t.Fatalf("unexpected ScreenMeta header: %+v", hdr)
	}
	gotMeta, err := protocol.DecodeScreenMeta(hdr, payload)
	if err != nil {
		t.Fatalf("DecodeScreenMeta error: %v", err)
	}
	if gotMeta.Rotation != 90 || gotMeta.CodedWidth != 576 || gotMeta.CodedHeight != 1440 || gotMeta.PhysicalWidth != 576 || gotMeta.PhysicalHeight != 1440 {
		t.Fatalf("unexpected decoded ScreenMeta: %+v", gotMeta)
	}

	// Golden Vector 2: TOUCH_EVENT (DOWN at 288,720 on 576x1440, pointerId=1, pressure=65535, ts=2,000,000 us)
	touchFrame := protocol.EncodeTouchFrame(2_000_000, protocol.TouchEvent{
		Action:       protocol.TouchActionDown,
		PointerID:    1,
		X:            288,
		Y:            720,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		Pressure:     65535,
	})
	const wantTouchHex = "0110000000000000001e848000000001012002d0024005a0ffff"
	if gotHex := hex.EncodeToString(touchFrame); gotHex != wantTouchHex {
		t.Fatalf("TouchEvent hex = %s, want %s", gotHex, wantTouchHex)
	}

	tHdr, tPayload, err := protocol.DecodeFrame(touchFrame)
	if err != nil {
		t.Fatalf("DecodeFrame(touchFrame) error: %v", err)
	}
	if tHdr.Version != protocol.ProtocolVersion || tHdr.Type != protocol.FrameTouchEvent || tHdr.Flags != uint16(protocol.TouchActionDown) || tHdr.TimestampUs != 2_000_000 {
		t.Fatalf("unexpected TouchEvent header: %+v", tHdr)
	}
	gotTouch, err := protocol.DecodeTouchEvent(tHdr, tPayload)
	if err != nil {
		t.Fatalf("DecodeTouchEvent error: %v", err)
	}
	if gotTouch.Action != protocol.TouchActionDown || gotTouch.PointerID != 1 || gotTouch.X != 288 || gotTouch.Y != 720 || gotTouch.ScreenWidth != 576 || gotTouch.ScreenHeight != 1440 || gotTouch.Pressure != 65535 {
		t.Fatalf("unexpected decoded TouchEvent: %+v", gotTouch)
	}
}

func TestAllBinaryFrameTypesRoundTrip(t *testing.T) {
	// 1. Upstream Video frames: 0x01 (Config), 0x02 (Keyframe), 0x03 (PFrame)
	videoCases := []struct {
		name      string
		frameType protocol.FrameType
		flags     uint16
		ptsUs     uint64
		nalu      []byte
	}{
		{
			name:      "0x01 VIDEO_CONFIG",
			frameType: protocol.FrameVideoConfig,
			flags:     90,
			ptsUs:     123_456,
			nalu:      []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1f},
		},
		{
			name:      "0x02 VIDEO_KEYFRAME",
			frameType: protocol.FrameVideoKeyframe,
			flags:     0x0001,
			ptsUs:     223_456,
			nalu:      []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x21},
		},
		{
			name:      "0x03 VIDEO_PFRAME",
			frameType: protocol.FrameVideoPFrame,
			flags:     0x0000,
			ptsUs:     323_456,
			nalu:      []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x24},
		},
	}
	for _, vc := range videoCases {
		t.Run(vc.name, func(t *testing.T) {
			vf := protocol.EncodeVideoFrame(vc.frameType, vc.flags, vc.ptsUs, vc.nalu)
			hdr, pl, err := protocol.DecodeFrame(vf)
			if err != nil || hdr.Type != vc.frameType || hdr.Flags != vc.flags || hdr.TimestampUs != vc.ptsUs || !bytes.Equal(pl, vc.nalu) {
				t.Fatalf("video frame mismatch: hdr=%+v payload=%x err=%v", hdr, pl, err)
			}
		})
	}

	// 2. Upstream 0x04 SCREEN_META (additional rotation / landscape dimensions)
	metaIn := protocol.ScreenMeta{
		Rotation:       270,
		CodedWidth:     1440,
		CodedHeight:    576,
		PhysicalWidth:  1440,
		PhysicalHeight: 576,
	}
	mf := protocol.EncodeScreenMetaFrame(250_000, metaIn)
	hdr, pl, err := protocol.DecodeFrame(mf)
	if err != nil {
		t.Fatalf("DecodeFrame(screen_meta) failed: %v", err)
	}
	gotMeta, err := protocol.DecodeScreenMeta(hdr, pl)
	if err != nil || gotMeta != metaIn {
		t.Fatalf("DecodeScreenMeta mismatch: got=%+v want=%+v err=%v", gotMeta, metaIn, err)
	}

	// 3. Upstream 0x05 CLIPBOARD_EVENT (UTF-8 including Chinese & emoji)
	clipEventFrame := protocol.EncodeClipboardEventFrame(280_000, "手机剪贴板同步 📋")
	hdr, pl, err = protocol.DecodeFrame(clipEventFrame)
	if err != nil {
		t.Fatalf("DecodeFrame(clipboard_event) failed: %v", err)
	}
	gotClipEvent, err := protocol.DecodeClipboardEvent(hdr, pl)
	if err != nil || gotClipEvent != "手机剪贴板同步 📋" {
		t.Fatalf("DecodeClipboardEvent mismatch: text=%q err=%v", gotClipEvent, err)
	}

	// 4. Downstream 0x10 TOUCH_EVENT across TouchActionDown/Move/Up/Cancel
	for _, action := range []protocol.TouchAction{
		protocol.TouchActionDown,
		protocol.TouchActionMove,
		protocol.TouchActionUp,
		protocol.TouchActionCancel,
	} {
		wantTouch := protocol.TouchEvent{
			Action:       action,
			PointerID:    2,
			X:            144,
			Y:            360,
			ScreenWidth:  576,
			ScreenHeight: 1440,
			Pressure:     32768,
		}
		tf := protocol.EncodeTouchFrame(290_000, wantTouch)
		hdr, pl, err = protocol.DecodeFrame(tf)
		if err != nil {
			t.Fatalf("DecodeFrame(touch action=%d) failed: %v", action, err)
		}
		gotTouch, err := protocol.DecodeTouchEvent(hdr, pl)
		if err != nil || gotTouch != wantTouch {
			t.Fatalf("DecodeTouchEvent mismatch: got=%+v want=%+v err=%v", gotTouch, wantTouch, err)
		}
	}

	// 5. Downstream 0x11 SCROLL_EVENT with negative signed int32 values
	wantScroll := protocol.ScrollEvent{
		X:            100,
		Y:            200,
		ScreenWidth:  576,
		ScreenHeight: 1440,
		HScroll:      -15,
		VScroll:      -120,
	}
	sf := protocol.EncodeScrollFrame(300, wantScroll)
	hdr, pl, err = protocol.DecodeFrame(sf)
	if err != nil {
		t.Fatalf("DecodeFrame(scroll) failed: %v", err)
	}
	gotScroll, err := protocol.DecodeScrollEvent(hdr, pl)
	if err != nil || gotScroll != wantScroll {
		t.Fatalf("DecodeScrollEvent mismatch: got=%+v want=%+v err=%v", gotScroll, wantScroll, err)
	}

	// 6. Downstream 0x12 KEY_EVENT across KeyActionDown/Up/Click
	for _, action := range []protocol.KeyAction{
		protocol.KeyActionDown,
		protocol.KeyActionUp,
		protocol.KeyActionClick,
	} {
		wantKey := protocol.KeyEvent{
			Action:    action,
			KeyCode:   3,
			MetaState: 0x00000001,
		}
		kf := protocol.EncodeKeyFrame(400, wantKey)
		hdr, pl, err = protocol.DecodeFrame(kf)
		if err != nil {
			t.Fatalf("DecodeFrame(key) failed: %v", err)
		}
		gotKey, err := protocol.DecodeKeyEvent(hdr, pl)
		if err != nil || gotKey != wantKey {
			t.Fatalf("DecodeKeyEvent mismatch: got=%+v want=%+v err=%v", gotKey, wantKey, err)
		}
	}

	// 7. Downstream 0x13 TEXT_INJECT (UTF-8)
	tf := protocol.EncodeTextInjectFrame(450, "hello AeroTest 输入测试")
	hdr, pl, err = protocol.DecodeFrame(tf)
	if err != nil {
		t.Fatalf("DecodeFrame(text_inject) failed: %v", err)
	}
	gotText, err := protocol.DecodeTextInject(hdr, pl)
	if err != nil || gotText != "hello AeroTest 输入测试" {
		t.Fatalf("DecodeTextInject mismatch: text=%q err=%v", gotText, err)
	}

	// 8. Downstream 0x14 SET_CLIPBOARD (paste=true and paste=false, UTF-8 Chinese + emoji)
	for _, wantPaste := range []bool{true, false} {
		cf := protocol.EncodeSetClipboardFrame(500, wantPaste, "轻测 AeroTest 🚀")
		hdr, pl, err = protocol.DecodeFrame(cf)
		if err != nil {
			t.Fatalf("DecodeFrame(set_clipboard) failed: %v", err)
		}
		paste, text, err := protocol.DecodeSetClipboard(hdr, pl)
		if err != nil || paste != wantPaste || text != "轻测 AeroTest 🚀" {
			t.Fatalf("DecodeSetClipboard mismatch: paste=%v (want %v) text=%q err=%v", paste, wantPaste, text, err)
		}
	}

	// 9. Downstream 0x15 SET_QUALITY
	wantQ := protocol.QualityConfig{MaxSize: 1088, BitRate: 6_000_000, MaxFPS: 60}
	qf := protocol.EncodeSetQualityFrame(600, wantQ)
	hdr, pl, err = protocol.DecodeFrame(qf)
	if err != nil {
		t.Fatalf("DecodeFrame(set_quality) failed: %v", err)
	}
	gotQ, err := protocol.DecodeSetQuality(hdr, pl)
	if err != nil || gotQ != wantQ {
		t.Fatalf("DecodeSetQuality mismatch: got=%+v want=%+v err=%v", gotQ, wantQ, err)
	}

	// 10. Downstream 0x16 PING & Upstream 0x06 PONG
	ping := protocol.EncodePingFrame(999_888)
	hdr, pl, err = protocol.DecodeFrame(ping)
	if err != nil || hdr.Type != protocol.FramePing || hdr.Flags != 0 || hdr.TimestampUs != 999_888 || len(pl) != 0 {
		t.Fatalf("Ping mismatch: hdr=%+v len(pl)=%d err=%v", hdr, len(pl), err)
	}
	pong := protocol.EncodePongFrame(hdr.TimestampUs)
	hdr, pl, err = protocol.DecodeFrame(pong)
	if err != nil || hdr.Type != protocol.FramePong || hdr.Flags != 0 || hdr.TimestampUs != 999_888 || len(pl) != 0 {
		t.Fatalf("Pong mismatch: hdr=%+v len(pl)=%d err=%v", hdr, len(pl), err)
	}

	// 11. Downstream 0x17 DEVICE_COMMAND across all command enums
	for _, wantCmd := range []protocol.DeviceCommandType{
		protocol.DeviceCmdRotate,
		protocol.DeviceCmdScreenPowerOff,
		protocol.DeviceCmdScreenPowerOn,
		protocol.DeviceCmdExpandNotifications,
		protocol.DeviceCmdVolumeUp,
		protocol.DeviceCmdVolumeDown,
		protocol.DeviceCmdVolumeMute,
	} {
		cmdFrame := protocol.EncodeDeviceCommandFrame(777, wantCmd)
		hdr, pl, err = protocol.DecodeFrame(cmdFrame)
		if err != nil {
			t.Fatalf("DecodeFrame(device_command) failed: %v", err)
		}
		gotCmd, err := protocol.DecodeDeviceCommand(hdr, pl)
		if err != nil || gotCmd != wantCmd {
			t.Fatalf("DecodeDeviceCommand mismatch: got=%v want=%v err=%v", gotCmd, wantCmd, err)
		}
	}

	// 12. Upstream 0x08 AUDIO_CONFIG & 0x09 AUDIO_PACKET
	for _, wantAudioCfg := range []protocol.AudioConfig{
		{SampleRate: 48000, Channels: 2, Codec: protocol.AudioCodecPCMS16LE},
		{SampleRate: 48000, Channels: 1, Codec: protocol.AudioCodecOpus},
	} {
		acFrame := protocol.EncodeAudioConfigFrame(111_222, wantAudioCfg)
		hdr, pl, err = protocol.DecodeFrame(acFrame)
		if err != nil || hdr.Type != protocol.FrameAudioConfig || hdr.TimestampUs != 111_222 || len(pl) != 8 {
			t.Fatalf("DecodeFrame(audio_config) mismatch: hdr=%+v len=%d err=%v", hdr, len(pl), err)
		}
		gotAudioCfg, err := protocol.DecodeAudioConfig(hdr, pl)
		if err != nil || gotAudioCfg != wantAudioCfg {
			t.Fatalf("DecodeAudioConfig mismatch: got=%+v want=%+v err=%v", gotAudioCfg, wantAudioCfg, err)
		}
	}

	pcmSamples := []byte{0x01, 0x02, 0xfe, 0xff, 0x10, 0x20}
	apFrame := protocol.EncodeAudioPacketFrame(333_444, pcmSamples)
	hdr, pl, err = protocol.DecodeFrame(apFrame)
	if err != nil || hdr.Type != protocol.FrameAudioPacket || hdr.TimestampUs != 333_444 || !bytes.Equal(pl, pcmSamples) {
		t.Fatalf("DecodeFrame(audio_packet) mismatch: hdr=%+v pl=%x err=%v", hdr, pl, err)
	}
}

func TestDecodeFrameValidationErrors(t *testing.T) {
	t.Run("ErrFrameTooShort", func(t *testing.T) {
		if _, _, err := protocol.DecodeFrame(nil); !errors.Is(err, protocol.ErrFrameTooShort) {
			t.Fatalf("expected ErrFrameTooShort for nil slice, got %v", err)
		}
		if _, _, err := protocol.DecodeFrame([]byte{0x01, 0x02}); !errors.Is(err, protocol.ErrFrameTooShort) {
			t.Fatalf("expected ErrFrameTooShort for 2-byte slice, got %v", err)
		}
		if _, _, err := protocol.DecodeFrame(make([]byte, protocol.FrameHeaderSize-1)); !errors.Is(err, protocol.ErrFrameTooShort) {
			t.Fatalf("expected ErrFrameTooShort for 11-byte slice, got %v", err)
		}
	})

	t.Run("ErrUnsupportedVersion", func(t *testing.T) {
		for _, ver := range []byte{0, 2, 99} {
			badVer := make([]byte, protocol.FrameHeaderSize)
			badVer[0] = ver
			if _, _, err := protocol.DecodeFrame(badVer); !errors.Is(err, protocol.ErrUnsupportedVersion) {
				t.Fatalf("expected ErrUnsupportedVersion for version %d, got %v", ver, err)
			}
		}
	})

	t.Run("ErrUnexpectedFrame", func(t *testing.T) {
		pingHdr := protocol.FrameHeader{Version: protocol.ProtocolVersion, Type: protocol.FramePing}
		pongHdr := protocol.FrameHeader{Version: protocol.ProtocolVersion, Type: protocol.FramePong}

		if _, err := protocol.DecodeScreenMeta(pingHdr, make([]byte, 8)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeScreenMeta expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeClipboardEvent(pingHdr, []byte("abc")); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeClipboardEvent expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeTouchEvent(pingHdr, make([]byte, 14)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeTouchEvent expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeScrollEvent(pingHdr, make([]byte, 16)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeScrollEvent expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeKeyEvent(pingHdr, make([]byte, 8)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeKeyEvent expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeTextInject(pingHdr, []byte("abc")); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeTextInject expected ErrUnexpectedFrame, got %v", err)
		}
		if _, _, err := protocol.DecodeSetClipboard(pingHdr, []byte("abc")); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeSetClipboard expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeSetQuality(pingHdr, make([]byte, 6)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeSetQuality expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeDeviceCommand(pongHdr, nil); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeDeviceCommand expected ErrUnexpectedFrame, got %v", err)
		}
		if _, err := protocol.DecodeAudioConfig(pingHdr, make([]byte, 8)); !errors.Is(err, protocol.ErrUnexpectedFrame) {
			t.Fatalf("DecodeAudioConfig expected ErrUnexpectedFrame, got %v", err)
		}
	})

	t.Run("ErrInvalidPayloadSize", func(t *testing.T) {
		if _, err := protocol.DecodeAudioConfig(protocol.FrameHeader{Type: protocol.FrameAudioConfig}, make([]byte, 7)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeAudioConfig expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeScreenMeta(protocol.FrameHeader{Type: protocol.FrameScreenMeta}, make([]byte, 7)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeScreenMeta expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeTouchEvent(protocol.FrameHeader{Type: protocol.FrameTouchEvent}, make([]byte, 13)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeTouchEvent expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeScrollEvent(protocol.FrameHeader{Type: protocol.FrameScrollEvent}, make([]byte, 15)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeScrollEvent expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeKeyEvent(protocol.FrameHeader{Type: protocol.FrameKeyEvent}, make([]byte, 9)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeKeyEvent expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeSetQuality(protocol.FrameHeader{Type: protocol.FrameSetQuality}, make([]byte, 5)); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeSetQuality expected ErrInvalidPayloadSize, got %v", err)
		}
		if _, err := protocol.DecodeDeviceCommand(protocol.FrameHeader{Type: protocol.FrameDeviceCommand}, []byte{0x01}); !errors.Is(err, protocol.ErrInvalidPayloadSize) {
			t.Fatalf("DecodeDeviceCommand expected ErrInvalidPayloadSize, got %v", err)
		}
	})
}

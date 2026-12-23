package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	ProtocolVersion uint8 = 1
	FrameHeaderSize int   = 12
)

var (
	ErrFrameTooShort      = errors.New("binary frame shorter than 12-byte header")
	ErrUnsupportedVersion = errors.New("unsupported binary frame protocol version")
	ErrInvalidPayloadSize = errors.New("invalid payload byte length for frame type")
	ErrUnexpectedFrame    = errors.New("unexpected binary frame type")
)

type FrameType uint8

const (
	// Upstream: Agent -> Server -> Web
	FrameVideoConfig    FrameType = 0x01
	FrameVideoKeyframe  FrameType = 0x02
	FrameVideoPFrame    FrameType = 0x03
	FrameScreenMeta     FrameType = 0x04
	FrameClipboardEvent FrameType = 0x05
	FramePong           FrameType = 0x06
	FrameVideoJPEG      FrameType = 0x07
	FrameAudioConfig    FrameType = 0x08
	FrameAudioPacket    FrameType = 0x09

	// Downstream: Web -> Server -> Agent
	FrameTouchEvent    FrameType = 0x10
	FrameScrollEvent   FrameType = 0x11
	FrameKeyEvent      FrameType = 0x12
	FrameTextInject    FrameType = 0x13
	FrameSetClipboard  FrameType = 0x14
	FrameSetQuality    FrameType = 0x15
	FramePing          FrameType = 0x16
	FrameDeviceCommand FrameType = 0x17
)

type FrameHeader struct {
	Version     uint8
	Type        FrameType
	Flags       uint16
	TimestampUs uint64
}

func EncodeFrame(frameType FrameType, flags uint16, timestampUs uint64, payload []byte) []byte {
	buf := make([]byte, FrameHeaderSize+len(payload))
	buf[0] = ProtocolVersion
	buf[1] = uint8(frameType)
	binary.BigEndian.PutUint16(buf[2:4], flags)
	binary.BigEndian.PutUint64(buf[4:12], timestampUs)
	copy(buf[FrameHeaderSize:], payload)
	return buf
}

func DecodeFrame(raw []byte) (FrameHeader, []byte, error) {
	if len(raw) < FrameHeaderSize {
		return FrameHeader{}, nil, ErrFrameTooShort
	}
	if raw[0] != ProtocolVersion {
		return FrameHeader{}, nil, fmt.Errorf("%w: got %d", ErrUnsupportedVersion, raw[0])
	}
	hdr := FrameHeader{
		Version:     raw[0],
		Type:        FrameType(raw[1]),
		Flags:       binary.BigEndian.Uint16(raw[2:4]),
		TimestampUs: binary.BigEndian.Uint64(raw[4:12]),
	}
	return hdr, raw[FrameHeaderSize:], nil
}

func EncodeVideoFrame(frameType FrameType, flags uint16, ptsUs uint64, annexBNALU []byte) []byte {
	return EncodeFrame(frameType, flags, ptsUs, annexBNALU)
}

func EncodeJPEGFrame(ptsUs uint64, jpegBytes []byte) []byte {
	return EncodeFrame(FrameVideoJPEG, 0, ptsUs, jpegBytes)
}

const (
	AudioCodecPCMS16LE uint16 = 1
	AudioCodecOpus     uint16 = 2
)

type AudioConfig struct {
	SampleRate uint32
	Channels   uint16
	Codec      uint16
}

func EncodeAudioConfigFrame(tsUs uint64, cfg AudioConfig) []byte {
	var pl [8]byte
	binary.BigEndian.PutUint32(pl[0:4], cfg.SampleRate)
	binary.BigEndian.PutUint16(pl[4:6], cfg.Channels)
	binary.BigEndian.PutUint16(pl[6:8], cfg.Codec)
	return EncodeFrame(FrameAudioConfig, 0, tsUs, pl[:])
}

func DecodeAudioConfig(hdr FrameHeader, payload []byte) (AudioConfig, error) {
	if hdr.Type != FrameAudioConfig {
		return AudioConfig{}, ErrUnexpectedFrame
	}
	if len(payload) != 8 {
		return AudioConfig{}, ErrInvalidPayloadSize
	}
	return AudioConfig{
		SampleRate: binary.BigEndian.Uint32(payload[0:4]),
		Channels:   binary.BigEndian.Uint16(payload[4:6]),
		Codec:      binary.BigEndian.Uint16(payload[6:8]),
	}, nil
}

func EncodeAudioPacketFrame(ptsUs uint64, audioBytes []byte) []byte {
	return EncodeFrame(FrameAudioPacket, 0, ptsUs, audioBytes)
}

type ScreenMeta struct {
	Rotation       uint16
	CodedWidth     uint16
	CodedHeight    uint16
	PhysicalWidth  uint16
	PhysicalHeight uint16
}

func EncodeScreenMetaFrame(tsUs uint64, meta ScreenMeta) []byte {
	var pl [8]byte
	binary.BigEndian.PutUint16(pl[0:2], meta.CodedWidth)
	binary.BigEndian.PutUint16(pl[2:4], meta.CodedHeight)
	binary.BigEndian.PutUint16(pl[4:6], meta.PhysicalWidth)
	binary.BigEndian.PutUint16(pl[6:8], meta.PhysicalHeight)
	return EncodeFrame(FrameScreenMeta, meta.Rotation, tsUs, pl[:])
}

func DecodeScreenMeta(hdr FrameHeader, payload []byte) (ScreenMeta, error) {
	if hdr.Type != FrameScreenMeta {
		return ScreenMeta{}, ErrUnexpectedFrame
	}
	if len(payload) != 8 {
		return ScreenMeta{}, ErrInvalidPayloadSize
	}
	return ScreenMeta{
		Rotation:       hdr.Flags,
		CodedWidth:     binary.BigEndian.Uint16(payload[0:2]),
		CodedHeight:    binary.BigEndian.Uint16(payload[2:4]),
		PhysicalWidth:  binary.BigEndian.Uint16(payload[4:6]),
		PhysicalHeight: binary.BigEndian.Uint16(payload[6:8]),
	}, nil
}

func EncodeClipboardEventFrame(tsUs uint64, text string) []byte {
	return EncodeFrame(FrameClipboardEvent, 0, tsUs, []byte(text))
}

func DecodeClipboardEvent(hdr FrameHeader, payload []byte) (string, error) {
	if hdr.Type != FrameClipboardEvent {
		return "", ErrUnexpectedFrame
	}
	return string(payload), nil
}

func EncodePingFrame(tsUs uint64) []byte {
	return EncodeFrame(FramePing, 0, tsUs, nil)
}

func EncodePongFrame(echoTsUs uint64) []byte {
	return EncodeFrame(FramePong, 0, echoTsUs, nil)
}

type TouchAction uint16

const (
	TouchActionDown   TouchAction = 0
	TouchActionUp     TouchAction = 1
	TouchActionMove   TouchAction = 2
	TouchActionCancel TouchAction = 3
)

type TouchEvent struct {
	Action       TouchAction
	PointerID    uint32
	X            uint16
	Y            uint16
	ScreenWidth  uint16
	ScreenHeight uint16
	Pressure     uint16
}

func EncodeTouchFrame(tsUs uint64, ev TouchEvent) []byte {
	var pl [14]byte
	binary.BigEndian.PutUint32(pl[0:4], ev.PointerID)
	binary.BigEndian.PutUint16(pl[4:6], ev.X)
	binary.BigEndian.PutUint16(pl[6:8], ev.Y)
	binary.BigEndian.PutUint16(pl[8:10], ev.ScreenWidth)
	binary.BigEndian.PutUint16(pl[10:12], ev.ScreenHeight)
	binary.BigEndian.PutUint16(pl[12:14], ev.Pressure)
	return EncodeFrame(FrameTouchEvent, uint16(ev.Action), tsUs, pl[:])
}

func DecodeTouchEvent(hdr FrameHeader, payload []byte) (TouchEvent, error) {
	if hdr.Type != FrameTouchEvent {
		return TouchEvent{}, ErrUnexpectedFrame
	}
	if len(payload) != 14 {
		return TouchEvent{}, ErrInvalidPayloadSize
	}
	return TouchEvent{
		Action:       TouchAction(hdr.Flags),
		PointerID:    binary.BigEndian.Uint32(payload[0:4]),
		X:            binary.BigEndian.Uint16(payload[4:6]),
		Y:            binary.BigEndian.Uint16(payload[6:8]),
		ScreenWidth:  binary.BigEndian.Uint16(payload[8:10]),
		ScreenHeight: binary.BigEndian.Uint16(payload[10:12]),
		Pressure:     binary.BigEndian.Uint16(payload[12:14]),
	}, nil
}

type ScrollEvent struct {
	X            uint16
	Y            uint16
	ScreenWidth  uint16
	ScreenHeight uint16
	HScroll      int32
	VScroll      int32
}

func EncodeScrollFrame(tsUs uint64, ev ScrollEvent) []byte {
	var pl [16]byte
	binary.BigEndian.PutUint16(pl[0:2], ev.X)
	binary.BigEndian.PutUint16(pl[2:4], ev.Y)
	binary.BigEndian.PutUint16(pl[4:6], ev.ScreenWidth)
	binary.BigEndian.PutUint16(pl[6:8], ev.ScreenHeight)
	binary.BigEndian.PutUint32(pl[8:12], uint32(ev.HScroll))
	binary.BigEndian.PutUint32(pl[12:16], uint32(ev.VScroll))
	return EncodeFrame(FrameScrollEvent, 0, tsUs, pl[:])
}

func DecodeScrollEvent(hdr FrameHeader, payload []byte) (ScrollEvent, error) {
	if hdr.Type != FrameScrollEvent {
		return ScrollEvent{}, ErrUnexpectedFrame
	}
	if len(payload) != 16 {
		return ScrollEvent{}, ErrInvalidPayloadSize
	}
	return ScrollEvent{
		X:            binary.BigEndian.Uint16(payload[0:2]),
		Y:            binary.BigEndian.Uint16(payload[2:4]),
		ScreenWidth:  binary.BigEndian.Uint16(payload[4:6]),
		ScreenHeight: binary.BigEndian.Uint16(payload[6:8]),
		HScroll:      int32(binary.BigEndian.Uint32(payload[8:12])),
		VScroll:      int32(binary.BigEndian.Uint32(payload[12:16])),
	}, nil
}

type KeyAction uint16

const (
	KeyActionDown  KeyAction = 0
	KeyActionUp    KeyAction = 1
	KeyActionClick KeyAction = 2
)

type KeyEvent struct {
	Action    KeyAction
	KeyCode   uint32
	MetaState uint32
}

func EncodeKeyFrame(tsUs uint64, ev KeyEvent) []byte {
	var pl [8]byte
	binary.BigEndian.PutUint32(pl[0:4], ev.KeyCode)
	binary.BigEndian.PutUint32(pl[4:8], ev.MetaState)
	return EncodeFrame(FrameKeyEvent, uint16(ev.Action), tsUs, pl[:])
}

func DecodeKeyEvent(hdr FrameHeader, payload []byte) (KeyEvent, error) {
	if hdr.Type != FrameKeyEvent {
		return KeyEvent{}, ErrUnexpectedFrame
	}
	if len(payload) != 8 {
		return KeyEvent{}, ErrInvalidPayloadSize
	}
	return KeyEvent{
		Action:    KeyAction(hdr.Flags),
		KeyCode:   binary.BigEndian.Uint32(payload[0:4]),
		MetaState: binary.BigEndian.Uint32(payload[4:8]),
	}, nil
}

func EncodeTextInjectFrame(tsUs uint64, text string) []byte {
	return EncodeFrame(FrameTextInject, 0, tsUs, []byte(text))
}

func DecodeTextInject(hdr FrameHeader, payload []byte) (string, error) {
	if hdr.Type != FrameTextInject {
		return "", ErrUnexpectedFrame
	}
	return string(payload), nil
}

func EncodeSetClipboardFrame(tsUs uint64, paste bool, text string) []byte {
	var flags uint16
	if paste {
		flags = 1
	}
	return EncodeFrame(FrameSetClipboard, flags, tsUs, []byte(text))
}

func DecodeSetClipboard(hdr FrameHeader, payload []byte) (bool, string, error) {
	if hdr.Type != FrameSetClipboard {
		return false, "", ErrUnexpectedFrame
	}
	return hdr.Flags == 1, string(payload), nil
}

func EncodeSetQualityFrame(tsUs uint64, cfg QualityConfig) []byte {
	var pl [6]byte
	binary.BigEndian.PutUint16(pl[0:2], cfg.MaxSize)
	binary.BigEndian.PutUint32(pl[2:6], cfg.BitRate)
	return EncodeFrame(FrameSetQuality, cfg.MaxFPS, tsUs, pl[:])
}

func DecodeSetQuality(hdr FrameHeader, payload []byte) (QualityConfig, error) {
	if hdr.Type != FrameSetQuality {
		return QualityConfig{}, ErrUnexpectedFrame
	}
	if len(payload) != 6 {
		return QualityConfig{}, ErrInvalidPayloadSize
	}
	return QualityConfig{
		MaxSize: binary.BigEndian.Uint16(payload[0:2]),
		BitRate: binary.BigEndian.Uint32(payload[2:6]),
		MaxFPS:  hdr.Flags,
	}, nil
}

type DeviceCommandType uint16

const (
	DeviceCmdRotate              DeviceCommandType = 1
	DeviceCmdScreenPowerOff      DeviceCommandType = 2
	DeviceCmdScreenPowerOn       DeviceCommandType = 3
	DeviceCmdExpandNotifications DeviceCommandType = 4
	DeviceCmdVolumeUp            DeviceCommandType = 5
	DeviceCmdVolumeDown          DeviceCommandType = 6
	DeviceCmdVolumeMute          DeviceCommandType = 7
)

func EncodeDeviceCommandFrame(tsUs uint64, cmd DeviceCommandType) []byte {
	return EncodeFrame(FrameDeviceCommand, uint16(cmd), tsUs, nil)
}

func DecodeDeviceCommand(hdr FrameHeader, payload []byte) (DeviceCommandType, error) {
	if hdr.Type != FrameDeviceCommand {
		return 0, ErrUnexpectedFrame
	}
	if len(payload) != 0 {
		return 0, ErrInvalidPayloadSize
	}
	return DeviceCommandType(hdr.Flags), nil
}

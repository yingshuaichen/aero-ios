# ESP32-S3 Zero-Signing Hardware HID Bridge (`aerotest-hid/1`)

Control **any unjailbroken iPhone / iPad (iOS 13.4–27+)** with **zero Apple ID signing, zero Xcode, and zero WebDriverAgent** using a \$3 / ¥20 **ESP32-S3** dev board paired with `aero-ios`.

## How It Works

```text
Host (macOS / Linux / Windows)
  └── aero-ios (CoreMediaIO 60fps H.264 + axAudit UI Tree + HID Bridge Client)
        │  NDJSON (`aerotest-hid/1`) over Serial UART / TCP / WebSocket
        ▼
  ESP32-S3 Dev Board (~$3)
        │  Native USB-HID Absolute Pointer + USB-HID Keyboard
        ▼
  Physical iPhone / iPad (AssistiveTouch enabled — zero WDA, zero signing!)
```

## 3-Step Setup

### 1. Flash `esp32_s3_hid.ino`
1. Open `esp32_s3_hid.ino` in **Arduino IDE 2.x** (install `esp32` board package ≥ 3.0 and `ArduinoJson` ≥ 6.x).
2. Select **Board**: `ESP32S3 Dev Module`, **USB Mode**: `USB-OTG (TinyUSB)`.
3. Flash via the UART port of the ESP32-S3 board.

### 2. Enable Pointer Control on iOS
On your iPhone / iPad:
- Go to **Settings → Accessibility → Touch → AssistiveTouch** and toggle **On**.
- Connect the ESP32-S3's **USB-OTG** port to the iPhone (USB-C direct cable on iPhone 15/16+, or Lightning-to-USB Camera Adapter on earlier models).
- Connect the ESP32-S3's **UART** port to your host computer (appears as `/dev/cu.usbserial-*` on macOS, `/dev/ttyUSB0` on Linux, or `COM3` on Windows).

### 3. Bind Hardware HID Endpoint in `aero-ios`

```bash
# Start aero-ios
aero-ios up

# Bind the hardware HID bridge to your iPhone UDID
curl -X POST http://127.0.0.1:8787/api/v1/devices/<UDID>/engine \
  -H 'Content-Type: application/json' \
  -d '{"preferredEngine":"hid-hybrid","hidEndpoint":"serial:///dev/cu.usbserial-0001"}'
```

> Tip: You can also bridge UART to TCP (`socat TCP-LISTEN:9876,reuseaddr,fork FILE:/dev/cu.usbserial-0001,b115200,raw,echo=0`) and bind `"hidEndpoint": "tcp://127.0.0.1:9876"` for remote/LAN control.

/*
 * aero-ios ESP32-S3 Hardware HID Bridge Firmware (aerotest-hid/1 NDJSON Protocol)
 *
 * Enables zero-WDA, zero-Apple-ID-signing, zero-jailbreak physical touch & key control
 * on any iOS 13.4–27+ iPhone/iPad over USB-HID or BLE-HID, paired with macOS CoreMediaIO
 * 60fps H.264 + 48kHz audio streaming in `aero-ios`.
 *
 * License: GNU AGPLv3 (part of https://github.com/yingshuaichen/aero-ios)
 *
 * Hardware:
 *   - Any ESP32-S3 dev board (~$3 / ¥20) with native USB OTG + Wi-Fi/BLE
 *   - Connect ESP32-S3 USB-UART (or Wi-Fi TCP port 9876) to your host running `aero-ios`
 *   - Pair ESP32-S3 BLE Mouse/Keyboard (or plug ESP32-S3 USB-OTG into iPhone via Lightning/USB-C)
 *
 * Protocol (`aerotest-hid/1` line-delimited JSON, normalized coordinates 0..10000):
 *   -> {"id":1,"op":"hello"}
 *   <- {"id":1,"ok":true,"proto":"aerotest-hid/1","device":"esp32-s3-hid","caps":["tap","swipe","long_press","touch","home","text"]}
 *   -> {"id":2,"op":"tap","x":5000,"y":8500}
 *   -> {"id":3,"op":"swipe","x1":5000,"y1":8000,"x2":5000,"y2":2000,"durationMs":300,"steps":15}
 *   -> {"id":4,"op":"home"}
 *   -> {"id":5,"op":"text","text":"hello"}
 */

#include <Arduino.h>
#include <ArduinoJson.h>
#include <USB.h>
#include <USBHID.h>
#include <USBHIDKeyboard.h>

// Absolute USB HID Digitizer / Mouse report (0..10000 normalized range)
USBHID HID;
USBHIDKeyboard Keyboard;

static const uint8_t REPORT_ID_ABS_MOUSE = 1;
static const uint8_t hidReportDescriptor[] = {
  0x05, 0x01,       // Usage Page (Generic Desktop)
  0x09, 0x02,       // Usage (Mouse)
  0xA1, 0x01,       // Collection (Application)
  0x85, REPORT_ID_ABS_MOUSE,
  0x09, 0x01,       //   Usage (Pointer)
  0xA1, 0x00,       //   Collection (Physical)
  0x05, 0x09,       //     Usage Page (Button)
  0x19, 0x01,       //     Usage Minimum (Button 1)
  0x29, 0x03,       //     Usage Maximum (Button 3)
  0x15, 0x00,       //     Logical Minimum (0)
  0x25, 0x01,       //     Logical Maximum (1)
  0x95, 0x03,       //     Report Count (3)
  0x75, 0x01,       //     Report Size (1)
  0x81, 0x02,       //     Input (Data, Variable, Absolute)
  0x95, 0x01,       //     Report Count (1)
  0x75, 0x05,       //     Report Size (5) padding
  0x81, 0x03,       //     Input (Constant)
  0x05, 0x01,       //     Usage Page (Generic Desktop)
  0x09, 0x30,       //     Usage (X)
  0x09, 0x31,       //     Usage (Y)
  0x15, 0x00,       //     Logical Minimum (0)
  0x26, 0x10, 0x27, //     Logical Maximum (10000)
  0x75, 0x10,       //     Report Size (16)
  0x95, 0x02,       //     Report Count (2)
  0x81, 0x02,       //     Input (Data, Variable, Absolute)
  0xC0,             //   End Collection
  0xC0              // End Collection
};

class AbsMouseDevice : public USBHIDDevice {
public:
  AbsMouseDevice() { HID.addDevice(this, sizeof(hidReportDescriptor)); }
  uint16_t _onGetDescriptor(uint8_t* buffer) override {
    memcpy(buffer, hidReportDescriptor, sizeof(hidReportDescriptor));
    return sizeof(hidReportDescriptor);
  }
  void sendReport(uint8_t buttons, uint16_t x, uint16_t y) {
    uint8_t pkt[5];
    pkt[0] = buttons;
    pkt[1] = x & 0xFF;
    pkt[2] = (x >> 8) & 0xFF;
    pkt[3] = y & 0xFF;
    pkt[4] = (y >> 8) & 0xFF;
    HID.SendReport(REPORT_ID_ABS_MOUSE, pkt, sizeof(pkt));
  }
};

AbsMouseDevice AbsMouse;
static String lineBuf;

static uint16_t clampNorm(int v) {
  if (v < 0) return 0;
  if (v > 10000) return 10000;
  return (uint16_t)v;
}

static void sendReply(uint64_t id, bool ok, const char* errMsg = nullptr) {
  StaticJsonDocument<256> doc;
  doc["id"] = id;
  doc["ok"] = ok;
  if (errMsg && errMsg[0] != '\0') {
    doc["error"] = errMsg;
  }
  serializeJson(doc, Serial0);
  Serial0.println();
}

static void handleCommand(const String& line) {
  StaticJsonDocument<1024> doc;
  DeserializationError err = deserializeJson(doc, line);
  if (err) {
    sendReply(0, false, "invalid json");
    return;
  }
  uint64_t id = doc["id"] | 0;
  const char* op = doc["op"] | "";

  if (strcmp(op, "hello") == 0) {
    StaticJsonDocument<512> resp;
    resp["id"] = id;
    resp["ok"] = true;
    resp["protocol"] = "aerotest-hid/1";
    resp["firmware"] = "esp32-s3-hid/0.3.1";
    resp["proto"] = "aerotest-hid/1";
    resp["device"] = "esp32-s3-hid";
    JsonArray caps = resp.createNestedArray("capabilities");
    caps.add("tap");
    caps.add("double_tap");
    caps.add("drag");
    caps.add("swipe");
    caps.add("long_press");
    caps.add("touch");
    caps.add("key");
    caps.add("home");
    caps.add("text");
    serializeJson(resp, Serial0);
    Serial0.println();
    return;
  }

  if (strcmp(op, "tap") == 0) {
    uint16_t x = clampNorm(doc["x"] | 5000);
    uint16_t y = clampNorm(doc["y"] | 5000);
    AbsMouse.sendReport(1, x, y);
    delay(35);
    AbsMouse.sendReport(0, x, y);
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "double_tap") == 0) {
    uint16_t x = clampNorm(doc["x"] | 5000);
    uint16_t y = clampNorm(doc["y"] | 5000);
    AbsMouse.sendReport(1, x, y);
    delay(30);
    AbsMouse.sendReport(0, x, y);
    delay(70);
    AbsMouse.sendReport(1, x, y);
    delay(30);
    AbsMouse.sendReport(0, x, y);
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "long_press") == 0) {
    uint16_t x = clampNorm(doc["x"] | 5000);
    uint16_t y = clampNorm(doc["y"] | 5000);
    int dur = doc["durationMs"] | 800;
    if (dur < 100) dur = 100;
    if (dur > 5000) dur = 5000;
    AbsMouse.sendReport(1, x, y);
    delay(dur);
    AbsMouse.sendReport(0, x, y);
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "swipe") == 0 || strcmp(op, "drag") == 0) {
    int x1 = clampNorm(doc["x1"] | 5000);
    int y1 = clampNorm(doc["y1"] | 8000);
    int x2 = clampNorm(doc["x2"] | 5000);
    int y2 = clampNorm(doc["y2"] | 2000);
    int dur = doc["durationMs"] | 300;
    int steps = doc["steps"] | 15;
    if (steps < 2) steps = 2;
    if (steps > 60) steps = 60;
    int stepDelay = max(4, dur / steps);
    AbsMouse.sendReport(1, x1, y1);
    for (int i = 1; i <= steps; i++) {
      delay(stepDelay);
      uint16_t cx = (uint16_t)(x1 + ((x2 - x1) * i) / steps);
      uint16_t cy = (uint16_t)(y1 + ((y2 - y1) * i) / steps);
      AbsMouse.sendReport(1, cx, cy);
    }
    delay(15);
    AbsMouse.sendReport(0, x2, y2);
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "touch_down") == 0 || strcmp(op, "touch_move") == 0) {
    AbsMouse.sendReport(1, clampNorm(doc["x"] | 0), clampNorm(doc["y"] | 0));
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "touch_up") == 0) {
    AbsMouse.sendReport(0, clampNorm(doc["x"] | 0), clampNorm(doc["y"] | 0));
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "home") == 0) {
    Keyboard.press(KEY_LEFT_GUI);
    Keyboard.press('h');
    delay(30);
    Keyboard.releaseAll();
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "key") == 0) {
    const char* code = doc["code"] | "";
    if (strcmp(code, "home") == 0) {
      Keyboard.press(KEY_LEFT_GUI);
      Keyboard.press('h');
      delay(30);
      Keyboard.releaseAll();
    } else if (strcmp(code, "enter") == 0) {
      Keyboard.write(KEY_RETURN);
    } else if (strcmp(code, "backspace") == 0) {
      Keyboard.write(KEY_BACKSPACE);
    } else if (strcmp(code, "clear_text") == 0) {
      Keyboard.press(KEY_LEFT_GUI);
      Keyboard.press('a');
      delay(25);
      Keyboard.releaseAll();
      delay(25);
      Keyboard.write(KEY_BACKSPACE);
    } else {
      sendReply(id, false, "unsupported key code");
      return;
    }
    sendReply(id, true);
    return;
  }

  if (strcmp(op, "text") == 0) {
    const char* text = doc["text"] | "";
    Keyboard.print(text);
    sendReply(id, true);
    return;
  }

  sendReply(id, false, "unsupported op");
}

void setup() {
  Serial0.begin(115200); // Control UART channel connected to host running aero-ios
  HID.begin();
  Keyboard.begin();
  USB.begin();
}

void loop() {
  while (Serial0.available()) {
    char c = (char)Serial0.read();
    if (c == '\n') {
      lineBuf.trim();
      if (lineBuf.length() > 0) {
        handleCommand(lineBuf);
      }
      lineBuf = "";
    } else if (c != '\r' && lineBuf.length() < 1024) {
      lineBuf += c;
    }
  }
}

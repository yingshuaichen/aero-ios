package protocol

import (
	"encoding/json"
	"testing"
)

func TestValidateIOSControlEngine(t *testing.T) {
	valid := map[string]string{
		"":                    IOSControlEngineAuto,
		"  ":                  IOSControlEngineAuto,
		"auto":                IOSControlEngineAuto,
		"COREDEVICE-NATIVE":   IOSControlEngineCoreDevice,
		"hid-hybrid":          IOSControlEngineHIDHybrid,
		"atia-native":         IOSControlEngineATIANative,
		"wda":                 IOSControlEngineWDA,
		"simulator":           IOSControlEngineSimulator,
	}
	for in, want := range valid {
		got, err := ValidateIOSControlEngine(in)
		if err != nil {
			t.Fatalf("ValidateIOSControlEngine(%q) unexpected error: %v", in, err)
		}
		if got != want {
			t.Fatalf("ValidateIOSControlEngine(%q) = %q, want %q", in, got, want)
		}
	}

	for _, bad := range []string{"invalid", "jailbreak", "usb"} {
		if _, err := ValidateIOSControlEngine(bad); err == nil {
			t.Fatalf("ValidateIOSControlEngine(%q) expected error, got nil", bad)
		}
	}
}

func TestValidateIOSHIDEndpoint(t *testing.T) {
	valid := []string{
		"",
		"tcp://192.168.1.50:9200",
		"tcp://127.0.0.1:9200",
		"ws://127.0.0.1:9200/hid",
		"wss://hid.local:9443/ws",
		"serial:///dev/cu.usbmodem14101",
		"serial:///dev/ttyUSB0",
		"serial:///dev/ttyACM1",
		"serial://COM4",
	}
	for _, ep := range valid {
		got, err := ValidateIOSHIDEndpoint(ep)
		if err != nil {
			t.Fatalf("ValidateIOSHIDEndpoint(%q) unexpected error: %v", ep, err)
		}
		if got != ep {
			t.Fatalf("ValidateIOSHIDEndpoint(%q) = %q, want %q", ep, got, ep)
		}
	}

	blocked := []string{
		"tcp://169.254.169.254:80",
		"tcp://[fe80::1]:9200",
		"ws://metadata.google.internal/hid",
		"tcp://192.168.1.50",
		"http://127.0.0.1:9200",
		"serial:///etc/passwd",
		"serial:///dev/cu/../etc/passwd",
		"tcp://user:pass@127.0.0.1:9200",
		"tcp://127.0.0.1:9200\n",
	}
	for _, ep := range blocked {
		if _, err := ValidateIOSHIDEndpoint(ep); err == nil {
			t.Fatalf("ValidateIOSHIDEndpoint(%q) expected error, got nil", ep)
		}
	}
}

func TestIOSControlStatusJSONRoundTrip(t *testing.T) {
	st := IOSControlStatus{
		Serial:             "00008130-0011223344556677",
		OSVersion:          "27.0",
		ActiveEngine:       IOSControlEngineCoreDevice,
		PreferredEngine:    IOSControlEngineAuto,
		ScreenEngine:       "coredevice-display",
		TouchEngine:        "coredevice-uhid",
		UITreeEngine:       "ax-audit-daemon",
		ZeroWDAReady:       true,
		RSDTunnelActive:    true,
		AXAuditReady:       true,
		CoreDeviceHIDReady: true,
		HIDBridgeEndpoint:  "tcp://192.168.1.50:9200",
		Message:            "Zero-WDA CoreDevice native engine active",
	}

	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal IOSControlStatus: %v", err)
	}
	var decoded IOSControlStatus
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal IOSControlStatus: %v", err)
	}
	if decoded != st {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v", decoded, st)
	}
}

func TestValidateCDPMethodAndDomain(t *testing.T) {
	validMethods := []string{"DOM.getDocument", "CSS.getComputedStyleForNode", "Page.captureScreenshot", "Runtime.evaluate"}
	for _, m := range validMethods {
		if err := ValidateCDPMethod(m); err != nil {
			t.Fatalf("expected valid CDP method %q, got err: %v", m, err)
		}
	}
	invalidMethods := []string{"", "DOM", "DOM.", ".getDocument", "DOM.get Document", "DOM.get;evil", "123.abc"}
	for _, m := range invalidMethods {
		if err := ValidateCDPMethod(m); err == nil {
			t.Fatalf("expected invalid CDP method %q to fail", m)
		}
	}
	if err := ValidateCDPDomain("Network"); err != nil {
		t.Fatalf("expected valid CDP domain Network, got %v", err)
	}
	if err := ValidateCDPDomain("Network.enable"); err == nil {
		t.Fatal("expected dotted string to fail ValidateCDPDomain")
	}
}

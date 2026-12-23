package ios

import (
	"context"
	"testing"

	"github.com/yingshuaichen/aero-ios/pkg/protocol"
)

func TestParseSimctlDevicesJSON(t *testing.T) {
	raw := []byte(`{
		"devices": {
			"com.apple.CoreSimulator.SimRuntime.iOS-18-2": [
				{
					"udid": "B1A2C3D4-1111-2222-3333-444455556666",
					"name": "iPhone 16 Pro",
					"state": "Booted",
					"isAvailable": true
				},
				{
					"udid": "SHUTDOWN-0000-0000-0000-000000000000",
					"name": "iPhone 15",
					"state": "Shutdown",
					"isAvailable": true
				},
				{
					"udid": "UNAVAIL-0000-0000-0000-000000000000",
					"name": "iPhone SE",
					"state": "Booted",
					"isAvailable": false
				}
			],
			"com.apple.CoreSimulator.SimRuntime.watchOS-11-2": [
				{
					"udid": "WATCH-0000-0000-0000-000000000000",
					"name": "Apple Watch Series 10",
					"state": "Booted",
					"isAvailable": true
				}
			]
		}
	}`)

	devs, err := ParseSimctlDevicesJSON(raw)
	if err != nil {
		t.Fatalf("ParseSimctlDevicesJSON returned error: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("expected 1 booted iOS simulator, got %d (%+v)", len(devs), devs)
	}
	if devs[0].UDID != "B1A2C3D4-1111-2222-3333-444455556666" {
		t.Fatalf("unexpected UDID: %s", devs[0].UDID)
	}
	if devs[0].Name != "iPhone 16 Pro" {
		t.Fatalf("unexpected Name: %s", devs[0].Name)
	}
	if devs[0].OSVersion != "18.2" {
		t.Fatalf("expected OSVersion 18.2, got %s", devs[0].OSVersion)
	}
}

func TestIsSimulatorSnapshot(t *testing.T) {
	sim := protocol.DeviceSnapshot{
		Platform: protocol.PlatformIOS,
		Brand:    SimulatorBrandLabel,
		Model:    "iPhone 16 Pro",
	}
	if !IsSimulatorSnapshot(sim) {
		t.Fatal("expected IsSimulatorSnapshot to return true for simulator snapshot")
	}

	phys := protocol.DeviceSnapshot{
		Platform: protocol.PlatformIOS,
		Brand:    "Apple",
		Model:    "iPhone 16 Pro",
	}
	if IsSimulatorSnapshot(phys) {
		t.Fatal("expected IsSimulatorSnapshot to return false for physical iPhone")
	}
}

func TestDiscoverer_FindsBootedSimulatorWhenNoPhysicalDevices(t *testing.T) {
	// Point usbmuxd to a non-existent socket so 0 physical devices are attached.
	d := NewDiscoverer(DiscoverConfig{
		USBMux:         NewUSBMuxClient("/tmp/aero-ios-nonexistent-usbmuxd.sock"),
		DisableXctrace: true,
		SimulatorRunner: func(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
			return []protocol.DeviceSnapshot{
				{
					Serial:    "SIM-BOOTED-1234",
					Platform:  protocol.PlatformIOS,
					Brand:     SimulatorBrandLabel,
					Model:     "iPhone 16 Pro",
					OSVersion: "18.2",
					State:     protocol.DeviceStateIdle,
				},
			}, nil
		},
	})

	devs, err := d.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices returned error: %v", err)
	}
	if len(devs) != 1 || devs[0].Serial != "SIM-BOOTED-1234" || devs[0].OSVersion != "18.2" {
		t.Fatalf("expected booted simulator even with 0 physical devices, got %+v", devs)
	}
}

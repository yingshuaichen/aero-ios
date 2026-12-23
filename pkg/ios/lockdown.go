package ios

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// PairRecord holds the trust/pairing cryptographic material managed by usbmuxd for an iOS device.
type PairRecord struct {
	HostID            string
	SystemBUID        string
	HostCertificate   []byte
	HostPrivateKey    []byte
	DeviceCertificate []byte
	RootCertificate   []byte
	EscrowBag         []byte
}

// ReadPairRecord queries usbmuxd (`ReadPairRecord`) for the host pairing record of `serial` (UDID).
// Works across macOS, Linux, and Windows without requiring root access to /var/db/lockdown.
func (c *USBMuxClient) ReadPairRecord(ctx context.Context, serial string) (PairRecord, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return PairRecord{}, errors.New("usbmuxd: serial must not be empty for ReadPairRecord")
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return PairRecord{}, err
	}
	defer conn.Close()

	dl := time.Now().Add(c.commandTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	tag := c.nextTag.Add(1)
	req := map[string]any{
		"BundleID":            "dev.aerotest.agent",
		"ClientVersionString": "aerotest-agent",
		"MessageType":         "ReadPairRecord",
		"PairRecordID":        serial,
		"ProgName":            "aerotest-agent",
		"kLibUSBMuxVersion":   3,
	}
	if err := writeUSBMuxPlistPacket(conn, tag, req); err != nil {
		return PairRecord{}, err
	}

	_, resp, err := readUSBMuxPlistPacket(conn)
	if err != nil {
		return PairRecord{}, err
	}

	rawData, ok := resp["PairRecordData"].([]byte)
	if !ok || len(rawData) == 0 {
		if num := asInt(resp["Number"]); num != 0 {
			return PairRecord{}, fmt.Errorf("usbmuxd ReadPairRecord(%s) failed with code %d (device may not be trusted yet)", serial, num)
		}
		return PairRecord{}, fmt.Errorf("usbmuxd ReadPairRecord(%s) returned empty PairRecordData", serial)
	}

	prMap, err := DecodePlist(rawData)
	if err != nil {
		return PairRecord{}, fmt.Errorf("usbmuxd decode PairRecordData for %s: %w", serial, err)
	}

	pr := PairRecord{
		HostID:            strings.TrimSpace(asString(prMap["HostID"])),
		SystemBUID:        strings.TrimSpace(asString(prMap["SystemBUID"])),
		HostCertificate:   asBytes(prMap["HostCertificate"]),
		HostPrivateKey:    asBytes(prMap["HostPrivateKey"]),
		DeviceCertificate: asBytes(prMap["DeviceCertificate"]),
		RootCertificate:   asBytes(prMap["RootCertificate"]),
		EscrowBag:         asBytes(prMap["EscrowBag"]),
	}
	if pr.HostID == "" || len(pr.HostCertificate) == 0 || len(pr.HostPrivateKey) == 0 {
		return PairRecord{}, fmt.Errorf("usbmuxd PairRecord for %s is incomplete (missing HostID or host keypair)", serial)
	}
	return pr, nil
}

// ResolveDeviceID looks up the numeric usbmuxd DeviceID for `serial` (UDID), preferring USB attachment.
func (c *USBMuxClient) ResolveDeviceID(ctx context.Context, serial string) (int, error) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return 0, errors.New("usbmuxd: serial must not be empty")
	}
	devs, err := c.ListDevices(ctx)
	if err != nil {
		return 0, err
	}
	for _, d := range devs {
		if strings.EqualFold(d.SerialNumber, serial) {
			return d.DeviceID, nil
		}
	}
	return 0, fmt.Errorf("usbmuxd: device %q not connected", serial)
}

func (pr PairRecord) tlsConfig() (*tls.Config, error) {
	cert, err := tls.X509KeyPair(pr.HostCertificate, pr.HostPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("ios tls keypair: %w", err)
	}
	return &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // Apple device certificates are self-signed per device UDID
		MinVersion:         tls.VersionTLS12,
	}, nil
}

// LockdownSession maintains an authenticated (TLS) lockdownd session to an iOS device on port 62078.
type LockdownSession struct {
	mux       *USBMuxClient
	serial    string
	deviceID  int
	pairRec   PairRecord
	sessionID string
	conn      net.Conn
}

// OpenLockdownSession connects to lockdownd, authenticates with the host PairRecord, and upgrades to TLS.
func (c *USBMuxClient) OpenLockdownSession(ctx context.Context, serial string) (*LockdownSession, error) {
	serial = strings.TrimSpace(serial)
	deviceID, err := c.ResolveDeviceID(ctx, serial)
	if err != nil {
		return nil, err
	}
	pr, err := c.ReadPairRecord(ctx, serial)
	if err != nil {
		return nil, err
	}

	conn, err := c.DialDevicePort(ctx, deviceID, LockdowndPort)
	if err != nil {
		return nil, err
	}

	dl := time.Now().Add(10 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	startReq := map[string]any{
		"HostID":          pr.HostID,
		"Label":           "aerotest",
		"ProtocolVersion": "2",
		"Request":         "StartSession",
	}
	if pr.SystemBUID != "" {
		startReq["SystemBUID"] = pr.SystemBUID
	}
	resp, err := lockdownRPC(conn, startReq)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("lockdownd StartSession(%s): %w", serial, err)
	}
	if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
		_ = conn.Close()
		return nil, fmt.Errorf("lockdownd StartSession(%s) error: %s", serial, errStr)
	}

	sessionID := strings.TrimSpace(asString(resp["SessionID"]))
	enableSSL, _ := resp["EnableSessionSSL"].(bool)

	activeConn := conn
	if enableSSL {
		tlsCfg, tErr := pr.tlsConfig()
		if tErr != nil {
			_ = conn.Close()
			return nil, tErr
		}
		tlsConn := tls.Client(conn, tlsCfg)
		if hErr := tlsConn.HandshakeContext(ctx); hErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("lockdownd TLS handshake(%s): %w", serial, hErr)
		}
		activeConn = tlsConn
	}

	_ = activeConn.SetDeadline(time.Time{})
	return &LockdownSession{
		mux:       c,
		serial:    serial,
		deviceID:  deviceID,
		pairRec:   pr,
		sessionID: sessionID,
		conn:      activeConn,
	}, nil
}

// RPC performs one length-prefixed XML plist request/response exchange on the active lockdownd session.
func (s *LockdownSession) RPC(ctx context.Context, req map[string]any) (map[string]any, error) {
	if s == nil || s.conn == nil {
		return nil, errors.New("lockdownd: session closed")
	}
	dl := time.Now().Add(10 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = s.conn.SetDeadline(dl)
	defer func() { _ = s.conn.SetDeadline(time.Time{}) }()

	if _, hasLabel := req["Label"]; !hasLabel {
		req["Label"] = "aerotest"
	}
	resp, err := lockdownRPC(s.conn, req)
	if err != nil {
		return nil, err
	}
	if errStr := strings.TrimSpace(asString(resp["Error"])); errStr != "" {
		return resp, fmt.Errorf("lockdownd %s error: %s", asString(req["Request"]), errStr)
	}
	return resp, nil
}

// GetValue queries a lockdownd key or domain inside the authenticated TLS session.
func (s *LockdownSession) GetValue(ctx context.Context, domain, key string) (any, error) {
	req := map[string]any{
		"Label":   "aerotest",
		"Request": "GetValue",
	}
	if domain != "" {
		req["Domain"] = domain
	}
	if key != "" {
		req["Key"] = key
	}
	resp, err := s.RPC(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp["Value"], nil
}

// StartService asks lockdownd to start `serviceName` on the device and returns its TCP port and SSL flag.
func (s *LockdownSession) StartService(ctx context.Context, serviceName string) (uint16, bool, error) {
	req := map[string]any{
		"Label":   "aerotest",
		"Request": "StartService",
		"Service": serviceName,
	}
	resp, err := s.RPC(ctx, req)
	if err != nil && len(s.pairRec.EscrowBag) > 0 && strings.Contains(strings.ToLower(err.Error()), "password") {
		req["EscrowBag"] = s.pairRec.EscrowBag
		resp, err = s.RPC(ctx, req)
	}
	if err != nil {
		return 0, false, fmt.Errorf("lockdownd StartService(%s): %w", serviceName, err)
	}
	port := asInt(resp["Port"])
	if port <= 0 || port > 65535 {
		return 0, false, fmt.Errorf("lockdownd StartService(%s): invalid port %d", serviceName, port)
	}
	enableSSL, _ := resp["EnableServiceSSL"].(bool)
	return uint16(port), enableSSL, nil
}

// Close gracefully stops the lockdownd session and closes the underlying transport.
func (s *LockdownSession) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	if s.sessionID != "" {
		_ = s.conn.SetDeadline(time.Now().Add(800 * time.Millisecond))
		_, _ = lockdownRPC(s.conn, map[string]any{
			"Label":     "aerotest",
			"Request":   "StopSession",
			"SessionID": s.sessionID,
		})
	}
	err := s.conn.Close()
	s.conn = nil
	return err
}

// DialService starts `serviceName` via authenticated lockdownd, dials the resulting device port via usbmuxd,
// and wraps the connection in TLS whenever lockdownd sets EnableServiceSSL=true.
func (c *USBMuxClient) DialService(ctx context.Context, serial, serviceName string) (net.Conn, error) {
	ld, err := c.OpenLockdownSession(ctx, serial)
	if err != nil {
		return nil, err
	}
	deviceID := ld.deviceID
	pr := ld.pairRec

	port, enableSSL, err := ld.StartService(ctx, serviceName)
	_ = ld.Close()
	if err != nil {
		return nil, err
	}

	conn, err := c.DialDevicePort(ctx, deviceID, port)
	if err != nil {
		return nil, fmt.Errorf("ios dial service %s (port %d): %w", serviceName, port, err)
	}

	if enableSSL {
		tlsCfg, tErr := pr.tlsConfig()
		if tErr != nil {
			_ = conn.Close()
			return nil, tErr
		}
		tlsConn := tls.Client(conn, tlsCfg)
		hCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if hErr := tlsConn.HandshakeContext(hCtx); hErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("ios service %s TLS handshake: %w", serviceName, hErr)
		}
		return tlsConn, nil
	}

	return conn, nil
}

func asBytes(v any) []byte {
	if b, ok := v.([]byte); ok {
		return b
	}
	return nil
}

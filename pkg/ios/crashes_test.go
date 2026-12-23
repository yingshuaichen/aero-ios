package ios

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
)

func startFakeAFCServer(t *testing.T, files map[string][]byte) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	go func() {
		defer serverConn.Close()
		openHandles := map[uint64]struct {
			data []byte
			off  int
		}{}
		var nextHandle uint64 = 100

		for {
			var hdr [afcHeaderSize]byte
			if _, err := io.ReadFull(serverConn, hdr[:]); err != nil {
				return
			}
			entireLen := binary.LittleEndian.Uint64(hdr[8:16])
			thisLen := binary.LittleEndian.Uint64(hdr[16:24])
			num := binary.LittleEndian.Uint64(hdr[24:32])
			op := binary.LittleEndian.Uint64(hdr[32:40])

			headerData := make([]byte, thisLen-afcHeaderSize)
			if len(headerData) > 0 {
				if _, err := io.ReadFull(serverConn, headerData); err != nil {
					return
				}
			}
			payload := make([]byte, entireLen-thisLen)
			if len(payload) > 0 {
				if _, err := io.ReadFull(serverConn, payload); err != nil {
					return
				}
			}

			reply := func(rop uint64, body []byte) {
				var rh [afcHeaderSize]byte
				copy(rh[0:8], afcMagic)
				binary.LittleEndian.PutUint64(rh[8:16], uint64(afcHeaderSize+len(body)))
				binary.LittleEndian.PutUint64(rh[16:24], uint64(afcHeaderSize))
				binary.LittleEndian.PutUint64(rh[24:32], num)
				binary.LittleEndian.PutUint64(rh[32:40], rop)
				_, _ = serverConn.Write(rh[:])
				if len(body) > 0 {
					_, _ = serverConn.Write(body)
				}
			}

			switch op {
			case afcOpReadDir:
				var buf bytes.Buffer
				for k := range files {
					buf.WriteString(strings.TrimPrefix(k, "/"))
					buf.WriteByte(0)
				}
				reply(afcOpData, buf.Bytes())
			case afcOpFileRefOpen:
				name := strings.TrimRight(string(headerData[8:]), "\x00")
				data, ok := files[name]
				if !ok {
					var st [8]byte
					binary.LittleEndian.PutUint64(st[:], 8) // object not found
					reply(afcOpStatus, st[:])
					continue
				}
				nextHandle++
				openHandles[nextHandle] = struct {
					data []byte
					off  int
				}{data: data}
				var hb [8]byte
				binary.LittleEndian.PutUint64(hb[:], nextHandle)
				reply(afcOpFileRefOpenRes, hb[:])
			case afcOpFileRefRead:
				h := binary.LittleEndian.Uint64(headerData[0:8])
				want := int(binary.LittleEndian.Uint64(headerData[8:16]))
				st := openHandles[h]
				if st.off >= len(st.data) {
					reply(afcOpData, nil)
					continue
				}
				end := st.off + want
				if end > len(st.data) {
					end = len(st.data)
				}
				chunk := st.data[st.off:end]
				st.off = end
				openHandles[h] = st
				reply(afcOpData, chunk)
			case afcOpFileRefClose:
				h := binary.LittleEndian.Uint64(headerData[0:8])
				delete(openHandles, h)
				var st [8]byte
				reply(afcOpStatus, st[:])
			}
		}
	}()
	return clientConn
}

func TestAFCClient_ReadBytes_MultiChunkAndCap(t *testing.T) {
	large := bytes.Repeat([]byte("CRASH_IPS_LINE\n"), 25000) // ~375KB > 256KB single chunk
	conn := startFakeAFCServer(t, map[string][]byte{
		"/Demo-2026-12-23.ips": large,
	})
	afc := &afcClient{conn: conn}

	got, err := afc.ReadBytes("/Demo-2026-12-23.ips", 1<<20)
	if err != nil {
		t.Fatalf("ReadBytes full: %v", err)
	}
	if !bytes.Equal(got, large) {
		t.Fatalf("ReadBytes mismatch: got %d bytes, want %d", len(got), len(large))
	}

	capped, err := afc.ReadBytes("/Demo-2026-12-23.ips", 1024)
	if err != nil {
		t.Fatalf("ReadBytes capped: %v", err)
	}
	if len(capped) != 1024 {
		t.Fatalf("expected capped len 1024, got %d", len(capped))
	}
}

func TestSanitizeAFCRemotePath(t *testing.T) {
	if got, err := sanitizeAFCRemotePath("Downloads/test.log"); err != nil || got != "/Downloads/test.log" {
		t.Fatalf("expected /Downloads/test.log, got (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "../etc/passwd", "/DCIM/../../secret", "bad\npath"} {
		if _, err := sanitizeAFCRemotePath(bad); err == nil {
			t.Fatalf("expected error for unsafe path %q", bad)
		}
	}
}

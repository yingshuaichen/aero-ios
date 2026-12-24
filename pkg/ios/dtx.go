package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dtxMagic               = 0x1f3d5b79
	dtxHeaderSize          = 32
	dtxPayloadHeaderSize   = 16
	dtxAuxMagic            = 0x01f0
	dtxFlagEmpty           = 0x00
	dtxFlagObjCInvoke      = 0x02
	dtxFlagObjectResponse  = 0x03
	dtxFlagErrorResponse   = 0x04
	dtxAuxKeyEmpty         = 0x0a
	dtxAuxTypeArchivedObj  = 0x02
	dtxAuxTypeInt32        = 0x03
	dtxAuxTypeInt64        = 0x04
	dtxMaxMessageBytes     = 32 << 20
)

// dtxArg represents a single typed argument in a DTX auxiliary dictionary.
type dtxArg struct {
	kind uint32 // dtxAuxTypeArchivedObj, dtxAuxTypeInt32, or dtxAuxTypeInt64
	val  any
}

func dtxObjArg(v any) dtxArg   { return dtxArg{kind: dtxAuxTypeArchivedObj, val: v} }
func dtxInt32Arg(v int32) dtxArg { return dtxArg{kind: dtxAuxTypeInt32, val: v} }
func dtxInt64Arg(v int64) dtxArg { return dtxArg{kind: dtxAuxTypeInt64, val: v} }

type dtxIncomingMsg struct {
	Identifier        uint32
	ConversationIndex uint32
	ChannelCode       uint32
	ExpectsReply      bool
	Flags             uint32
	Selector          string
	Object            any
	AuxArgs           []any
	RawObject         []byte
}

// dtxConn implements Apple's DTX binary RPC protocol used by testmanagerd and DVTSecureSocketProxy.
type dtxConn struct {
	conn      net.Conn
	writeMu   sync.Mutex
	nextID    atomic.Uint32
	nextChan  atomic.Uint32
	pendingMu sync.Mutex
	pending   map[uint32]chan dtxIncomingMsg

	onRequest func(msg dtxIncomingMsg)

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	doneCh    chan struct{}
}

func newDTXConn(ctx context.Context, conn net.Conn, onRequest func(dtxIncomingMsg)) *dtxConn {
	cCtx, cancel := context.WithCancel(ctx)
	d := &dtxConn{
		conn:      conn,
		pending:   make(map[uint32]chan dtxIncomingMsg),
		onRequest: onRequest,
		ctx:       cCtx,
		cancel:    cancel,
		doneCh:    make(chan struct{}),
	}
	go d.readLoop()
	return d
}

func (d *dtxConn) Close() error {
	var err error
	d.closeOnce.Do(func() {
		d.cancel()
		err = d.conn.Close()
		d.pendingMu.Lock()
		for id, ch := range d.pending {
			close(ch)
			delete(d.pending, id)
		}
		d.pendingMu.Unlock()
	})
	return err
}

func (d *dtxConn) Done() <-chan struct{} {
	return d.doneCh
}

// NotifyCapabilities announces host DTX capabilities on root channel 0.
func (d *dtxConn) NotifyCapabilities(ctx context.Context) error {
	caps := map[string]any{
		"com.apple.private.DTXBlockCompression": int64(2),
		"com.apple.private.DTXConnection":       int64(1),
	}
	_, err := d.Invoke(ctx, 0, "_notifyOfPublishedCapabilities:", false, dtxObjArg(caps))
	return err
}

// RequestChannel opens a named DTX service channel and returns its assigned channelCode.
func (d *dtxConn) RequestChannel(ctx context.Context, identifier string) (uint32, error) {
	code := d.nextChan.Add(1)
	_, err := d.Invoke(ctx, 0, "_requestChannelWithCode:identifier:", true, dtxInt32Arg(int32(code)), dtxObjArg(identifier))
	if err != nil {
		return 0, fmt.Errorf("dtx RequestChannel(%s): %w", identifier, err)
	}
	return code, nil
}

// Invoke sends an ObjC selector invocation on `channelCode` and optionally waits for the reply.
func (d *dtxConn) Invoke(ctx context.Context, channelCode uint32, selector string, expectsReply bool, args ...dtxArg) (dtxIncomingMsg, error) {
	selBytes, err := ArchiveNSKeyedObject(selector)
	if err != nil {
		return dtxIncomingMsg{}, fmt.Errorf("dtx archive selector %q: %w", selector, err)
	}

	var auxBytes []byte
	if len(args) > 0 {
		auxBytes, err = encodeDTXAux(args)
		if err != nil {
			return dtxIncomingMsg{}, fmt.Errorf("dtx encode aux for %q: %w", selector, err)
		}
	}

	id := d.nextID.Add(1)
	var replyCh chan dtxIncomingMsg
	if expectsReply {
		replyCh = make(chan dtxIncomingMsg, 1)
		d.pendingMu.Lock()
		d.pending[id] = replyCh
		d.pendingMu.Unlock()
		defer func() {
			d.pendingMu.Lock()
			delete(d.pending, id)
			d.pendingMu.Unlock()
		}()
	}

	if err := d.sendMessage(id, 0, channelCode, expectsReply, dtxFlagObjCInvoke, auxBytes, selBytes); err != nil {
		return dtxIncomingMsg{}, err
	}
	if !expectsReply {
		return dtxIncomingMsg{}, nil
	}

	select {
	case msg, ok := <-replyCh:
		if !ok {
			return dtxIncomingMsg{}, fmt.Errorf("dtx connection closed awaiting reply for %q", selector)
		}
		if msg.Flags == dtxFlagErrorResponse {
			return msg, fmt.Errorf("dtx remote error for %q: %v", selector, msg.Object)
		}
		return msg, nil
	case <-ctx.Done():
		return dtxIncomingMsg{}, fmt.Errorf("dtx timeout awaiting reply for %q: %w", selector, ctx.Err())
	case <-d.doneCh:
		return dtxIncomingMsg{}, fmt.Errorf("dtx stream ended awaiting reply for %q", selector)
	}
}

// SendReply sends an acknowledgment or object reply back to a daemon-initiated DTX invocation.
func (d *dtxConn) SendReply(req dtxIncomingMsg, obj any) error {
	var objBytes []byte
	flags := uint32(dtxFlagEmpty)
	if obj != nil {
		var err error
		objBytes, err = ArchiveNSKeyedObject(obj)
		if err != nil {
			return err
		}
		flags = dtxFlagObjectResponse
	}
	return d.sendMessage(req.Identifier, req.ConversationIndex+1, req.ChannelCode, false, flags, nil, objBytes)
}

func (d *dtxConn) sendMessage(id, convIdx, channelCode uint32, expectsReply bool, flags uint32, auxBytes, objBytes []byte) error {
	totalPayload := uint64(len(auxBytes) + len(objBytes))
	bodyLen := uint32(dtxPayloadHeaderSize) + uint32(totalPayload)

	var hdr [dtxHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], dtxMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], dtxHeaderSize)
	binary.LittleEndian.PutUint16(hdr[8:10], 0) // fragmentId
	binary.LittleEndian.PutUint16(hdr[10:12], 1) // fragmentCount
	binary.LittleEndian.PutUint32(hdr[12:16], bodyLen)
	binary.LittleEndian.PutUint32(hdr[16:20], id)
	binary.LittleEndian.PutUint32(hdr[20:24], convIdx)
	binary.LittleEndian.PutUint32(hdr[24:28], channelCode)
	if expectsReply {
		binary.LittleEndian.PutUint32(hdr[28:32], 1)
	}

	var pHdr [dtxPayloadHeaderSize]byte
	binary.LittleEndian.PutUint32(pHdr[0:4], flags)
	binary.LittleEndian.PutUint32(pHdr[4:8], uint32(len(auxBytes)))
	binary.LittleEndian.PutUint64(pHdr[8:16], totalPayload)

	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	_ = d.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	defer func() { _ = d.conn.SetWriteDeadline(time.Time{}) }()

	if err := writeAll(d.conn, hdr[:]); err != nil {
		return err
	}
	if err := writeAll(d.conn, pHdr[:]); err != nil {
		return err
	}
	if len(auxBytes) > 0 {
		if err := writeAll(d.conn, auxBytes); err != nil {
			return err
		}
	}
	if len(objBytes) > 0 {
		if err := writeAll(d.conn, objBytes); err != nil {
			return err
		}
	}
	return nil
}

func (d *dtxConn) readLoop() {
	defer close(d.doneCh)
	defer d.Close()

	type fragAcc struct {
		expectedCount uint16
		received      uint16
		buf           bytes.Buffer
		id            uint32
		convIdx       uint32
		channelCode   uint32
		expectsReply  bool
	}
	frags := make(map[uint32]*fragAcc)

	var hdr [dtxHeaderSize]byte
	for {
		if _, err := io.ReadFull(d.conn, hdr[:]); err != nil {
			return
		}
		magic := binary.LittleEndian.Uint32(hdr[0:4])
		if magic != dtxMagic {
			return
		}
		cb := binary.LittleEndian.Uint32(hdr[4:8])
		if cb > dtxHeaderSize {
			extra := cb - dtxHeaderSize
			if extra > 64*1024 {
				return
			}
			skip := make([]byte, extra)
			if _, err := io.ReadFull(d.conn, skip); err != nil {
				return
			}
		}
		fragID := binary.LittleEndian.Uint16(hdr[8:10])
		fragCount := binary.LittleEndian.Uint16(hdr[10:12])
		length := binary.LittleEndian.Uint32(hdr[12:16])
		id := binary.LittleEndian.Uint32(hdr[16:20])
		convIdx := binary.LittleEndian.Uint32(hdr[20:24])
		channelCode := binary.LittleEndian.Uint32(hdr[24:28])
		expectsReply := binary.LittleEndian.Uint32(hdr[28:32]) != 0

		if fragCount > 1 && fragID == 0 {
			// Fragment 0 in Apple DTX is an announcement header with zero inline payload.
			frags[id] = &fragAcc{
				expectedCount: fragCount,
				received:      1,
				id:            id,
				convIdx:       convIdx,
				channelCode:   channelCode,
				expectsReply:  expectsReply,
			}
			continue
		}

		if length > dtxMaxMessageBytes {
			return
		}
		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(d.conn, payload); err != nil {
				return
			}
		}

		var fullPayload []byte
		if fragCount > 1 {
			acc := frags[id]
			if acc == nil {
				acc = &fragAcc{
					expectedCount: fragCount,
					id:            id,
					convIdx:       convIdx,
					channelCode:   channelCode,
					expectsReply:  expectsReply,
				}
				frags[id] = acc
			}
			if acc.buf.Len()+len(payload) > dtxMaxMessageBytes {
				delete(frags, id)
				return
			}
			acc.buf.Write(payload)
			acc.received++
			if acc.received < acc.expectedCount {
				continue
			}
			fullPayload = acc.buf.Bytes()
			delete(frags, id)
		} else {
			fullPayload = payload
		}

		msg := parseDTXPayload(id, convIdx, channelCode, expectsReply, fullPayload)
		d.dispatchIncoming(msg)
	}
}

func (d *dtxConn) dispatchIncoming(msg dtxIncomingMsg) {
	if msg.ConversationIndex > 0 {
		d.pendingMu.Lock()
		ch, ok := d.pending[msg.Identifier]
		if ok {
			delete(d.pending, msg.Identifier)
		}
		d.pendingMu.Unlock()
		if ok {
			select {
			case ch <- msg:
			default:
			}
			return
		}
	}

	if d.onRequest != nil {
		go d.onRequest(msg)
		return
	}
	if msg.ExpectsReply {
		_ = d.SendReply(msg, nil)
	}
}

func parseDTXPayload(id, convIdx, channelCode uint32, expectsReply bool, raw []byte) dtxIncomingMsg {
	msg := dtxIncomingMsg{
		Identifier:        id,
		ConversationIndex: convIdx,
		ChannelCode:       channelCode,
		ExpectsReply:      expectsReply,
	}
	if len(raw) < dtxPayloadHeaderSize {
		return msg
	}
	flags := binary.LittleEndian.Uint32(raw[0:4])
	auxLen := binary.LittleEndian.Uint32(raw[4:8])
	totalLen := binary.LittleEndian.Uint64(raw[8:16])
	msg.Flags = flags & 0x0f

	body := raw[dtxPayloadHeaderSize:]
	if uint64(len(body)) < totalLen {
		totalLen = uint64(len(body))
	}
	if uint64(auxLen) > totalLen {
		auxLen = uint32(totalLen)
	}
	auxBytes := body[:auxLen]
	objBytes := body[auxLen:totalLen]
	msg.RawObject = objBytes

	if len(auxBytes) > 0 {
		msg.AuxArgs = decodeDTXAux(auxBytes)
	}
	if len(objBytes) > 0 {
		if val, err := unarchiveNSKeyedObject(objBytes); err == nil {
			msg.Object = val
			if s, ok := val.(string); ok {
				msg.Selector = s
			}
		}
	}
	return msg
}

func encodeDTXAux(args []dtxArg) ([]byte, error) {
	var entries bytes.Buffer
	for _, arg := range args {
		_ = binary.Write(&entries, binary.LittleEndian, uint32(dtxAuxKeyEmpty))
		_ = binary.Write(&entries, binary.LittleEndian, arg.kind)
		switch arg.kind {
		case dtxAuxTypeArchivedObj:
			blob, err := ArchiveNSKeyedObject(arg.val)
			if err != nil {
				return nil, err
			}
			_ = binary.Write(&entries, binary.LittleEndian, uint32(len(blob)))
			entries.Write(blob)
		case dtxAuxTypeInt32:
			v, _ := arg.val.(int32)
			_ = binary.Write(&entries, binary.LittleEndian, v)
		case dtxAuxTypeInt64:
			v, _ := arg.val.(int64)
			_ = binary.Write(&entries, binary.LittleEndian, v)
		default:
			return nil, fmt.Errorf("dtx aux: unsupported kind %d", arg.kind)
		}
	}

	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint64(dtxAuxMagic))
	_ = binary.Write(&out, binary.LittleEndian, uint64(entries.Len()))
	out.Write(entries.Bytes())
	return out.Bytes(), nil
}

func decodeDTXAux(data []byte) []any {
	if len(data) < 16 {
		return nil
	}
	totalLen := binary.LittleEndian.Uint64(data[8:16])
	pos := 16
	rem := uint64(len(data) - 16)
	if totalLen > rem {
		totalLen = rem
	}
	end := 16 + int(totalLen)
	var out []any
	for pos+8 <= end {
		keyType := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		if keyType == dtxAuxTypeArchivedObj {
			// Skip named key blob if present
			if pos+4 > end {
				break
			}
			kLen := binary.LittleEndian.Uint32(data[pos : pos+4])
			pos += 4
			if uint64(kLen) > uint64(end-pos) {
				break
			}
			pos += int(kLen)
			if pos+4 > end {
				break
			}
		}
		valType := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		switch valType {
		case dtxAuxTypeArchivedObj:
			if pos+4 > end {
				return out
			}
			vLen := binary.LittleEndian.Uint32(data[pos : pos+4])
			pos += 4
			if uint64(vLen) > uint64(end-pos) {
				return out
			}
			if val, err := unarchiveNSKeyedObject(data[pos : pos+int(vLen)]); err == nil {
				out = append(out, val)
			}
			pos += int(vLen)
		case dtxAuxTypeInt32:
			if pos+4 > end {
				return out
			}
			out = append(out, int64(int32(binary.LittleEndian.Uint32(data[pos:pos+4]))))
			pos += 4
		case dtxAuxTypeInt64:
			if pos+8 > end {
				return out
			}
			out = append(out, int64(binary.LittleEndian.Uint64(data[pos:pos+8])))
			pos += 8
		default:
			return out
		}
	}
	return out
}

// unarchiveNSKeyedObject decodes simple NSKeyedArchiver bplist00 payloads returned by Apple DTX services.
func unarchiveNSKeyedObject(data []byte) (any, error) {
	raw, err := decodeBinaryPlist(data)
	if err != nil {
		return nil, err
	}
	rootDict, ok := raw.(map[string]any)
	if !ok {
		return raw, nil
	}
	objects, ok := rootDict["$objects"].([]any)
	if !ok || len(objects) == 0 {
		return rootDict, nil
	}
	topMap, _ := rootDict["$top"].(map[string]any)
	if topMap == nil {
		return rootDict, nil
	}
	rootRef, has := topMap["root"]
	if !has {
		for _, v := range topMap {
			rootRef = v
			break
		}
	}

	var resolve func(v any, depth int) any
	resolve = func(v any, depth int) any {
		if depth > 32 {
			return nil
		}
		if uid, ok := v.(bplistUID); ok {
			idx := int(uid)
			if idx <= 0 || idx >= len(objects) {
				return nil
			}
			return resolve(objects[idx], depth+1)
		}
		if m, ok := v.(map[string]any); ok {
			// NSDictionary
			if keys, hasK := m["NS.keys"].([]any); hasK {
				vals, _ := m["NS.objects"].([]any)
				out := make(map[string]any, len(keys))
				for i, k := range keys {
					ks := fmt.Sprint(resolve(k, depth+1))
					var vv any
					if i < len(vals) {
						vv = resolve(vals[i], depth+1)
					}
					out[ks] = vv
				}
				return out
			}
			// NSArray
			if elems, hasE := m["NS.objects"].([]any); hasE {
				out := make([]any, len(elems))
				for i, e := range elems {
					out[i] = resolve(e, depth+1)
				}
				return out
			}
			// NSString / NSMutableString
			if nsStr, hasS := m["NS.string"].(string); hasS {
				return nsStr
			}
			// NSData / NSMutableData
			if nsData, hasD := m["NS.data"].([]byte); hasD {
				return nsData
			}
			// NSError
			if dom, hasDom := m["NSDomain"]; hasDom {
				code := m["NSCode"]
				userInfo := resolve(m["NSUserInfo"], depth+1)
				return fmt.Sprintf("NSError(domain=%v, code=%v, info=%v)", resolve(dom, depth+1), code, userInfo)
			}
			out := make(map[string]any, len(m))
			for k, val := range m {
				if k == "$class" {
					if clsObj, ok := resolve(val, depth+1).(map[string]any); ok {
						if cn, ok := clsObj["$classname"].(string); ok && cn != "" {
							out["$class"] = cn
						}
					}
					continue
				}
				out[k] = resolve(val, depth+1)
			}
			return out
		}
		return v
	}

	return resolve(rootRef, 0), nil
}

// Verify errors is imported cleanly for future error wrapping.
var _ = errors.New

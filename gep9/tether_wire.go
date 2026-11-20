package gep9

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"time"
)

// COBS wire protocol opcodes shared with tfr9/v5 tether.
const (
	TetherHello    = 178 // T_HELLO
	TetherRpc      = 180 // T_RPC
	TetherPicoRpc  = 181 // T_PICO_RPC
	TetherWallTime = 182 // T_WALLTIME
	TetherSigInt   = 183 // T_SIGINT
	TetherFoggyNet = 184 // P_FOGGYNET (bidirectional Becker serial tunnel)
	TetherPutChar  = 193 // C_PUTCHAR
	TetherShutdown = 255 // C_SHUTDOWN
)

// cobsChecksum computes one's complement of modulo-256 sum (matching tfr9/v5/host/internal/cobs).
func cobsChecksum(data []byte) byte {
	var sum byte
	for _, b := range data {
		sum += b
	}
	return ^sum
}

func cobsVerifyChecksum(data []byte) bool {
	var sum byte
	for _, b := range data {
		sum += b
	}
	return sum == 0xFF
}

// CobsEncode encodes data with trailing 1's-complement checksum + COBS framing (without 0x00 delimiters).
func CobsEncode(data []byte, useChecksums bool) []byte {
	payload := data
	if useChecksums {
		payload = make([]byte, len(data)+1)
		copy(payload, data)
		payload[len(data)] = cobsChecksum(data)
	}
	dst := make([]byte, 0, len(payload)+len(payload)/254+1)
	dst = append(dst, 0)
	codeIdx := 0
	code := byte(1)
	for _, b := range payload {
		if b == 0 {
			dst[codeIdx] = code
			dst = append(dst, 0)
			codeIdx = len(dst) - 1
			code = 1
		} else {
			dst = append(dst, b)
			code++
			if code == 0xFF {
				dst[codeIdx] = code
				dst = append(dst, 0)
				codeIdx = len(dst) - 1
				code = 1
			}
		}
	}
	dst[codeIdx] = code
	return dst
}

// CobsDecode decodes a single COBS frame (between 0x00 delimiters) and verifies/strips checksum if enabled.
func CobsDecode(data []byte, useChecksums bool) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	dst := make([]byte, 0, len(data))
	ptr := 0
	for ptr < len(data) {
		code := int(data[ptr])
		if code == 0 {
			return nil, fmt.Errorf("cobs: zero code byte")
		}
		ptr++
		copyLen := code - 1
		if ptr+copyLen > len(data) {
			return nil, fmt.Errorf("cobs: truncated block")
		}
		for i := 0; i < copyLen; i++ {
			if data[ptr+i] == 0 {
				return nil, fmt.Errorf("cobs: zero data byte")
			}
			dst = append(dst, data[ptr+i])
		}
		ptr += copyLen
		if ptr < len(data) && code < 0xFF {
			dst = append(dst, 0)
		}
	}
	if useChecksums {
		if len(dst) < 2 || !cobsVerifyChecksum(dst) {
			return nil, fmt.Errorf("cobs: checksum mismatch")
		}
		return dst[:len(dst)-1], nil
	}
	return dst, nil
}

// TetherSession bridges gep9's console, RTC, PicoRPC, and Becker ($FF45-$FF46) stream
// over tether's COBS wire protocol.
type TetherSession struct {
	bus          *Bus
	r            io.Reader
	w            io.Writer
	useChecksums bool

	writeMu sync.Mutex

	conMu  sync.Mutex
	conBuf []byte

	bckMu  sync.Mutex
	bckBuf []byte

	closed chan struct{}
	once   sync.Once
}

// StartTetherSession attaches a COBS tether wire session to bus.
func StartTetherSession(r io.Reader, w io.Writer, bus *Bus, useChecksums bool) *TetherSession {
	ts := &TetherSession{
		bus:          bus,
		r:            r,
		w:            w,
		useChecksums: useChecksums,
		closed:       make(chan struct{}),
	}

	bus.mu.Lock()
	bus.TetherActive = true
	bus.ConsoleOut = &tetherConsoleWriter{ts: ts}
	bus.JbOnBeckerTx = ts.queueBeckerTx
	bus.JbOnBeckerFlush = ts.FlushBeckerTx
	bus.mu.Unlock()

	// Send initial 0x00 sync delimiter.
	_ = ts.writeRaw([]byte{0x00})

	go ts.flusherLoop()
	go ts.readerLoop()
	return ts
}

type tetherConsoleWriter struct {
	ts *TetherSession
}

func (cw *tetherConsoleWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	cw.ts.conMu.Lock()
	defer cw.ts.conMu.Unlock()
	cw.ts.conBuf = append(cw.ts.conBuf, p...)
	shouldFlush := len(cw.ts.conBuf) >= 128
	if !shouldFlush {
		for _, b := range p {
			if b == '\r' || b == '\n' || b == 0x08 || b == 0x07 {
				shouldFlush = true
				break
			}
		}
	}
	if shouldFlush {
		cw.ts.flushConsoleLocked()
	}
	return len(p), nil
}

func (ts *TetherSession) writeRaw(raw []byte) error {
	ts.writeMu.Lock()
	defer ts.writeMu.Unlock()
	_, err := ts.w.Write(raw)
	return err
}

// SendPacket encodes a single COBS packet surrounded by 0x00 frame delimiters.
func (ts *TetherSession) SendPacket(pkt []byte) error {
	if len(pkt) == 0 {
		return nil
	}
	enc := CobsEncode(pkt, ts.useChecksums)
	frame := make([]byte, 0, len(enc)+2)
	frame = append(frame, 0x00)
	frame = append(frame, enc...)
	frame = append(frame, 0x00)
	return ts.writeRaw(frame)
}

// FlushConsole sends any buffered console bytes in C_PUTCHAR (193) chunks.
// Holding conMu across SendPacket preserves strict FIFO ordering against flusherLoop.
func (ts *TetherSession) FlushConsole() {
	ts.conMu.Lock()
	defer ts.conMu.Unlock()
	ts.flushConsoleLocked()
}

func (ts *TetherSession) flushConsoleLocked() {
	if len(ts.conBuf) == 0 {
		return
	}
	pending := ts.conBuf
	ts.conBuf = nil

	const maxChunk = 256
	for len(pending) > 0 {
		n := len(pending)
		if n > maxChunk {
			n = maxChunk
		}
		pkt := make([]byte, 1+n)
		pkt[0] = TetherPutChar
		copy(pkt[1:], pending[:n])
		_ = ts.SendPacket(pkt)
		pending = pending[n:]
	}
}

func (ts *TetherSession) queueBeckerTx(b byte) {
	ts.bckMu.Lock()
	defer ts.bckMu.Unlock()
	ts.bckBuf = append(ts.bckBuf, b)
	if len(ts.bckBuf) >= 512 {
		ts.flushBeckerTxLocked()
	}
}

// FlushBeckerTx sends any buffered Becker TX bytes as P_FOGGYNET (184) COBS packets.
// Holding bckMu across SendPacket preserves strict FIFO byte ordering against flusherLoop.
func (ts *TetherSession) FlushBeckerTx() {
	ts.bckMu.Lock()
	defer ts.bckMu.Unlock()
	ts.flushBeckerTxLocked()
}

func (ts *TetherSession) flushBeckerTxLocked() {
	if len(ts.bckBuf) == 0 {
		return
	}
	pending := ts.bckBuf
	ts.bckBuf = nil

	const maxChunk = 512
	for len(pending) > 0 {
		n := len(pending)
		if n > maxChunk {
			n = maxChunk
		}
		pkt := make([]byte, 1+n)
		pkt[0] = TetherFoggyNet
		copy(pkt[1:], pending[:n])
		_ = ts.SendPacket(pkt)
		pending = pending[n:]
	}
}

// SendShutdown flushes pending console/Becker output and sends C_SHUTDOWN (255).
func (ts *TetherSession) SendShutdown(exitCode int) {
	ts.FlushConsole()
	ts.FlushBeckerTx()
	_ = ts.SendPacket([]byte{TetherShutdown, byte(exitCode)})
}

// Close stops background flushers.
func (ts *TetherSession) Close() {
	ts.once.Do(func() {
		close(ts.closed)
	})
}

func (ts *TetherSession) flusherLoop() {
	ticker := time.NewTicker(1 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ts.closed:
			return
		case <-ticker.C:
			ts.FlushConsole()
			ts.FlushBeckerTx()
		}
	}
}

func (ts *TetherSession) readerLoop() {
	buf := make([]byte, 4096)
	var cur []byte
	for {
		n, err := ts.r.Read(buf)
		if n > 0 {
			for _, b := range buf[:n] {
				if b == 0 {
					if len(cur) > 0 {
						pkt, decErr := CobsDecode(cur, ts.useChecksums)
						if decErr == nil && len(pkt) > 0 {
							ts.handlePacket(pkt)
						}
						cur = cur[:0]
					}
				} else {
					cur = append(cur, b)
				}
			}
		}
		if err != nil {
			// Tether disconnected (e.g., user quit with ^]): halt emulator cleanly.
			ts.Close()
			if ts.bus != nil && ts.bus.OnHalt != nil {
				ts.bus.OnHalt(0)
			}
			return
		}
	}
}

func (ts *TetherSession) handlePacket(pkt []byte) {
	cmd := pkt[0]
	switch {
	case cmd >= 1 && cmd <= 127:
		ts.bus.EnqueueRawConsoleKey(cmd)

	case cmd == TetherPutChar:
		for _, ch := range pkt[1:] {
			ts.bus.EnqueueRawConsoleKey(ch)
		}

	case cmd == TetherHello:
		// Ignore T_HELLO handshake packet.

	case cmd == TetherWallTime:
		if len(pkt) >= 5 {
			sec := binary.BigEndian.Uint32(pkt[1:5])
			ts.bus.SetWallTime(sec)
		}

	case cmd == TetherFoggyNet:
		if len(pkt) > 1 {
			ts.bus.EnqueueBeckerRx(pkt[1:])
		}

	case cmd == TetherPicoRpc:
		ts.handlePicoRpc(pkt[1:])

	case cmd == TetherSigInt:
		ts.bus.EnqueueRawConsoleKey(0x03)

	default:
		// Note: tether InkeyRoutine sends raw arrow/page keys 128..133 directly via WriteBytes(ch)!
		if len(pkt) == 1 && cmd >= 128 && cmd <= 133 {
			ts.bus.EnqueueRawConsoleKey(cmd)
		}
	}
}

// Minimal PCB decoder/encoder for T_PICO_RPC ("ping" and "get-ram") so tether connects cleanly.
func pcbGetVarInt(buf []byte, off *int) uint64 {
	var val uint64
	shift := 0
	for *off < len(buf) {
		b := buf[*off]
		*off++
		val |= uint64(b&0x7F) << shift
		if (b & 0x80) == 0 {
			break
		}
		shift += 7
	}
	return val
}

func pcbPutVarInt(buf *bytes.Buffer, val uint64) {
	for val >= 0x80 {
		buf.WriteByte(byte(val&0x7F) | 0x80)
		val >>= 7
	}
	buf.WriteByte(byte(val & 0x7F))
}

func pcbPutInt(buf *bytes.Buffer, field byte, val uint64) {
	buf.WriteByte((field << 3) | 1)
	pcbPutVarInt(buf, val)
}

func pcbPutBytes(buf *bytes.Buffer, field byte, data []byte) {
	buf.WriteByte((field << 3) | 2)
	pcbPutVarInt(buf, uint64(len(data)))
	buf.Write(data)
}

func (ts *TetherSession) handlePicoRpc(payload []byte) {
	var method string
	var serial, flags, length, offset int
	pos := 0
	for pos < len(payload) {
		tag := payload[pos]
		pos++
		if tag == 0 {
			break
		}
		field := tag >> 3
		kind := tag & 7
		if kind == 1 {
			v := int(pcbGetVarInt(payload, &pos))
			switch field {
			case 2:
				serial = v
			case 6:
				flags = v
			case 7:
				length = v
			case 9:
				offset = v
			}
		} else if kind == 2 {
			ln := int(pcbGetVarInt(payload, &pos))
			if pos+ln > len(payload) {
				return
			}
			s := payload[pos : pos+ln]
			pos += ln
			if field == 1 {
				method = string(s)
			}
		} else {
			return
		}
	}

	var resp bytes.Buffer
	resp.WriteByte(TetherPicoRpc)
	switch method {
	case "ping":
		if serial != 0 {
			pcbPutInt(&resp, 2, uint64(serial))
		}
		pcbPutInt(&resp, 5, uint64(uint32(flags)+1))
	case "get-ram":
		if serial != 0 {
			pcbPutInt(&resp, 2, uint64(serial))
		}
		if offset >= 0 && length > 0 {
			ts.bus.mu.Lock()
			maxEnd := int(ts.bus.PhysRamMask) + 1
			if offset < maxEnd {
				end := offset + length
				if end > maxEnd {
					end = maxEnd
				}
				chunk := make([]byte, end-offset)
				copy(chunk, ts.bus.PhysRam[offset:end])
				pcbPutBytes(&resp, 4, chunk)
				pcbPutInt(&resp, 5, uint64(len(chunk)))
			}
			ts.bus.mu.Unlock()
		}
	case "get-label":
		if serial != 0 {
			pcbPutInt(&resp, 2, uint64(serial))
		}
		lbl := []byte("p=1,b=gep9,v=jamesbrown;")
		pcbPutBytes(&resp, 4, lbl)
	default:
		if serial != 0 {
			pcbPutInt(&resp, 2, uint64(serial))
		}
	}
	resp.WriteByte(0)
	_ = ts.SendPacket(resp.Bytes())
}

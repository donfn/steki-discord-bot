// Package ws implements a minimal, stdlib-only RFC 6455 WebSocket client and
// server with RFC 7692 permessage-deflate compression support.
package ws

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Message types defined in RFC 6455 Section 11.8.
const (
	TextMessage   = 1
	BinaryMessage = 2
	CloseMessage  = 8
	PingMessage   = 9
	PongMessage   = 10
)

const (
	opContinuation = 0

	bitFIN  = 0x80
	bitRSV1 = 0x40
	bitRSV2 = 0x20
	bitRSV3 = 0x10
	bitMask = 0x80

	maxControlPayload = 125
	defaultWriteWait  = 5 * time.Second
)

// Close status codes defined in RFC 6455 Section 7.4.1.
const (
	CloseNormalClosure           = 1000
	CloseGoingAway               = 1001
	CloseProtocolError           = 1002
	CloseUnsupportedData         = 1003
	CloseNoStatusReceived        = 1005
	CloseAbnormalClosure         = 1006
	CloseInvalidFramePayloadData = 1007
	ClosePolicyViolation         = 1008
	CloseMessageTooBig           = 1009
	CloseMandatoryExtension      = 1010
	CloseInternalServerErr       = 1011
	CloseServiceRestart          = 1012
	CloseTryAgainLater           = 1013
	CloseTLSHandshake            = 1015
)

var (
	// ErrReadLimit is returned when a peer sends a message larger than the
	// configured read limit.
	ErrReadLimit = errors.New("ws: read limit exceeded")
	// ErrBadHandshake is returned when the opening HTTP handshake fails.
	ErrBadHandshake = errors.New("ws: bad handshake")
	// ErrCloseSent is returned when writing after a close frame was sent.
	ErrCloseSent = errors.New("ws: close sent")
	// ErrInvalidControl is returned when WriteControl is called with a
	// non-control opcode or a payload larger than 125 bytes.
	ErrInvalidControl = errors.New("ws: invalid control frame")
	// ErrProtocol is returned when the peer violates RFC 6455 framing rules.
	ErrProtocol = errors.New("ws: protocol error")
)

// CloseError represents a close frame received from the peer.
type CloseError struct {
	Code int
	Text string
}

func (e *CloseError) Error() string {
	if e.Text != "" {
		return fmt.Sprintf("ws: close %d: %s", e.Code, e.Text)
	}
	return fmt.Sprintf("ws: close %d", e.Code)
}

// IsCloseError reports whether err is a *CloseError with one of the given codes.
func IsCloseError(err error, codes ...int) bool {
	var ce *CloseError
	if !errors.As(err, &ce) {
		return false
	}
	for _, code := range codes {
		if ce.Code == code {
			return true
		}
	}
	return false
}

// IsUnexpectedCloseError reports whether err is a *CloseError with a code not
// in expectedCodes.
func IsUnexpectedCloseError(err error, expectedCodes ...int) bool {
	var ce *CloseError
	if !errors.As(err, &ce) {
		return false
	}
	for _, code := range expectedCodes {
		if ce.Code == code {
			return false
		}
	}
	return true
}

// FormatCloseMessage formats a close status code and optional UTF-8 reason as a
// Close frame payload.
func FormatCloseMessage(closeCode int, text string) []byte {
	if closeCode == CloseNoStatusReceived {
		return []byte{}
	}
	buf := make([]byte, 2+len(text))
	binary.BigEndian.PutUint16(buf, uint16(closeCode))
	copy(buf[2:], text)
	return buf
}

// flateTail appends the RFC 7692 Section 7.2.2 sync-flush tail followed by a
// final empty stored block (BFINAL=1) so compress/flate returns io.EOF cleanly.
var flateTail = []byte{0x00, 0x00, 0xff, 0xff, 0x01, 0x00, 0x00, 0xff, 0xff}

var flateSyncMarker = []byte{0x00, 0x00, 0xff, 0xff}

var flateWriterPool = sync.Pool{
	New: func() any {
		fw, err := flate.NewWriter(io.Discard, flate.DefaultCompression)
		if err != nil {
			panic(err)
		}
		return fw
	},
}

// Conn represents a WebSocket connection.
//
// Connections support one concurrent reader (ReadMessage, ReadJSON) and
// concurrent writers (WriteMessage, WriteJSON, WriteControl, Close).
type Conn struct {
	netConn  net.Conn
	br       *bufio.Reader
	bw       *bufio.Writer
	isClient bool

	compressNegotiated bool
	writeCompress      atomic.Bool
	readLimit          atomic.Int64

	handlerMu   sync.RWMutex
	pongHandler func(appData string) error
	pingHandler func(appData string) error

	writeMu       sync.Mutex
	writeDeadline time.Time
	closeSent     bool

	closeOnce sync.Once
	closeErr  error
}

func newConn(netConn net.Conn, br *bufio.Reader, bw *bufio.Writer, isClient, compressNegotiated bool) *Conn {
	c := &Conn{
		netConn:            netConn,
		br:                 br,
		bw:                 bw,
		isClient:           isClient,
		compressNegotiated: compressNegotiated,
	}
	c.writeCompress.Store(compressNegotiated)
	return c
}

// Close closes the underlying network connection. It is safe to call
// concurrently and multiple times.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.netConn.Close()
	})
	return c.closeErr
}

// LocalAddr returns the local network address.
func (c *Conn) LocalAddr() net.Addr {
	return c.netConn.LocalAddr()
}

// RemoteAddr returns the remote network address.
func (c *Conn) RemoteAddr() net.Addr {
	return c.netConn.RemoteAddr()
}

// SetReadLimit sets the maximum size in bytes for a single message read from
// the peer (enforced on both wire payload and decompressed payload). A limit of
// 0 disables the limit.
func (c *Conn) SetReadLimit(limit int64) {
	c.readLimit.Store(limit)
}

// SetReadDeadline sets the read deadline on the underlying network connection.
func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.netConn.SetReadDeadline(t)
}

// SetWriteDeadline sets the write deadline on the underlying network connection.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.writeDeadline = t
	return c.netConn.SetWriteDeadline(t)
}

// SetPongHandler sets the handler for Pong control frames received from the
// peer.
func (c *Conn) SetPongHandler(h func(appData string) error) {
	c.handlerMu.Lock()
	c.pongHandler = h
	c.handlerMu.Unlock()
}

// SetPingHandler sets the handler for Ping control frames received from the
// peer. When nil, the connection replies with a Pong frame carrying the same
// payload.
func (c *Conn) SetPingHandler(h func(appData string) error) {
	c.handlerMu.Lock()
	c.pingHandler = h
	c.handlerMu.Unlock()
}

// EnableWriteCompression enables or disables permessage-deflate compression for
// outgoing data messages. It has no effect if permessage-deflate was not
// negotiated during the handshake.
func (c *Conn) EnableWriteCompression(enable bool) {
	c.writeCompress.Store(enable)
}

// ReadJSON reads the next message and decodes it as JSON into v.
func (c *Conn) ReadJSON(v any) error {
	_, data, err := c.ReadMessage()
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// WriteJSON marshals v as JSON and writes it as a TextMessage.
func (c *Conn) WriteJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteMessage(TextMessage, data)
}

// WriteMessage writes a single TextMessage or BinaryMessage frame.
func (c *Conn) WriteMessage(messageType int, data []byte) error {
	if messageType != TextMessage && messageType != BinaryMessage {
		return fmt.Errorf("%w: invalid data message type %d", ErrProtocol, messageType)
	}
	compressed := false
	payload := data
	if c.compressNegotiated && c.writeCompress.Load() && len(data) > 0 {
		var err error
		payload, err = deflateMessage(data)
		if err != nil {
			return err
		}
		compressed = true
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closeSent {
		return ErrCloseSent
	}
	return c.writeFrameLocked(true, compressed, byte(messageType), payload)
}

// WriteControl writes a control frame (CloseMessage, PingMessage, PongMessage)
// with the given write deadline. It is safe to call concurrently with
// WriteMessage, WriteJSON, and Close.
func (c *Conn) WriteControl(messageType int, data []byte, deadline time.Time) error {
	if messageType != CloseMessage && messageType != PingMessage && messageType != PongMessage {
		return ErrInvalidControl
	}
	if len(data) > maxControlPayload {
		return ErrInvalidControl
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closeSent {
		return ErrCloseSent
	}
	if err := c.netConn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	err := c.writeFrameLocked(true, false, byte(messageType), data)
	if messageType == CloseMessage && err == nil {
		c.closeSent = true
	}
	// Restore the caller's normal write deadline.
	_ = c.netConn.SetWriteDeadline(c.writeDeadline)
	return err
}

func (c *Conn) writeFrameLocked(fin, rsv1 bool, opcode byte, payload []byte) error {
	var hdr [14]byte
	var b0 byte = opcode & 0x0f
	if fin {
		b0 |= bitFIN
	}
	if rsv1 {
		b0 |= bitRSV1
	}
	hdr[0] = b0

	n := len(payload)
	var b1 byte
	if c.isClient {
		b1 = bitMask
	}
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = b1 | byte(n)
	case n <= 0xffff:
		hdr[1] = b1 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = b1 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	var maskKey [4]byte
	if c.isClient {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(hdr[hdrLen:hdrLen+4], maskKey[:])
		hdrLen += 4
	}

	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if c.isClient {
			masked := make([]byte, n)
			copy(masked, payload)
			maskBytes(maskKey, masked)
			if _, err := c.bw.Write(masked); err != nil {
				return err
			}
		} else {
			if _, err := c.bw.Write(payload); err != nil {
				return err
			}
		}
	}
	return c.bw.Flush()
}

// ReadMessage reads the next complete data message (TextMessage or
// BinaryMessage) from the peer, assembling fragmented frames and handling
// interleaved control frames (Ping, Pong, Close).
func (c *Conn) ReadMessage() (int, []byte, error) {
	var (
		msgType    int
		compressed bool
		buf        []byte
		inProgress bool
	)

	for {
		fin, rsv1, opcode, payload, err := c.readFrame(int64(len(buf)))
		if err != nil {
			return 0, nil, err
		}

		// Handle control frames (may appear between fragmented data frames).
		if opcode >= 8 {
			if err := c.handleControl(opcode, payload); err != nil {
				return 0, nil, err
			}
			continue
		}

		switch opcode {
		case TextMessage, BinaryMessage:
			if inProgress {
				c.failProtocol("unexpected data frame during fragmentation")
				return 0, nil, ErrProtocol
			}
			if rsv1 && !c.compressNegotiated {
				c.failProtocol("unexpected RSV1")
				return 0, nil, ErrProtocol
			}
			msgType = int(opcode)
			compressed = rsv1
			inProgress = true
			if fin {
				buf = payload
			} else {
				buf = append(buf[:0], payload...)
			}
		case opContinuation:
			if !inProgress {
				c.failProtocol("unexpected continuation frame")
				return 0, nil, ErrProtocol
			}
			if rsv1 {
				c.failProtocol("RSV1 set on continuation frame")
				return 0, nil, ErrProtocol
			}
			buf = append(buf, payload...)
		default:
			c.failProtocol("unknown opcode")
			return 0, nil, ErrProtocol
		}

		if !fin {
			continue
		}

		if compressed {
			decompressed, err := inflateMessage(buf, c.readLimit.Load())
			if err != nil {
				if errors.Is(err, ErrReadLimit) {
					_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseMessageTooBig, "message too big"), time.Now().Add(time.Second))
					return 0, nil, ErrReadLimit
				}
				c.failProtocol("invalid deflate payload")
				return 0, nil, err
			}
			buf = decompressed
		}

		if msgType == TextMessage && !utf8.Valid(buf) {
			_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseInvalidFramePayloadData, "invalid utf-8"), time.Now().Add(time.Second))
			return 0, nil, fmt.Errorf("%w: invalid UTF-8 in text message", ErrProtocol)
		}

		return msgType, buf, nil
	}
}

func (c *Conn) readFrame(accumulated int64) (fin, rsv1 bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return false, false, 0, nil, err
	}

	b0, b1 := hdr[0], hdr[1]
	fin = (b0 & bitFIN) != 0
	rsv1 = (b0 & bitRSV1) != 0
	rsv2 := (b0 & bitRSV2) != 0
	rsv3 := (b0 & bitRSV3) != 0
	opcode = b0 & 0x0f
	masked := (b1 & bitMask) != 0
	length := uint64(b1 & 0x7f)

	if rsv2 || rsv3 {
		c.failProtocol("reserved bits set")
		return false, false, 0, nil, ErrProtocol
	}
	if !c.isClient && !masked {
		c.failProtocol("unmasked client frame")
		return false, false, 0, nil, ErrProtocol
	}
	if c.isClient && masked {
		c.failProtocol("masked server frame")
		return false, false, 0, nil, ErrProtocol
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
		if length&(1<<63) != 0 {
			c.failProtocol("invalid 64-bit length")
			return false, false, 0, nil, ErrProtocol
		}
	}

	if opcode >= 8 {
		if !fin || rsv1 || length > maxControlPayload {
			c.failProtocol("invalid control frame")
			return false, false, 0, nil, ErrProtocol
		}
	} else {
		if limit := c.readLimit.Load(); limit > 0 {
			if length > uint64(limit) || accumulated+int64(length) > limit {
				_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseMessageTooBig, "message too big"), time.Now().Add(time.Second))
				return false, false, 0, nil, ErrReadLimit
			}
		}
	}

	var maskKey [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, false, 0, nil, err
		}
	}

	if length == 0 {
		return fin, rsv1, opcode, nil, nil
	}

	payload = make([]byte, length)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return false, false, 0, nil, err
	}
	if masked {
		maskBytes(maskKey, payload)
	}
	return fin, rsv1, opcode, payload, nil
}

func (c *Conn) handleControl(opcode byte, payload []byte) error {
	switch opcode {
	case CloseMessage:
		code := CloseNoStatusReceived
		text := ""
		if len(payload) == 1 {
			c.failProtocol("invalid close payload length")
			return ErrProtocol
		}
		if len(payload) >= 2 {
			code = int(binary.BigEndian.Uint16(payload[:2]))
			if !validWireCloseCode(code) {
				c.failProtocol("invalid close code")
				return ErrProtocol
			}
			text = string(payload[2:])
			if !utf8.ValidString(text) {
				c.failProtocol("invalid utf-8 in close reason")
				return ErrProtocol
			}
		}
		replyCode := code
		if replyCode == CloseNoStatusReceived {
			replyCode = CloseNormalClosure
		}
		_ = c.WriteControl(CloseMessage, FormatCloseMessage(replyCode, ""), time.Now().Add(time.Second))
		return &CloseError{Code: code, Text: text}

	case PingMessage:
		c.handlerMu.RLock()
		h := c.pingHandler
		c.handlerMu.RUnlock()
		if h != nil {
			return h(string(payload))
		}
		err := c.WriteControl(PongMessage, payload, time.Now().Add(defaultWriteWait))
		if errors.Is(err, ErrCloseSent) {
			return nil
		}
		return err

	case PongMessage:
		c.handlerMu.RLock()
		h := c.pongHandler
		c.handlerMu.RUnlock()
		if h != nil {
			return h(string(payload))
		}
		return nil

	default:
		c.failProtocol("unknown control opcode")
		return ErrProtocol
	}
}

func (c *Conn) failProtocol(reason string) {
	_ = c.WriteControl(CloseMessage, FormatCloseMessage(CloseProtocolError, reason), time.Now().Add(time.Second))
}

func validWireCloseCode(code int) bool {
	if code < 1000 || code >= 5000 {
		return false
	}
	switch code {
	case 1004, CloseNoStatusReceived, CloseAbnormalClosure, CloseTLSHandshake:
		return false
	}
	if code >= 1016 && code < 3000 {
		return false
	}
	return true
}

func maskBytes(key [4]byte, b []byte) {
	for i := range b {
		b[i] ^= key[i&3]
	}
}

func deflateMessage(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	fw := flateWriterPool.Get().(*flate.Writer)
	fw.Reset(&buf)
	_, err := fw.Write(data)
	if err == nil {
		err = fw.Flush()
	}
	flateWriterPool.Put(fw)
	if err != nil {
		return nil, err
	}
	out := buf.Bytes()
	out = bytes.TrimSuffix(out, flateSyncMarker)
	return out, nil
}

func inflateMessage(compressed []byte, limit int64) ([]byte, error) {
	r := io.MultiReader(bytes.NewReader(compressed), bytes.NewReader(flateTail))
	fr := flate.NewReader(r)
	defer fr.Close()

	if limit > 0 {
		lr := io.LimitReader(fr, limit+1)
		out, err := io.ReadAll(lr)
		if err != nil {
			return nil, err
		}
		if int64(len(out)) > limit {
			return nil, ErrReadLimit
		}
		return out, nil
	}
	return io.ReadAll(fr)
}

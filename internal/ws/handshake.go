package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultBufferSize = 4096
	deflateOffer      = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
)

// Upgrader specifies parameters for upgrading an HTTP connection to a
// WebSocket connection.
type Upgrader struct {
	ReadBufferSize    int
	WriteBufferSize   int
	EnableCompression bool
	// CheckOrigin returns true if the request Origin header is acceptable.
	// If nil, a safe default is used: allow when Origin is absent or its host
	// matches r.Host (case-insensitively).
	CheckOrigin func(r *http.Request) bool
}

// Upgrade upgrades the HTTP server connection to the WebSocket protocol per
// RFC 6455. If Upgrade returns an error, it has already written an HTTP error
// response to w.
func (u *Upgrader) Upgrade(w http.ResponseWriter, r *http.Request, responseHeader http.Header) (*Conn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, fmt.Errorf("%w: method %q is not GET", ErrBadHandshake, r.Method)
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") {
		http.Error(w, "missing Connection: upgrade", http.StatusBadRequest)
		return nil, fmt.Errorf("%w: missing Connection: upgrade", ErrBadHandshake)
	}
	if !headerContainsToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "missing Upgrade: websocket", http.StatusBadRequest)
		return nil, fmt.Errorf("%w: missing Upgrade: websocket", ErrBadHandshake)
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported Sec-WebSocket-Version", http.StatusUpgradeRequired)
		return nil, fmt.Errorf("%w: unsupported Sec-WebSocket-Version %q", ErrBadHandshake, r.Header.Get("Sec-WebSocket-Version"))
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if rawKey, err := base64.StdEncoding.DecodeString(key); err != nil || len(rawKey) != 16 {
		http.Error(w, "invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, fmt.Errorf("%w: invalid Sec-WebSocket-Key", ErrBadHandshake)
	}

	checkOrigin := u.CheckOrigin
	if checkOrigin == nil {
		checkOrigin = checkSameOrigin
	}
	if !checkOrigin(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, fmt.Errorf("%w: origin not allowed", ErrBadHandshake)
	}

	compress := u.EnableCompression && clientOffersDeflate(r.Header)

	netConn, brw, err := hijackConn(w)
	if err != nil {
		http.Error(w, "hijack failed", http.StatusInternalServerError)
		return nil, fmt.Errorf("%w: hijack: %v", ErrBadHandshake, err)
	}

	// Clear any HTTP server read/write deadlines before taking over the socket.
	_ = netConn.SetDeadline(time.Time{})

	var resp bytes.Buffer
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(computeAcceptKey(key))
	resp.WriteString("\r\n")
	if compress {
		resp.WriteString("Sec-WebSocket-Extensions: ")
		resp.WriteString(deflateOffer)
		resp.WriteString("\r\n")
	}
	for k, vals := range responseHeader {
		switch strings.ToLower(k) {
		case "upgrade", "connection", "sec-websocket-accept", "sec-websocket-extensions":
			continue
		}
		for _, v := range vals {
			resp.WriteString(k)
			resp.WriteString(": ")
			resp.WriteString(v)
			resp.WriteString("\r\n")
		}
	}
	resp.WriteString("\r\n")

	if _, err := netConn.Write(resp.Bytes()); err != nil {
		_ = netConn.Close()
		return nil, err
	}

	readSize := u.ReadBufferSize
	if readSize <= 0 {
		readSize = defaultBufferSize
	}
	writeSize := u.WriteBufferSize
	if writeSize <= 0 {
		writeSize = defaultBufferSize
	}

	// Preserve any bytes already buffered by the HTTP server's reader.
	var br *bufio.Reader
	if brw != nil && brw.Reader != nil {
		br = bufio.NewReaderSize(brw.Reader, readSize)
	} else {
		br = bufio.NewReaderSize(netConn, readSize)
	}
	bw := bufio.NewWriterSize(netConn, writeSize)

	return newConn(netConn, br, bw, false, compress), nil
}

func hijackConn(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return http.NewResponseController(w).Hijack()
}

// Dialer contains options for connecting to a WebSocket server.
type Dialer struct {
	TLSConfig         *tls.Config
	EnableCompression bool
	ReadBufferSize    int
	WriteBufferSize   int
}

// DefaultDialer is used by the package-level Dial function.
var DefaultDialer = &Dialer{
	EnableCompression: true,
}

// Dial connects to the WebSocket server at rawURL (ws:// or wss://) using
// DefaultDialer.
func Dial(ctx context.Context, rawURL string, headers http.Header) (*Conn, *http.Response, error) {
	return DefaultDialer.DialContext(ctx, rawURL, headers)
}

// DialContext connects to the WebSocket server at rawURL (ws:// or wss://) and
// completes the RFC 6455 opening handshake.
func (d *Dialer) DialContext(ctx context.Context, rawURL string, headers http.Header) (*Conn, *http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}

	var defaultPort string
	var useTLS bool
	switch strings.ToLower(u.Scheme) {
	case "ws":
		defaultPort = "80"
	case "wss":
		defaultPort = "443"
		useTLS = true
	default:
		return nil, nil, fmt.Errorf("%w: unsupported scheme %q", ErrBadHandshake, u.Scheme)
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	addr := net.JoinHostPort(host, port)

	var netConn net.Conn
	if useTLS {
		var tlsCfg *tls.Config
		if d.TLSConfig != nil {
			tlsCfg = d.TLSConfig.Clone()
		} else {
			tlsCfg = &tls.Config{}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
		netConn, err = (&tls.Dialer{Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		netConn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, nil, err
	}

	// Abort the handshake if ctx is cancelled or expires.
	handshakeDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = netConn.SetDeadline(time.Now())
		case <-handshakeDone:
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = netConn.SetDeadline(deadline)
	}

	cleanupHandshake := func(success bool) {
		close(handshakeDone)
		<-watchDone
		if success {
			_ = netConn.SetDeadline(time.Time{})
		} else {
			_ = netConn.Close()
		}
	}

	var rawKey [16]byte
	if _, err := rand.Read(rawKey[:]); err != nil {
		cleanupHandshake(false)
		return nil, nil, err
	}
	key := base64.StdEncoding.EncodeToString(rawKey[:])

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}

	var reqBuf bytes.Buffer
	reqBuf.WriteString("GET ")
	reqBuf.WriteString(reqURI)
	reqBuf.WriteString(" HTTP/1.1\r\n")

	hostHeader := u.Host
	if headers != nil && headers.Get("Host") != "" {
		hostHeader = headers.Get("Host")
	}
	reqBuf.WriteString("Host: ")
	reqBuf.WriteString(hostHeader)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: ")
	reqBuf.WriteString(key)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")

	offeredDeflate := false
	hasCustomExt := headers != nil && headers.Get("Sec-WebSocket-Extensions") != ""
	if d.EnableCompression && !hasCustomExt {
		reqBuf.WriteString("Sec-WebSocket-Extensions: ")
		reqBuf.WriteString(deflateOffer)
		reqBuf.WriteString("\r\n")
		offeredDeflate = true
	}

	for k, vals := range headers {
		switch strings.ToLower(k) {
		case "host", "upgrade", "connection", "sec-websocket-key", "sec-websocket-version":
			continue
		case "sec-websocket-extensions":
			if serverAcceptsDeflate(http.Header{"Sec-WebSocket-Extensions": vals}) {
				offeredDeflate = true
			}
		}
		for _, v := range vals {
			reqBuf.WriteString(k)
			reqBuf.WriteString(": ")
			reqBuf.WriteString(v)
			reqBuf.WriteString("\r\n")
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := netConn.Write(reqBuf.Bytes()); err != nil {
		cleanupHandshake(false)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}

	readSize := d.ReadBufferSize
	if readSize <= 0 {
		readSize = defaultBufferSize
	}
	writeSize := d.WriteBufferSize
	if writeSize <= 0 {
		writeSize = defaultBufferSize
	}

	br := bufio.NewReaderSize(netConn, readSize)
	dummyReq := &http.Request{Method: http.MethodGet}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		cleanupHandshake(false)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!headerContainsToken(resp.Header, "Upgrade", "websocket") ||
		!headerContainsToken(resp.Header, "Connection", "upgrade") ||
		resp.Header.Get("Sec-WebSocket-Accept") != computeAcceptKey(key) {
		// Snapshot a bounded portion of the body and close the socket so callers
		// can inspect resp.StatusCode/Body without leaking netConn.
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		cleanupHandshake(false)
		return nil, resp, fmt.Errorf("%w: status %d", ErrBadHandshake, resp.StatusCode)
	}

	compress := offeredDeflate && serverAcceptsDeflate(resp.Header)
	cleanupHandshake(true)

	bw := bufio.NewWriterSize(netConn, writeSize)
	return newConn(netConn, br, bw, true, compress), resp, nil
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func checkSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, val := range h.Values(name) {
		for part := range strings.SplitSeq(val, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// clientOffersDeflate reports whether the client's Sec-WebSocket-Extensions
// header contains an acceptable permessage-deflate offer per RFC 7692.
func clientOffersDeflate(h http.Header) bool {
	for _, val := range h.Values("Sec-WebSocket-Extensions") {
		for ext := range strings.SplitSeq(val, ",") {
			params := strings.Split(ext, ";")
			if !strings.EqualFold(strings.TrimSpace(params[0]), "permessage-deflate") {
				continue
			}
			ok := true
			for _, raw := range params[1:] {
				p := strings.TrimSpace(raw)
				if p == "" {
					continue
				}
				k, v, hasVal := strings.Cut(p, "=")
				k = strings.ToLower(strings.TrimSpace(k))
				v = strings.Trim(strings.TrimSpace(v), `"`)
				switch k {
				case "server_no_context_takeover", "client_no_context_takeover":
					if hasVal {
						ok = false
					}
				case "client_max_window_bits":
					if hasVal {
						bits, err := strconv.Atoi(v)
						if err != nil || bits < 8 || bits > 15 {
							ok = false
						}
					}
				case "server_max_window_bits":
					// Go's compress/flate always uses a 15-bit window; only
					// accept if the client allows 15 bits.
					if !hasVal {
						ok = false
					} else {
						bits, err := strconv.Atoi(v)
						if err != nil || bits != 15 {
							ok = false
						}
					}
				default:
					ok = false
				}
				if !ok {
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func serverAcceptsDeflate(h http.Header) bool {
	for _, val := range h.Values("Sec-WebSocket-Extensions") {
		for ext := range strings.SplitSeq(val, ",") {
			name, _, _ := strings.Cut(ext, ";")
			if strings.EqualFold(strings.TrimSpace(name), "permessage-deflate") {
				return true
			}
		}
	}
	return false
}

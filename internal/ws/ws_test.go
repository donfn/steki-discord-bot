package ws

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func wsURL(httpURL string) string {
	if strings.HasPrefix(httpURL, "https://") {
		return "wss://" + strings.TrimPrefix(httpURL, "https://")
	}
	return "ws://" + strings.TrimPrefix(httpURL, "http://")
}

func TestComputeAcceptKeyRFC6455Vector(t *testing.T) {
	// RFC 6455 Section 1.3 example.
	got := computeAcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	want := "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if got != want {
		t.Fatalf("computeAcceptKey = %q, want %q", got, want)
	}
}

func TestHandshakeAndEcho(t *testing.T) {
	up := Upgrader{EnableCompression: false}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, http.Header{"X-Test": {"ok"}})
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	dialer := &Dialer{EnableCompression: false}
	conn, resp, err := dialer.DialContext(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if resp.Header.Get("X-Test") != "ok" {
		t.Errorf("X-Test header = %q, want ok", resp.Header.Get("X-Test"))
	}

	// Test payload sizes across all RFC 6455 length encodings: 0, <=125, 16-bit, 64-bit.
	cases := []struct {
		name string
		mt   int
		data []byte
	}{
		{"empty_text", TextMessage, []byte{}},
		{"small_text", TextMessage, []byte("hello world — γειά σου")},
		{"medium_binary", BinaryMessage, bytes.Repeat([]byte{0xab, 0xcd}, 1000)},
		{"large_binary", BinaryMessage, bytes.Repeat([]byte("0123456789abcdef"), 5000)}, // 80KB (> 65535)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]byte(nil), tc.data...)
			if err := conn.WriteMessage(tc.mt, tc.data); err != nil {
				t.Fatalf("WriteMessage: %v", err)
			}
			// Verify WriteMessage did not mutate the caller's slice during masking.
			if !bytes.Equal(tc.data, orig) {
				t.Fatal("WriteMessage mutated caller's payload slice")
			}
			mt, got, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage: %v", err)
			}
			if mt != tc.mt {
				t.Fatalf("message type = %d, want %d", mt, tc.mt)
			}
			if !bytes.Equal(got, orig) {
				t.Fatalf("payload mismatch: len %d vs %d", len(got), len(orig))
			}
		})
	}
}

func TestHandshakeWSS(t *testing.T) {
	up := Upgrader{EnableCompression: true}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var v map[string]string
		if err := conn.ReadJSON(&v); err != nil {
			return
		}
		_ = conn.WriteJSON(v)
	}))
	defer srv.Close()

	dialer := &Dialer{
		TLSConfig:         srv.Client().Transport.(*http.Transport).TLSClientConfig,
		EnableCompression: true,
	}
	conn, _, err := dialer.DialContext(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("wss DialContext: %v", err)
	}
	defer conn.Close()

	want := map[string]string{"hello": "tls"}
	if err := conn.WriteJSON(want); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var got map[string]string
	if err := conn.ReadJSON(&got); err != nil {
		t.Fatalf("ReadJSON: %v", err)
	}
	if got["hello"] != "tls" {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestHandshakeValidationAndOriginCheck(t *testing.T) {
	up := Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
	}))
	defer srv.Close()

	// Cross-origin rejected with 403 Forbidden.
	_, resp, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {"https://evil.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin: err=%v resp=%v, want 403", err, resp)
	}

	// Empty Origin allowed (non-browser client).
	conn, resp, err := Dial(context.Background(), wsURL(srv.URL), nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("empty origin: err=%v resp=%v", err, resp)
	}
	conn.Close()

	// Non-GET rejected with 405.
	res, err := http.Post(srv.URL, "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", res.StatusCode)
	}

	// Missing Upgrade/Connection rejected with 400.
	res, err = http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("plain GET status = %d, want 400", res.StatusCode)
	}

	// Unsupported Sec-WebSocket-Version rejected with 426.
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "8")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("bad version status = %d, want 426", res.StatusCode)
	}

	// Bad Sec-WebSocket-Key rejected with 400.
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "not-16-bytes")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("bad key status = %d, want 400", res.StatusCode)
	}
}

type unwrappedRW struct {
	http.ResponseWriter
}

func (u unwrappedRW) Unwrap() http.ResponseWriter {
	return u.ResponseWriter
}

func TestUpgradeThroughResponseWriterWrapper(t *testing.T) {
	up := Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(unwrappedRW{w}, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		mt, data, err := conn.ReadMessage()
		if err == nil {
			_ = conn.WriteMessage(mt, data)
		}
	}))
	defer srv.Close()

	conn, _, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(TextMessage, []byte("wrapped")); err != nil {
		t.Fatal(err)
	}
	_, got, err := conn.ReadMessage()
	if err != nil || string(got) != "wrapped" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestPermessageDeflate(t *testing.T) {
	up := Upgrader{EnableCompression: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if !conn.compressNegotiated {
			t.Error("server did not negotiate permessage-deflate")
		}
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	conn, resp, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	ext := resp.Header.Get("Sec-WebSocket-Extensions")
	if !strings.Contains(ext, "permessage-deflate") ||
		!strings.Contains(ext, "server_no_context_takeover") ||
		!strings.Contains(ext, "client_no_context_takeover") {
		t.Fatalf("unexpected Sec-WebSocket-Extensions: %q", ext)
	}
	if !conn.compressNegotiated {
		t.Fatal("client did not negotiate permessage-deflate")
	}

	// Highly compressible JSON payload.
	big := []byte(`{"op":"save","items":[` + strings.Repeat(`{"f":"11","k":"ink","d":{"p":[1,2,3,4,5]}},`, 500) + `{}]}`)
	if err := conn.WriteMessage(TextMessage, big); err != nil {
		t.Fatal(err)
	}
	mt, got, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if mt != TextMessage || !bytes.Equal(got, big) {
		t.Fatalf("deflate round-trip mismatch: mt=%d len=%d want=%d", mt, len(got), len(big))
	}

	// Toggle write compression off and send another message.
	conn.EnableWriteCompression(false)
	if err := conn.WriteMessage(TextMessage, []byte("uncompressed")); err != nil {
		t.Fatal(err)
	}
	_, got, err = conn.ReadMessage()
	if err != nil || string(got) != "uncompressed" {
		t.Fatalf("uncompressed round-trip: %q, %v", got, err)
	}
}

func TestMaskingEnforcement(t *testing.T) {
	// 1. Verify client frames are masked on the wire.
	t.Run("client_masks_wire_frames", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		client := newConn(c1, bufio.NewReader(c1), bufio.NewWriter(c1), true, false)
		errCh := make(chan error, 1)
		go func() {
			errCh <- client.WriteMessage(TextMessage, []byte("secret"))
		}()

		var hdr [2]byte
		if _, err := io.ReadFull(c2, hdr[:]); err != nil {
			t.Fatal(err)
		}
		if hdr[1]&bitMask == 0 {
			t.Fatal("client frame missing MASK bit")
		}
		var mask [4]byte
		if _, err := io.ReadFull(c2, mask[:]); err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, hdr[1]&0x7f)
		if _, err := io.ReadFull(c2, payload); err != nil {
			t.Fatal(err)
		}
		maskBytes(mask, payload)
		if string(payload) != "secret" {
			t.Fatalf("unmasked = %q, want secret", payload)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	})

	// 2. Server rejects unmasked client frame with protocol error.
	t.Run("server_rejects_unmasked", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		server := newConn(c2, bufio.NewReader(c2), bufio.NewWriter(c2), false, false)
		go func() {
			// Write unmasked text frame "hi".
			_, _ = c1.Write([]byte{bitFIN | TextMessage, 2, 'h', 'i'})
			// Drain server's close frame so WriteControl doesn't block on net.Pipe.
			_, _ = io.Copy(io.Discard, c1)
		}()

		_, _, err := server.ReadMessage()
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})

	// 3. Client rejects masked server frame with protocol error.
	t.Run("client_rejects_masked", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		client := newConn(c2, bufio.NewReader(c2), bufio.NewWriter(c2), true, false)
		go func() {
			// Write masked frame from server.
			_, _ = c1.Write([]byte{bitFIN | TextMessage, bitMask | 2, 1, 2, 3, 4, 'h' ^ 1, 'i' ^ 2})
			_, _ = io.Copy(io.Discard, c1)
		}()

		_, _, err := client.ReadMessage()
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})
}

func TestFragmentationAndInterleavedControl(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	server := newConn(c2, bufio.NewReader(c2), bufio.NewWriter(c2), false, false)

	pongCh := make(chan []byte, 1)
	go func() {
		// Helper to send a masked client frame.
		sendRaw := func(b0 byte, data []byte) {
			mask := [4]byte{0x12, 0x34, 0x56, 0x78}
			frame := make([]byte, 2+4+len(data))
			frame[0] = b0
			frame[1] = bitMask | byte(len(data))
			copy(frame[2:6], mask[:])
			copy(frame[6:], data)
			maskBytes(mask, frame[6:])
			_, _ = c1.Write(frame)
		}

		// Fragment 1: FIN=0, TextMessage
		sendRaw(TextMessage, []byte("hello "))
		// Interleaved Ping control frame (FIN=1)
		sendRaw(bitFIN|PingMessage, []byte("ping-mid"))
		// Read the server's Pong response before sending fragment 2.
		var hdr [2]byte
		if _, err := io.ReadFull(c1, hdr[:]); err == nil && (hdr[0]&0x0f) == PongMessage {
			p := make([]byte, hdr[1]&0x7f)
			_, _ = io.ReadFull(c1, p)
			pongCh <- p
		}
		// Fragment 2: FIN=1, Continuation
		sendRaw(bitFIN|opContinuation, []byte("world"))
	}()

	mt, data, err := server.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if mt != TextMessage || string(data) != "hello world" {
		t.Fatalf("got (%d, %q), want (TextMessage, \"hello world\")", mt, data)
	}
	select {
	case pong := <-pongCh:
		if string(pong) != "ping-mid" {
			t.Fatalf("pong = %q, want ping-mid", pong)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive interleaved pong")
	}
}

func TestPingPongHandler(t *testing.T) {
	up := Upgrader{}
	pongReceived := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetPongHandler(func(appData string) error {
			pongReceived <- appData
			return nil
		})
		if err := conn.WriteControl(PingMessage, []byte("keepalive"), time.Now().Add(2*time.Second)); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer srv.Close()

	conn, _, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Client ReadMessage will automatically answer the server's Ping with Pong.
	go func() {
		_, _, _ = conn.ReadMessage()
	}()

	select {
	case got := <-pongReceived:
		if got != "keepalive" {
			t.Fatalf("pong payload = %q, want keepalive", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pong")
	}
}

func TestCloseCodesAndErrCloseSent(t *testing.T) {
	up := Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteControl(CloseMessage, FormatCloseMessage(4001, "expired"), time.Now().Add(2*time.Second))
		// Subsequent writes must return ErrCloseSent.
		if err := conn.WriteMessage(TextMessage, []byte("after close")); !errors.Is(err, ErrCloseSent) {
			t.Errorf("write after close = %v, want ErrCloseSent", err)
		}
	}))
	defer srv.Close()

	conn, _, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, _, err = conn.ReadMessage()
	var ce *CloseError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CloseError", err)
	}
	if ce.Code != 4001 || ce.Text != "expired" {
		t.Fatalf("close = (%d, %q), want (4001, \"expired\")", ce.Code, ce.Text)
	}
	if !IsCloseError(err, 4001) {
		t.Error("IsCloseError(4001) = false")
	}
	if IsUnexpectedCloseError(err, 4001) {
		t.Error("IsUnexpectedCloseError(4001) = true")
	}
	if !IsUnexpectedCloseError(err, CloseNormalClosure) {
		t.Error("IsUnexpectedCloseError(1000) = false")
	}
}

func TestReadLimitEnforcement(t *testing.T) {
	t.Run("uncompressed_limit", func(t *testing.T) {
		up := Upgrader{EnableCompression: false}
		srvErr := make(chan error, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetReadLimit(64)
			_, _, err = conn.ReadMessage()
			srvErr <- err
		}))
		defer srv.Close()

		dialer := &Dialer{EnableCompression: false}
		conn, _, err := dialer.DialContext(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		if err := conn.WriteMessage(BinaryMessage, bytes.Repeat([]byte{'a'}, 100)); err != nil {
			t.Fatal(err)
		}
		if err := <-srvErr; !errors.Is(err, ErrReadLimit) {
			t.Fatalf("server err = %v, want ErrReadLimit", err)
		}
		// Client should receive CloseMessageTooBig (1009).
		_, _, err = conn.ReadMessage()
		if !IsCloseError(err, CloseMessageTooBig) {
			t.Fatalf("client err = %v, want CloseMessageTooBig", err)
		}
	})

	t.Run("decompression_bomb_limit", func(t *testing.T) {
		up := Upgrader{EnableCompression: true}
		srvErr := make(chan error, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetReadLimit(1024)
			_, _, err = conn.ReadMessage()
			srvErr <- err
		}))
		defer srv.Close()

		conn, _, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 100KB of zeros compresses to < 200 bytes on the wire, but exceeds 1024 bytes decompressed.
		if err := conn.WriteMessage(TextMessage, bytes.Repeat([]byte{'A'}, 100<<10)); err != nil {
			t.Fatal(err)
		}
		if err := <-srvErr; !errors.Is(err, ErrReadLimit) {
			t.Fatalf("server err = %v, want ErrReadLimit", err)
		}
	})
}

func TestConcurrentWritesAndClose(t *testing.T) {
	up := Upgrader{EnableCompression: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	conn, _, err := Dial(context.Background(), wsURL(srv.URL), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 20 {
				_ = conn.WriteJSON(map[string]int{"id": id})
				_ = conn.WriteControl(PingMessage, []byte("p"), time.Now().Add(time.Second))
			}
		}(i)
	}
	time.Sleep(10 * time.Millisecond)
	_ = conn.WriteControl(CloseMessage, FormatCloseMessage(CloseNormalClosure, "bye"), time.Now().Add(time.Second))
	wg.Wait()
}

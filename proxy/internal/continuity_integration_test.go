package internal

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Returning to Read means the real pump has finished appending and broadcasting
// the preceding chunk. Each test controls the next chunk through net.Pipe.
type observedUpstream struct {
	net.Conn
	reading chan struct{}
}

func (u *observedUpstream) Read(p []byte) (int, error) {
	u.reading <- struct{}{}
	return u.Conn.Read(p)
}

type continuityFixture struct {
	t        *testing.T
	relay    *Relay
	upstream net.Conn
	reading  chan struct{}
	peer     net.Conn
}

func awaitContinuitySignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for relay barrier")
	}
}

func newContinuityFixture(t *testing.T) *continuityFixture {
	t.Helper()
	server, upstream := net.Pipe()
	reading := make(chan struct{}, 1)
	relay, err := NewRelay(&observedUpstream{server, reading})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.RunUpstreamPump()
	}()
	t.Cleanup(func() {
		upstream.Close()
		awaitContinuitySignal(t, done)
		server.Close()
	})
	awaitContinuitySignal(t, reading)
	return &continuityFixture{t: t, relay: relay, upstream: upstream, reading: reading}
}

func (f *continuityFixture) publish(s string) {
	f.t.Helper()
	f.upstream.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(f.upstream, s); err != nil {
		f.t.Fatal(err)
	}
	awaitContinuitySignal(f.t, f.reading)
}

func (f *continuityFixture) connect() {
	f.t.Helper()
	f.openSocket()
	op, msg := f.frame()
	if op != opText || string(msg) != "WELCOME "+f.relay.SessionID() {
		f.t.Fatalf("unexpected welcome: %q", msg)
	}
}

func (f *continuityFixture) openSocket() <-chan struct{} {
	f.t.Helper()
	server, peer := net.Pipe()
	f.peer = peer
	peer.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.relay.HandleWS(&wsConn{conn: server, r: bufio.NewReader(server)})
	}()
	f.t.Cleanup(func() {
		peer.Close()
		awaitContinuitySignal(f.t, done)
	})
	return done
}

// These fixtures use only short, single-frame messages. A zero mask key
// keeps client frames masked on the wire without changing their payload.
func (f *continuityFixture) command(s string) {
	f.t.Helper()
	if len(s) > 125 {
		f.t.Fatal("fixture command exceeds short-frame limit")
	}
	frame := append([]byte{0x81, 0x80 | byte(len(s)), 0, 0, 0, 0}, s...)
	if _, err := f.peer.Write(frame); err != nil {
		f.t.Fatal(err)
	}
}

func (f *continuityFixture) frame() (byte, []byte) {
	f.t.Helper()
	op, size := f.frameHeader()
	return op, f.readBytes(size)
}

func (f *continuityFixture) frameHeader() (byte, int) {
	f.t.Helper()
	var header [2]byte
	if _, err := io.ReadFull(f.peer, header[:]); err != nil {
		f.t.Fatal(err)
	}
	if header[0]&0x80 == 0 || header[1] > 125 {
		f.t.Fatalf("unexpected fixture frame header %x", header)
	}
	return header[0] & 15, int(header[1])
}

func (f *continuityFixture) readBytes(size int) []byte {
	f.t.Helper()
	payload := make([]byte, size)
	if _, err := io.ReadFull(f.peer, payload); err != nil {
		f.t.Fatal(err)
	}
	return payload
}

func (f *continuityFixture) assertTranscript(want string) {
	f.t.Helper()
	// PONG goes through the same FIFO after command processing. Seeing it
	// proves all prior output has been observed without waiting for silence.
	f.command("PING")
	var transcript []byte
	for {
		op, data := f.frame()
		if op == opText && string(data) == "PONG" {
			break
		}
		prefix := []byte("DATA ")
		if op != opBinary || !bytes.HasPrefix(data, prefix) {
			f.t.Fatalf("unexpected frame %d %q", op, data)
		}
		transcript = append(transcript, data[len(prefix):]...)
	}
	if string(transcript) != want {
		f.t.Fatalf("upstream transcript: got %q, want %q", transcript, want)
	}
}

func (f *continuityFixture) expectReady(offset string) {
	f.t.Helper()
	op, msg := f.frame()
	if op != opText || string(msg) != "READY "+offset {
		f.t.Fatalf("expected READY %s, got opcode %d payload %q", offset, op, msg)
	}
}

func TestContinuityResumeExactlyOnce(t *testing.T) {
	f := newContinuityFixture(t)
	f.publish("A\nx\nx\n")
	f.connect()
	f.command("RESUME " + f.relay.SessionID() + " 2")
	f.expectReady("2")
	f.assertTranscript("x\nx\n")
	// A second attachment decision must close without queuing more history.
	f.command("RESUME " + f.relay.SessionID() + " 2")
	op, msg := f.frame()
	if op != opClose || len(msg) < 2 || binary.BigEndian.Uint16(msg) != 1008 || string(msg[2:]) != "already_attached" {
		t.Fatalf("expected terminal already_attached close, got opcode %d payload %q", op, msg)
	}
}

func TestContinuityReplayBeforeLive(t *testing.T) {
	f := newContinuityFixture(t)
	f.publish("history\n")
	f.connect()
	f.publish("before\n")
	f.command("HELLO " + f.relay.SessionID())
	f.expectReady("0")
	f.assertTranscript("history\nbefore\n")
}

func TestContinuityLiveDuringReplay(t *testing.T) {
	f := newContinuityFixture(t)
	f.publish("abcd")
	f.connect()
	f.command("RESUME " + f.relay.SessionID() + " 1")
	f.expectReady("1")

	// Reading the first historical DATA header proves replay has started.
	// net.Pipe is unbuffered: its payload cannot finish delivery until read.
	op, size := f.frameHeader()
	if op != opBinary || size <= len("DATA ") {
		t.Fatalf("expected nonempty historical DATA, got opcode %d length %d", op, size)
	}
	f.publish("ef")
	first := f.readBytes(size)
	if !bytes.HasPrefix(first, []byte("DATA ")) {
		t.Fatalf("invalid DATA prefix: %q", first)
	}
	// Accept arbitrary historical frame splits. Bytes published during the
	// blocked write must appear once, after all remaining historical bytes.
	history := string(first[len("DATA "):])
	if !strings.HasPrefix("bcd", history) {
		t.Fatalf("unexpected initial historical bytes %q", history)
	}
	f.publish("g")
	f.assertTranscript("bcd"[len(history):] + "efg")
}

func TestContinuityAttachmentWindow(t *testing.T) {
	for _, tc := range []struct {
		name, history, command, ready, replay, rejection string
	}{
		{"empty", "", "HELLO SESSION", "0", "", ""},
		{"empty_resume", "", "RESUME SESSION 0", "0", "", ""},
		{"fresh_wrapped", "abcdef", "HELLO SESSION", "2", "cdef", ""},
		{"floor", "abcdef", "RESUME SESSION 2", "2", "cdef", ""},
		{"tip", "abcdef", "RESUME SESSION 6", "6", "", ""},
		{"expired", "abcdef", "RESUME SESSION 1", "", "", "history_expired"},
		{"future", "abcdef", "RESUME SESSION 7", "", "", "ahead_of_tip"},
		{"negative", "", "RESUME SESSION -1", "", "", "invalid_offset"},
		{"overflow", "", "RESUME SESSION 18446744073709551616", "", "", "invalid_offset"},
		{"missing_cursor", "", "RESUME SESSION", "", "", "invalid_command"},
		{"wrong_session", "", "RESUME old 0", "", "", "session_changed"},
		{"wrong_hello", "", "HELLO old", "", "", "session_changed"},
		{"premature_send", "", "SEND look", "", "", "invalid_command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newContinuityFixture(t)
			f.relay.mu.Lock()
			f.relay.buffer = newRingBuffer(4)
			f.relay.mu.Unlock()
			if tc.history != "" {
				f.publish(tc.history)
			}
			f.connect()
			f.command(strings.ReplaceAll(tc.command, "SESSION", f.relay.SessionID()))
			if tc.rejection != "" {
				op, msg := f.frame()
				if op != opClose || len(msg) < 2 || binary.BigEndian.Uint16(msg) != 1008 || string(msg[2:]) != tc.rejection {
					t.Fatalf("expected close 1008 %q, got opcode %d payload %q", tc.rejection, op, msg)
				}
				return
			}
			f.expectReady(tc.ready)
			f.publish("g")
			f.assertTranscript(tc.replay + "g")
		})
	}
}

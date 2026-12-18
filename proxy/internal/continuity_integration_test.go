package internal

import (
	"bufio"
	"bytes"
	"io"
	"net"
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
	op, msg := f.frame()
	if op != opText || string(msg) != "WELCOME "+f.relay.SessionID() {
		f.t.Fatalf("unexpected welcome: %q", msg)
	}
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
	var header [2]byte
	if _, err := io.ReadFull(f.peer, header[:]); err != nil {
		f.t.Fatal(err)
	}
	if header[0]&0x80 == 0 || header[1] > 125 {
		f.t.Fatalf("unexpected fixture frame header %x", header)
	}
	payload := make([]byte, header[1])
	if _, err := io.ReadFull(f.peer, payload); err != nil {
		f.t.Fatal(err)
	}
	return header[0] & 15, payload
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

func TestContinuityDuplicateReplay(t *testing.T) {
	f := newContinuityFixture(t)
	f.publish("A\nB\n")
	f.connect()
	// Drive the actual pre-v1 iOS initial handshake.
	f.command("HELLO " + f.relay.SessionID())
	f.command("RESUME 0")
	f.assertTranscript("A\nB\n")
}

func TestContinuityReplayBeforeLive(t *testing.T) {
	f := newContinuityFixture(t)
	f.publish("history\n")
	f.connect()
	// Force a live broadcast after registration but before history selection.
	f.publish("live\n")
	f.command("HELLO " + f.relay.SessionID())
	f.assertTranscript("history\nlive\n")
}

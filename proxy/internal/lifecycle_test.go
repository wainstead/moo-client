package internal

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (f *continuityFixture) attach() {
	f.t.Helper()
	f.connect()
	f.command("HELLO " + f.relay.SessionID())
	f.expectReady("0")
}

func (f *continuityFixture) expectFrame(op byte, want string) {
	f.t.Helper()
	gotOp, got := f.frame()
	if gotOp != op || string(got) != want {
		f.t.Fatalf("got (%d, %q), want (%d, %q)", gotOp, got, op, want)
	}
}

func (f *continuityFixture) sendFrame(first byte, data string) {
	f.t.Helper()
	frame := append([]byte{first, 0x80 | byte(len(data)), 0, 0, 0, 0}, data...)
	if _, err := f.peer.Write(frame); err != nil {
		f.t.Fatal(err)
	}
}

func TestLifecycleIndependentObservers(t *testing.T) {
	a := newContinuityFixture(t)
	b := *a // both attach to the same pump and upstream pipe
	a.attach()
	b.attach()
	a.publish("a")
	a.assertTranscript("a")
	b.assertTranscript("a")
	a.sendFrame(0x88, "\x03\xe8")
	a.expectFrame(opClose, "\x03\xe8")
	b.publish("b")
	b.assertTranscript("b")
	a.connect()
	a.command("RESUME " + a.relay.SessionID() + " 1")
	a.expectReady("1")
	a.assertTranscript("b")
	b.peer.Close()
	a.publish("c")
	a.assertTranscript("c")
	b.connect()
	b.command("RESUME " + b.relay.SessionID() + " 2")
	b.expectReady("2")
	b.assertTranscript("c")
}

func TestLifecycleSlowObserver(t *testing.T) {
	slow := newContinuityFixture(t)
	healthy := *slow
	slow.attach()
	healthy.attach()
	slow.publish("a")
	op, size := slow.frameHeader() // hold its payload write in net.Pipe
	if op != opBinary || size != len("DATA a") {
		t.Fatal("missing initial DATA")
	}
	healthy.assertTranscript("a")
	for i := 0; i < 33; i++ {
		healthy.publish("b")
		healthy.assertTranscript("b")
	}
	if got := string(slow.readBytes(size)); got != "DATA a" {
		t.Fatalf("unexpected held payload %q", got)
	}
	for i := 0; i < 32; i++ {
		slow.expectFrame(opBinary, "DATA b")
	}
	slow.expectFrame(opClose, "\x03\xf0slow_client")
	slow.sendFrame(0x88, "")
	healthy.publish("c")
	healthy.assertTranscript("c")
	slow.connect()
	slow.command("RESUME " + slow.relay.SessionID() + " 33")
	slow.expectReady("33")
	slow.assertTranscript("bc")
}

// Release one Read with both bytes and EOF. This also models an upstream
// half-close while its peer is still blocking an unrelated command write.
type finalReadConn struct {
	net.Conn
	end        chan struct{}
	writing    chan struct{}
	writeCalls int32
}

func (c *finalReadConn) Read(p []byte) (int, error) {
	<-c.end
	return copy(p, "final"), io.EOF
}

func (c *finalReadConn) Write(p []byte) (int, error) {
	if atomic.AddInt32(&c.writeCalls, 1) == 1 {
		close(c.writing)
	}
	return c.Conn.Write(p)
}

func TestLifecycleFinalReadInterruptsCommand(t *testing.T) {
	server, moo := net.Pipe()
	defer moo.Close()
	up := &finalReadConn{Conn: server, end: make(chan struct{}), writing: make(chan struct{})}
	r, err := NewRelay(up)
	if err != nil {
		t.Fatal(err)
	}
	pumped := make(chan struct{})
	go func() { defer close(pumped); r.RunUpstreamPump() }()
	f := continuityFixture{t: t, relay: r}
	f.attach()
	f.command("SEND examine")
	awaitContinuitySignal(t, up.writing)
	// Accept only a prefix of the command before ending the session.
	moo.SetReadDeadline(time.Now().Add(time.Second))
	prefix := make([]byte, 2)
	if _, err := io.ReadFull(moo, prefix); err != nil || string(prefix) != "ex" {
		t.Fatalf("partial command %q: %v", prefix, err)
	}
	close(up.end)
	awaitContinuitySignal(t, pumped)
	f.expectFrame(opBinary, "DATA final")
	f.expectFrame(opClose, "\x03\xf3upstream_down")
	f.sendFrame(0x88, "")
	late := continuityFixture{t: t, relay: r}
	done := late.openSocket()
	late.expectFrame(opClose, "\x03\xf3upstream_down")
	late.sendFrame(0x88, "")
	awaitContinuitySignal(t, done)
	if n := atomic.LoadInt32(&up.writeCalls); n != 1 {
		t.Fatalf("expected one write attempt, got %d", n)
	}
	if n, err := moo.Read(prefix); n != 0 || err != io.EOF {
		t.Fatalf("upstream not closed after partial write: %d %v", n, err)
	}
}

func TestLifecycleCommandWriteTimeout(t *testing.T) {
	f := newContinuityFixture(t)
	f.relay.writeBudget = 30 * time.Millisecond
	f.attach()
	f.command("SEND look")
	// Nobody reads the upstream pipe. Deadline expiry must end the session.
	f.expectFrame(opClose, "\x03\xf3upstream_down")
	f.sendFrame(0x88, "")
	if n, err := f.upstream.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("expected closed upstream, got %d %v", n, err)
	}
}

func TestLifecycleOverallCloseBudget(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		name := "no_ack"
		if blocked {
			name = "blocked_writer"
		}
		t.Run(name, func(t *testing.T) {
			f := newContinuityFixture(t)
			f.relay.closeBudget = 40 * time.Millisecond
			done := f.openSocket()
			f.expectFrame(opText, "WELCOME "+f.relay.SessionID())
			f.command("HELLO " + f.relay.SessionID())
			f.expectReady("0")
			if blocked {
				f.publish("a")
				f.frameHeader() // hold DATA payload in flight; individual write timeout is 5s
				f.publish("b")
			}
			f.upstream.Close()
			if !blocked {
				f.expectFrame(opClose, "\x03\xf3upstream_down")
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("overall close budget did not interrupt transport")
			}
		})
	}
}

func TestLifecycleIncompleteCommand(t *testing.T) {
	for _, mode := range []string{"fragment", "truncated_frame"} {
		t.Run(mode, func(t *testing.T) {
			f := newContinuityFixture(t)
			f.attach()
			if mode == "fragment" {
				f.sendFrame(0x01, "SEND partial")
				f.expectFrame(opClose, "\x03\xebfragmentation_unsupported")
				f.sendFrame(0x88, "")
			} else {
				_, err := f.peer.Write(append([]byte{0x81, 0x80 | 16, 0, 0, 0, 0}, "SEND partial"...))
				if err != nil {
					t.Fatal(err)
				}
				f.peer.Close()
			}
			// A subsequent complete command on a new attachment is the
			// observable stream barrier. No earlier partial command may precede it.
			f.connect()
			f.command("RESUME " + f.relay.SessionID() + " 0")
			f.expectReady("0")
			f.command("SEND ok")
			f.upstream.SetReadDeadline(time.Now().Add(time.Second))
			data := make([]byte, 3)
			if _, err := io.ReadFull(f.upstream, data); err != nil || !bytes.Equal(data, []byte("ok\n")) {
				t.Fatalf("upstream bytes %q: %v", data, err)
			}
			f.assertTranscript("")
		})
	}
}

func TestLifecycleDisconnectAfterCommandAcceptance(t *testing.T) {
	f := newContinuityFixture(t)
	f.attach()
	f.command("SEND examine")
	f.upstream.SetReadDeadline(time.Now().Add(time.Second))
	prefix := make([]byte, 2)
	if _, err := io.ReadFull(f.upstream, prefix); err != nil || string(prefix) != "ex" {
		t.Fatalf("expected accepted command prefix, got %q: %v", prefix, err)
	}
	f.peer.Close()
	f.connect()
	f.command("RESUME " + f.relay.SessionID() + " 0")
	f.expectReady("0")
	f.command("SEND look")
	want := "amine\nlook\n"
	got := make([]byte, len(want))
	if _, err := io.ReadFull(f.upstream, got); err != nil || string(got) != want {
		t.Fatalf("upstream after reconnect: %q, want %q: %v", got, want, err)
	}
	f.assertTranscript("")
}

func TestLifecycleWriterAdmissionTimeout(t *testing.T) {
	f := newContinuityFixture(t)
	f.relay.writeBudget = 30 * time.Millisecond
	// Occupy the serialization slot without starting an upstream write.
	// Only admission can time out in this schedule.
	f.relay.writeSlot <- struct{}{}
	defer func() { <-f.relay.writeSlot }()
	f.attach()
	f.command("SEND look")
	f.expectFrame(opClose, "\x03\xf3upstream_down")
	f.sendFrame(0x88, "")
	if n, err := f.upstream.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("command waiting for admission reached upstream: %d %v", n, err)
	}
}

func TestLifecycleConcurrentCommands(t *testing.T) {
	a := newContinuityFixture(t)
	b := *a
	a.attach()
	b.attach()
	// Both handlers can consume their first frame, but neither upstream
	// write can complete until the test starts reading the shared pipe.
	a.command("SEND a1\nSEND a2")
	b.command("SEND b1\nSEND b2")
	a.upstream.SetReadDeadline(time.Now().Add(time.Second))
	reader := bufio.NewReader(a.upstream)
	var fromA, fromB []string
	for i := 0; i < 4; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		switch line {
		case "a1\n", "a2\n":
			fromA = append(fromA, line)
		case "b1\n", "b2\n":
			fromB = append(fromB, line)
		default:
			t.Fatalf("corrupt upstream command %q", line)
		}
	}
	if strings.Join(fromA, "") != "a1\na2\n" || strings.Join(fromB, "") != "b1\nb2\n" {
		t.Fatalf("unexpected per-client order: %q %q", fromA, fromB)
	}
}

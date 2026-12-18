package internal

import (
	"crypto/rand"
	"encoding/hex"
	"errors"

	"net"
	"strconv"
	"strings"
	"sync"
)

type Relay struct {
	sessionID string
	upstream  net.Conn

	mu           sync.RWMutex
	clients      map[*client]struct{}
	upstreamDown bool
	streamOffset uint64
	buffer       *ringBuffer
	writeMu      sync.Mutex
}

type client struct {
	conn     *wsConn
	send     chan outbound
	attached bool
}

type outbound struct {
	opcode byte
	data   []byte
}

func NewRelay(upstream net.Conn) (*Relay, error) {
	sid, err := newSessionID()
	if err != nil {
		return nil, err
	}

	return &Relay{
		sessionID: sid,
		upstream:  upstream,
		clients:   map[*client]struct{}{},
		buffer:    newRingBuffer(1 << 20),
	}, nil
}

func (r *Relay) SessionID() string {
	return r.sessionID
}

func (r *Relay) RunUpstreamPump() {
	buf := make([]byte, 4096)
	for {
		n, err := r.upstream.Read(buf)
		if n > 0 {
			r.publish(buf[:n])
		}
		if err != nil {
			r.markUpstreamDown()
			return
		}
	}
}

// Publication and attachment share one lock. Each upstream chunk is either in
// the snapshot selected by attachLocked or queued after it, never both.
func (r *Relay) publish(chunk []byte) {
	msg := outbound{opBinary, append([]byte("DATA "), chunk...)}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streamOffset += uint64(len(chunk))
	r.buffer.Append(chunk)
	for c := range r.clients {
		if c.attached {
			r.enqueueLocked(c, msg)
		}
	}
}

func (r *Relay) HandleWS(conn *wsConn) {
	// Reserve the last queue slot for a terminal Close, even on overflow.
	c := &client{conn: conn, send: make(chan outbound, 33)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer conn.close()
		conn.writeLoop(c.send)
	}()
	r.mu.Lock()
	r.clients[c] = struct{}{}
	if r.upstreamDown {
		r.finishLocked(c, closeMessage(1011, "upstream_down"))
	} else {
		r.enqueueLocked(c, outbound{opText, []byte("WELCOME " + r.sessionID)})
	}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		if _, active := r.clients[c]; active {
			delete(r.clients, c)
			close(c.send)
		}
		r.mu.Unlock()
		conn.close()
		<-done
	}()

	for {
		op, payload, err := conn.readFrame()
		if err != nil || op == opClose {
			return
		}
		if op == opPong {
			continue
		}
		if op == opText {
			for _, line := range strings.Split(strings.TrimSuffix(string(payload), "\n"), "\n") {
				if !r.handleCommand(c, strings.TrimSuffix(line, "\r")) {
					<-done
					return
				}
			}
			continue
		}
		r.mu.Lock()
		if _, active := r.clients[c]; active {
			if op == opPing {
				r.enqueueLocked(c, outbound{opPong, payload})
			} else {
				r.finishLocked(c, closeMessage(1008, "invalid_command"))
			}
		}
		r.mu.Unlock()
	}
}

func (r *Relay) handleCommand(c *client, line string) bool {
	r.mu.Lock()
	if _, active := r.clients[c]; !active {
		r.mu.Unlock()
		return false
	}
	parts := strings.SplitN(line, " ", 2)
	command := parts[0]
	if command == "SEND" && c.attached && len(parts) == 2 {
		r.mu.Unlock()
		// Never hold the publication lock during network I/O.
		return r.sendUpstream([]byte(parts[1]+"\n")) == nil
	}
	var reason string
	switch {
	case command == "HELLO" || command == "RESUME":
		reason = r.attachLocked(c, command, strings.Split(line, " "))
	case line == "PING":
		r.enqueueLocked(c, outbound{opText, []byte("PONG")})
	default:
		reason = "invalid_command"
	}
	if reason != "" {
		r.finishLocked(c, closeMessage(1008, reason))
	}
	_, active := r.clients[c]
	r.mu.Unlock()
	return active
}

func (r *Relay) attachLocked(c *client, command string, fields []string) string {
	if c.attached {
		return "already_attached"
	}
	if (command == "HELLO" && len(fields) != 2) || (command == "RESUME" && len(fields) != 3) || fields[1] == "" {
		return "invalid_command"
	}
	if fields[1] != r.sessionID {
		return "session_changed"
	}
	start := r.streamOffset - uint64(r.buffer.length)
	if command == "RESUME" {
		cursor, err := strconv.ParseUint(fields[2], 10, 64)
		if err != nil {
			return "invalid_offset"
		}
		start = cursor
	}
	history, reason := r.bufferFromOffset(start)
	if reason != "" {
		return reason
	}
	if !r.enqueueLocked(c, outbound{opText, []byte("READY " + strconv.FormatUint(start, 10))}) {
		return ""
	}
	if len(history) > 0 {
		r.enqueueLocked(c, outbound{opBinary, append([]byte("DATA "), history...)})
	}
	c.attached = true
	return ""
}

// Caller holds the relay lock across cursor validation and snapshot selection.
func (r *Relay) bufferFromOffset(cursor uint64) ([]byte, string) {
	floor := r.streamOffset - uint64(r.buffer.length)
	switch {
	case cursor < floor:
		return nil, "history_expired"
	case cursor > r.streamOffset:
		return nil, "ahead_of_tip"
	case cursor == r.streamOffset:
		return nil, ""
	default:
		return r.buffer.Snapshot()[cursor-floor:], ""
	}
}

func (r *Relay) sendUpstream(data []byte) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.RLock()
	down := r.upstreamDown
	r.mu.RUnlock()
	if down {
		return errors.New("upstream_down")
	}
	_, err := r.upstream.Write(data)
	if err != nil {
		r.markUpstreamDown()
	}
	return err
}

// Only registered clients have open queues. All enqueue and close operations
// are serialized by mu. A writer drains its FIFO without taking that lock.
func (r *Relay) enqueueLocked(c *client, msg outbound) bool {
	if len(c.send) >= cap(c.send)-1 {
		r.finishLocked(c, closeMessage(1008, "slow_client"))
		return false
	}
	c.send <- msg
	return true
}

func (r *Relay) finishLocked(c *client, terminal outbound) {
	delete(r.clients, c)
	c.send <- terminal
	close(c.send)
}

func (r *Relay) markUpstreamDown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upstreamDown = true
	for c := range r.clients {
		r.finishLocked(c, closeMessage(1011, "upstream_down"))
	}
}

func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

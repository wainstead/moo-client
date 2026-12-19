package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const protocol = "moo-continuity-v1"

const (
	opText   = 0x1
	opBinary = 0x2
	opClose  = 0x8
	opPing   = 0x9
	opPong   = 0xA
)

type wsClient struct {
	conn net.Conn
	r    *bufio.Reader
}

func main() {
	wsURL := os.Getenv("WS_URL")
	if wsURL == "" {
		wsURL = "ws://127.0.0.1:9000/ws"
	}

	c, err := dialWS(wsURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer c.conn.Close()

	fmt.Println("Connected:", wsURL)
	if err := c.attach(); err != nil {
		fmt.Fprintln(os.Stderr, "attach:", err)
		os.Exit(1)
	}
	fmt.Println("Type SEND <text> or PING")

	if err := c.run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (c *wsClient) run() error {
	type incoming struct {
		op      byte
		payload []byte
		err     error
	}
	frames := make(chan incoming)
	lines := make(chan string)
	go func() {
		for {
			op, p, err := c.readFrame()
			frames <- incoming{op, p, err}
			if err != nil || op == opClose {
				return
			}
		}
	}()
	inputErr := make(chan error, 1)
	go func() {
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			lines <- s.Text()
		}
		inputErr <- s.Err()
		close(lines)
	}()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	waiting, closing := false, false
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				if err := <-inputErr; err != nil {
					return err
				}
				lines = nil
				closing = true
				c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				if err := c.writeFrame(opClose, nil); err != nil {
					return err
				}
			} else if err := c.writeFrame(opText, []byte(line+"\n")); err != nil {
				return err
			}
		case frame := <-frames:
			if frame.err != nil {
				return frame.err
			}
			switch frame.op {
			case opText, opBinary:
				fmt.Println(string(frame.payload))
				if frame.op == opText && string(frame.payload) == "PONG" {
					waiting = false
				}
			case opPing:
				if !closing {
					if err := c.writeFrame(opPong, frame.payload); err != nil {
						return err
					}
				}
			case opClose:
				if !closing {
					_ = c.writeFrame(opClose, frame.payload)
				}
				if closing && (len(frame.payload) == 0 || (len(frame.payload) >= 2 && binary.BigEndian.Uint16(frame.payload) == 1000)) {
					return nil
				}
				return terminalError(frame.payload)
			}
		case <-heartbeat.C:
			if closing {
				continue
			}
			if waiting {
				return errors.New("heartbeat timed out")
			}
			if err := c.writeFrame(opText, []byte("PING")); err != nil {
				return err
			}
			waiting = true
		}
	}
}

func terminalError(p []byte) error {
	if len(p) < 2 {
		return errors.New("relay closed without reason")
	}
	return fmt.Errorf("relay Close %d %s", binary.BigEndian.Uint16(p), p[2:])
}

func (c *wsClient) control(prefix string) (string, error) {
	op, p, err := c.readFrame()
	if err != nil {
		return "", err
	}
	if op == opClose {
		_ = c.writeFrame(opClose, p)
		return "", terminalError(p)
	}
	if op != opText || !strings.HasPrefix(string(p), prefix) {
		return "", fmt.Errorf("expected %s, got %q", prefix, p)
	}
	fmt.Println(string(p))
	return string(p[len(prefix):]), nil
}

func (c *wsClient) attach() error {
	session, err := c.control("WELCOME ")
	if err != nil {
		return err
	}
	if session == "" || strings.ContainsAny(session, " \t\r\n") {
		return errors.New("invalid WELCOME")
	}
	if err = c.writeFrame(opText, []byte("HELLO "+session)); err != nil {
		return err
	}
	start, err := c.control("READY ")
	if err != nil {
		return err
	}
	if _, err = strconv.ParseUint(start, 10, 64); err != nil {
		return err
	}
	return c.conn.SetDeadline(time.Time{})
}

func dialWS(raw string) (*wsClient, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, errors.New("only ws:// is supported")
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	path := u.Path
	if path == "" {
		path = "/"
	}

	conn, err := net.DialTimeout("tcp", host, 10*time.Second)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: "+protocol+"\r\nSec-WebSocket-Key: %s\r\n\r\n", path, u.Host, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}

	response, err := http.ReadResponse(r, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	selected := response.Header.Values("Sec-WebSocket-Protocol")
	if response.StatusCode != http.StatusSwitchingProtocols || len(selected) != 1 || selected[0] != protocol {
		conn.Close()
		return nil, fmt.Errorf("upgrade rejected: %s, selected %q", response.Status, selected)
	}
	expected := expectedAccept(key)
	if response.Header.Get("Sec-WebSocket-Accept") != expected {
		_ = conn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept")
	}

	return &wsClient{conn: conn, r: r}, nil
}

func expectedAccept(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte("258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (c *wsClient) readFrame() (byte, []byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(c.r, h); err != nil {
		return 0, nil, err
	}
	opcode := h[0] & 0x0F
	ln := uint64(h[1] & 0x7F)
	masked := (h[1] & 0x80) != 0

	switch ln {
	case 126:
		v := make([]byte, 2)
		if _, err := io.ReadFull(c.r, v); err != nil {
			return 0, nil, err
		}
		ln = uint64(binary.BigEndian.Uint16(v))
	case 127:
		v := make([]byte, 8)
		if _, err := io.ReadFull(c.r, v); err != nil {
			return 0, nil, err
		}
		ln = binary.BigEndian.Uint64(v)
	}

	var mask []byte
	if masked {
		mask = make([]byte, 4)
		if _, err := io.ReadFull(c.r, mask); err != nil {
			return 0, nil, err
		}
	}

	payload := make([]byte, ln)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := uint64(0); i < ln; i++ {
			payload[i] ^= mask[i%4]
		}
	}

	return opcode, payload, nil
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}

	h := make([]byte, 0, 14)
	h = append(h, 0x80|opcode)

	ln := len(payload)
	switch {
	case ln <= 125:
		h = append(h, 0x80|byte(ln))
	case ln <= 65535:
		h = append(h, 0x80|126)
		v := make([]byte, 2)
		binary.BigEndian.PutUint16(v, uint16(ln))
		h = append(h, v...)
	default:
		h = append(h, 0x80|127)
		v := make([]byte, 8)
		binary.BigEndian.PutUint64(v, uint64(ln))
		h = append(h, v...)
	}

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	h = append(h, mask...)

	masked := make([]byte, len(payload))
	copy(masked, payload)
	for i := range masked {
		masked[i] ^= mask[i%4]
	}

	if _, err := c.conn.Write(h); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

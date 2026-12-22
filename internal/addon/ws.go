package addon

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Minimal RFC 6455 server-side WebSocket implementation for the loopback MSE tap, avoiding any
// external WebSocket dependency. Supports masked client frames (text, binary, fragmented
// continuation), ping/pong, close, and a strict per-message size cap.

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpCont   = 0x0
	wsOpText   = 0x1
	wsOpBinary = 0x2
	wsOpClose  = 0x8
	wsOpPing   = 0x9
	wsOpPong   = 0xA

	wsMaxMessageBytes = 16 << 20 // 16 MiB cap bounds memory on 1 GB devices
)

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

// upgradeWebSocket validates the RFC 6455 client handshake on r and upgrades w to a WebSocket.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("ws: method not GET")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("ws: missing upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported websocket version", http.StatusUpgradeRequired)
		return nil, errors.New("ws: unsupported version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing websocket key", http.StatusBadRequest)
		return nil, errors.New("ws: missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("ws: ResponseWriter does not support Hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// Clear both read and write deadlines installed by http.Server before returning the hijacked
	// WebSocket connection so idle sessions (for example while paused) do not time out.
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: rw.Reader}, nil
}

func headerHasToken(h http.Header, name, want string) bool {
	for _, v := range h.Values(name) {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), want) {
				return true
			}
		}
	}
	return false
}

// ReadMessage reads the next complete text or binary WebSocket message, handling control frames
// (ping, pong, close) transparently.
func (c *wsConn) ReadMessage() (opcode byte, payload []byte, err error) {
	var (
		msgOp byte
		buf   []byte
	)
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return 0, nil, err
		}
		fin := hdr[0]&0x80 != 0
		if hdr[0]&0x70 != 0 {
			return 0, nil, errors.New("ws: unexpected reserved bits")
		}
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		if !masked {
			return 0, nil, errors.New("ws: unmasked client frame")
		}
		length := uint64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			if ext[0]&0x80 != 0 {
				return 0, nil, errors.New("ws: invalid 64-bit frame length")
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		isControl := op >= 0x8
		if isControl {
			switch op {
			case wsOpClose, wsOpPing, wsOpPong:
			default:
				return 0, nil, fmt.Errorf("ws: unknown control opcode %d", op)
			}
			if !fin || length > 125 {
				return 0, nil, errors.New("ws: invalid control frame")
			}
		} else {
			// Validate opcode and fragmentation state before allocating the payload slice so an
			// invalid frame cannot allocate up to wsMaxMessageBytes.
			switch op {
			case wsOpText, wsOpBinary:
				if msgOp != 0 {
					return 0, nil, errors.New("ws: data frame during fragmented message")
				}
			case wsOpCont:
				if msgOp == 0 {
					return 0, nil, errors.New("ws: unexpected continuation frame")
				}
			default:
				return 0, nil, fmt.Errorf("ws: unknown data opcode %d", op)
			}
			if length > wsMaxMessageBytes || uint64(len(buf)) > wsMaxMessageBytes-length {
				return 0, nil, fmt.Errorf("ws: message exceeds %d bytes", wsMaxMessageBytes)
			}
		}

		var mask [4]byte
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return 0, nil, err
		}
		frame := make([]byte, length)
		if _, err := io.ReadFull(c.br, frame); err != nil {
			return 0, nil, err
		}
		for i := range frame {
			frame[i] ^= mask[i&3]
		}

		if isControl {
			switch op {
			case wsOpClose:
				_ = c.writeControl(wsOpClose, nil)
				return 0, nil, io.EOF
			case wsOpPing:
				if err := c.writeControl(wsOpPong, frame); err != nil {
					return 0, nil, err
				}
			case wsOpPong:
			}
			continue
		}

		switch op {
		case wsOpText, wsOpBinary:
			msgOp = op
			if fin {
				return msgOp, frame, nil
			}
			buf = frame
		case wsOpCont:
			buf = append(buf, frame...)
			if fin {
				return msgOp, buf, nil
			}
		}
	}
}

func (c *wsConn) writeControl(op byte, payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	frame := make([]byte, 2+len(payload))
	frame[0] = 0x80 | (op & 0x0f)
	frame[1] = byte(len(payload))
	copy(frame[2:], payload)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := c.conn.Write(frame)
	_ = c.conn.SetWriteDeadline(time.Time{})
	return err
}

func (c *wsConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

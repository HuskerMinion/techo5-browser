package addon

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
)

func encodeClientFrame(fin bool, rsv byte, op byte, masked bool, forceLenMode int, payload []byte) []byte {
	var b0 byte
	if fin {
		b0 |= 0x80
	}
	b0 |= (rsv & 0x07) << 4
	b0 |= op & 0x0f

	var hdr []byte
	hdr = append(hdr, b0)
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	n := len(payload)
	switch {
	case forceLenMode == 126 || (forceLenMode == 0 && n >= 126 && n <= 0xffff):
		hdr = append(hdr, maskBit|126, byte(n>>8), byte(n))
	case forceLenMode == 127 || (forceLenMode == 0 && n > 0xffff):
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, maskBit|127)
		hdr = append(hdr, ext[:]...)
	default:
		hdr = append(hdr, maskBit|byte(n))
	}
	if !masked {
		return append(hdr, payload...)
	}
	mask := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	hdr = append(hdr, mask[:]...)
	out := make([]byte, len(hdr)+n)
	copy(out, hdr)
	for i := range payload {
		out[len(hdr)+i] = payload[i] ^ mask[i&3]
	}
	return out
}

func newTestWSPair(t *testing.T) (server *wsConn, client net.Conn) {
	t.Helper()
	s, c := net.Pipe()
	t.Cleanup(func() {
		_ = s.Close()
		_ = c.Close()
	})
	return &wsConn{conn: s, br: bufio.NewReader(s)}, c
}

func TestWSFragmentedPingPongAndClose(t *testing.T) {
	srv, cli := newTestWSPair(t)

	errCh := make(chan error, 1)
	go func() {
		// Send first fragment, then an interleaved Ping and read its Pong (net.Pipe is unbuffered),
		// then an unsolicited Pong and the final continuation fragment.
		if _, err := cli.Write(encodeClientFrame(false, 0, wsOpBinary, true, 0, []byte("hello "))); err != nil {
			errCh <- err
			return
		}
		if _, err := cli.Write(encodeClientFrame(true, 0, wsOpPing, true, 0, []byte("ping-me"))); err != nil {
			errCh <- err
			return
		}
		// Read the server's Pong response to our interleaved Ping.
		var pongHdr [2]byte
		if _, err := io.ReadFull(cli, pongHdr[:]); err != nil {
			errCh <- err
			return
		}
		if pongHdr[0] != 0x80|wsOpPong || pongHdr[1] != 7 {
			errCh <- io.ErrUnexpectedEOF
			return
		}
		pongBody := make([]byte, 7)
		if _, err := io.ReadFull(cli, pongBody); err != nil {
			errCh <- err
			return
		}
		if string(pongBody) != "ping-me" {
			errCh <- io.ErrUnexpectedEOF
			return
		}
		if _, err := cli.Write(encodeClientFrame(true, 0, wsOpPong, true, 0, []byte("ignored"))); err != nil {
			errCh <- err
			return
		}
		if _, err := cli.Write(encodeClientFrame(true, 0, wsOpCont, true, 0, []byte("world"))); err != nil {
			errCh <- err
			return
		}
		// Send Close and verify server echoes Close.
		if _, err := cli.Write(encodeClientFrame(true, 0, wsOpClose, true, 0, nil)); err != nil {
			errCh <- err
			return
		}
		var closeHdr [2]byte
		if _, err := io.ReadFull(cli, closeHdr[:]); err != nil {
			errCh <- err
			return
		}
		if closeHdr[0] != 0x80|wsOpClose || closeHdr[1] != 0 {
			errCh <- io.ErrUnexpectedEOF
			return
		}
		errCh <- nil
	}()

	op, payload, err := srv.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if op != wsOpBinary || string(payload) != "hello world" {
		t.Fatalf("got op=%d payload=%q, want binary 'hello world'", op, payload)
	}
	if _, _, err := srv.ReadMessage(); err != io.EOF {
		t.Fatalf("after close: err=%v, want io.EOF", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("client goroutine: %v", err)
	}
}

func TestWS16And64BitLengths(t *testing.T) {
	srv, cli := newTestWSPair(t)
	body16 := bytes.Repeat([]byte("A"), 300)
	body64 := bytes.Repeat([]byte("B"), 70000)

	go func() {
		_, _ = cli.Write(encodeClientFrame(true, 0, wsOpBinary, true, 126, body16))
		_, _ = cli.Write(encodeClientFrame(true, 0, wsOpText, true, 127, body64))
	}()

	op, got, err := srv.ReadMessage()
	if err != nil || op != wsOpBinary || !bytes.Equal(got, body16) {
		t.Fatalf("16-bit frame: op=%d len=%d err=%v", op, len(got), err)
	}
	op, got, err = srv.ReadMessage()
	if err != nil || op != wsOpText || !bytes.Equal(got, body64) {
		t.Fatalf("64-bit frame: op=%d len=%d err=%v", op, len(got), err)
	}
}

func TestWSRejectsProtocolViolationsAndOversize(t *testing.T) {
	cases := []struct {
		name    string
		wire    []byte
		wantSub string
	}{
		{
			name:    "unmasked client frame",
			wire:    encodeClientFrame(true, 0, wsOpBinary, false, 0, []byte("hi")),
			wantSub: "unmasked",
		},
		{
			name:    "reserved bits set",
			wire:    encodeClientFrame(true, 0x1, wsOpBinary, true, 0, []byte("hi")),
			wantSub: "reserved",
		},
		{
			name:    "fragmented control frame",
			wire:    encodeClientFrame(false, 0, wsOpPing, true, 0, []byte("hi")),
			wantSub: "control",
		},
		{
			name:    "control frame exceeds 125 bytes",
			wire:    encodeClientFrame(true, 0, wsOpPing, true, 126, make([]byte, 126)),
			wantSub: "control",
		},
		{
			name:    "unknown control opcode",
			wire:    encodeClientFrame(true, 0, 0xB, true, 0, nil),
			wantSub: "unknown control",
		},
		{
			name:    "unknown data opcode rejected before allocation",
			wire:    []byte{0x80 | 0x3, 0x80 | 127, 0, 0, 0, 0, 0x01, 0x00, 0x00, 0x00},
			wantSub: "unknown data",
		},
		{
			name:    "unexpected continuation frame",
			wire:    encodeClientFrame(true, 0, wsOpCont, true, 0, []byte("x")),
			wantSub: "continuation",
		},
		{
			name: "data frame during fragmented message",
			wire: append(
				encodeClientFrame(false, 0, wsOpBinary, true, 0, []byte("a")),
				encodeClientFrame(true, 0, wsOpBinary, true, 0, []byte("b"))...,
			),
			wantSub: "during fragmented",
		},
		{
			name:    "invalid 64-bit length MSB set",
			wire:    []byte{0x80 | wsOpBinary, 0x80 | 127, 0x80, 0, 0, 0, 0, 0, 0, 1},
			wantSub: "64-bit",
		},
		{
			name: "single frame exceeds 16 MiB cap",
			wire: func() []byte {
				var ext [8]byte
				binary.BigEndian.PutUint64(ext[:], wsMaxMessageBytes+1)
				return append([]byte{0x80 | wsOpBinary, 0x80 | 127}, ext[:]...)
			}(),
			wantSub: "exceeds",
		},
		{
			name: "fragmented message exceeds 16 MiB cap",
			wire: func() []byte {
				first := encodeClientFrame(false, 0, wsOpBinary, true, 0, []byte("a"))
				var ext [8]byte
				binary.BigEndian.PutUint64(ext[:], wsMaxMessageBytes)
				secondHdr := append([]byte{0x80 | wsOpCont, 0x80 | 127}, ext[:]...)
				return append(first, secondHdr...)
			}(),
			wantSub: "exceeds",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cli := newTestWSPair(t)
			go func() {
				_, _ = cli.Write(tc.wire)
				_ = cli.Close()
			}()
			_, _, err := srv.ReadMessage()
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

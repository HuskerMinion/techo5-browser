package runtime

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// craft builds a minimal ELF with one program header of the given type.
func craft(class byte, order binary.ByteOrder, etype uint16, ptype uint32) []byte {
	b := make([]byte, 0, 200)
	id := []byte{0x7f, 'E', 'L', 'F', class, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if order == binary.BigEndian {
		id[5] = 2
	}
	b = append(b, id...)
	if class == 1 {
		h := make([]byte, 52-16)
		order.PutUint16(h[0:], etype)
		order.PutUint32(h[12:], 52) // phoff
		order.PutUint16(h[26:], 32) // phentsize
		order.PutUint16(h[28:], 1)  // phnum
		b = append(b, h...)
		ph := make([]byte, 32)
		order.PutUint32(ph, ptype)
		return append(b, ph...)
	}
	h := make([]byte, 64-16)
	order.PutUint16(h[0:], etype)
	order.PutUint64(h[16:], 64) // phoff
	order.PutUint16(h[38:], 56) // phentsize
	order.PutUint16(h[40:], 1)  // phnum
	b = append(b, h...)
	ph := make([]byte, 56)
	order.PutUint32(ph, ptype)
	return append(b, ph...)
}

func TestHasInterp(t *testing.T) {
	le, be := binary.ByteOrder(binary.LittleEndian), binary.ByteOrder(binary.BigEndian)
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"elf64 pie", craft(2, le, etDyn, ptInterp), true},
		{"elf64 exec", craft(2, le, etExec, ptInterp), true},
		{"elf32 pie", craft(1, le, etDyn, ptInterp), true},
		{"elf32 big endian", craft(1, be, etExec, ptInterp), true},
		{"shared library: no interp", craft(2, le, etDyn, 1), false},
		{"static: no interp", craft(2, le, etExec, 1), false},
		{"relocatable object", craft(2, le, 1, ptInterp), false},
		{"core file", craft(2, le, 4, ptInterp), false},
		{"script", []byte("#!/bin/sh\necho hi\n"), false},
		{"empty", nil, false},
		{"truncated", craft(2, le, etDyn, ptInterp)[:40], false},
	}
	for _, c := range cases {
		got, err := HasInterp(bytes.NewReader(c.data))
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

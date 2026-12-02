package runtime

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

const (
	etExec   = 2
	etDyn    = 3
	ptInterp = 3
)

// HasInterp reports whether r starts an ELF executable (ET_EXEC or ET_DYN) with a PT_INTERP program
// header, that is, a dynamically linked program whose interpreter can be set. A shared library has
// ET_DYN too but no PT_INTERP, so it is not matched; neither is a static program. A file that is not
// ELF gives false and no error.
func HasInterp(r io.ReaderAt) (bool, error) {
	var id [16]byte
	if _, err := r.ReadAt(id[:], 0); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	if string(id[:4]) != "\x7fELF" {
		return false, nil
	}
	var bo binary.ByteOrder
	switch id[5] {
	case 1:
		bo = binary.LittleEndian
	case 2:
		bo = binary.BigEndian
	default:
		return false, nil
	}
	var typ uint16
	var phoff uint64
	var phentsize, phnum uint16
	switch id[4] {
	case 1: // ELF32: 52-byte header
		var h [52]byte
		if _, err := r.ReadAt(h[:], 0); err != nil {
			return false, nil
		}
		typ = bo.Uint16(h[16:])
		phoff = uint64(bo.Uint32(h[28:]))
		phentsize, phnum = bo.Uint16(h[42:]), bo.Uint16(h[44:])
	case 2: // ELF64: 64-byte header
		var h [64]byte
		if _, err := r.ReadAt(h[:], 0); err != nil {
			return false, nil
		}
		typ = bo.Uint16(h[16:])
		phoff = bo.Uint64(h[32:])
		phentsize, phnum = bo.Uint16(h[54:]), bo.Uint16(h[56:])
	default:
		return false, nil
	}
	if typ != etExec && typ != etDyn {
		return false, nil
	}
	if phoff == 0 || phentsize < 4 || phnum == 0 || phnum > 256 {
		return false, nil
	}
	for i := uint64(0); i < uint64(phnum); i++ {
		var t [4]byte
		if _, err := r.ReadAt(t[:], int64(phoff+i*uint64(phentsize))); err != nil {
			return false, nil
		}
		if bo.Uint32(t[:]) == ptInterp {
			return true, nil
		}
	}
	return false, nil
}

// FileHasInterp is HasInterp for a path.
func FileHasInterp(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return HasInterp(f)
}

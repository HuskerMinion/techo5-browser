package runtime

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// SetInterpInPlace points a 64-bit little-endian ELF program at interp with almost no memory: the new
// path is appended to the end of the file and PT_INTERP's file offset and size are moved to it.
// The kernel reads the interpreter by that offset and size, so the program starts with the new
// loader. PT_INTERP's address is left on the old string, still loaded, which musl reads only as its
// own name. It is the fallback for a program too big for patchelf, which holds the whole file in
// memory (Chromium's 266 MB on a 1 GB Show); unlike patchelf it sets no rpath.
func SetInterpInPlace(path, interp string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var hdr elf.Header64
	if err := binary.Read(f, binary.LittleEndian, &hdr); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !bytes.Equal(hdr.Ident[:4], []byte(elf.ELFMAG)) || elf.Class(hdr.Ident[elf.EI_CLASS]) != elf.ELFCLASS64 ||
		elf.Data(hdr.Ident[elf.EI_DATA]) != elf.ELFDATA2LSB {
		return fmt.Errorf("%s: not a 64-bit little-endian ELF file", path)
	}
	if hdr.Phentsize != uint16(binary.Size(elf.Prog64{})) {
		return fmt.Errorf("%s: program header size %d", path, hdr.Phentsize)
	}
	for i := 0; i < int(hdr.Phnum); i++ {
		off := int64(hdr.Phoff) + int64(i)*int64(hdr.Phentsize)
		var ph elf.Prog64
		if err := binary.Read(io.NewSectionReader(f, off, int64(hdr.Phentsize)), binary.LittleEndian, &ph); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if elf.ProgType(ph.Type) != elf.PT_INTERP {
			continue
		}
		end, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		at := (end + 7) &^ 7
		if _, err := f.WriteAt(append(make([]byte, at-end), append([]byte(interp), 0)...), end); err != nil {
			return err
		}
		ph.Off = uint64(at)
		ph.Filesz = uint64(len(interp) + 1)
		var buf bytes.Buffer
		binary.Write(&buf, binary.LittleEndian, &ph)
		_, err = f.WriteAt(buf.Bytes(), off)
		return err
	}
	return errors.New(path + ": no PT_INTERP")
}

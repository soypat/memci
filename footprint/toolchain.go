package footprint

import (
	"bytes"
	"encoding/binary"
)

// maxToolchainSection bounds the bytes of a section read to name the
// toolchain. Real ones hold a few hundred.
const maxToolchainSection = 1 << 20

// readToolchain sets dst's toolchain from what the ELF binary b holds records
// of the toolchain that built it, as the membrowse tool names it: TinyGo's
// .comment entry "TinyGo version 0.45.0" as "tinygo-0.45.0", ahead of the
// clang entry TinyGo's C runtime also leaves there, or else the release Go's
// gc toolchain writes in .go.buildinfo as "go-1.26.0". A binary recording
// neither is left without.
func (b *Builder) readToolchain(dst *Analysis) {
	if b.section(".comment") {
		for entry := range bytes.SplitSeq(b.scratch, []byte{0}) {
			if v, ok := bytes.CutPrefix(entry, []byte("TinyGo version ")); ok && version(v) != nil {
				dst.setToolchain("tinygo-", version(v))
				return
			}
		}
	}
	if b.section(".go.buildinfo") {
		if v := goVersion(b.scratch); v != nil {
			dst.setToolchain("go-", v)
		}
	}
}

// section reads the contents of the ELF section named name into b.scratch,
// and reports whether there is one small enough to.
func (b *Builder) section(name string) bool {
	elf, _ := b.obj.ELF()
	s, err := elf.SectionByName(name)
	if err != nil || s.Size() > maxToolchainSection {
		return false
	}
	b.scratch, err = s.AppendData(b.scratch[:0])
	return err == nil
}

// goVersion returns the release a .go.buildinfo section names, "1.26.0" for
// go1.26.0, in the format of Go 1.18 and later, which holds its strings
// inline. nil for another format, or a development build.
func goVersion(info []byte) []byte {
	const magic, header, inline = "\xff Go buildinf:", 32, 2
	if len(info) < header || string(info[:len(magic)]) != magic || info[len(magic)+1]&inline == 0 {
		return nil
	}
	n, w := binary.Uvarint(info[header:])
	if w <= 0 || n > uint64(len(info)-header-w) {
		return nil
	}
	v, ok := bytes.CutPrefix(info[header+w:header+w+int(n)], []byte("go"))
	if !ok {
		return nil
	}
	return version(v)
}

// version returns the dotted release v starts with, "0.35.0" of
// "0.35.0-dev-b34e349b", or nil if it starts with none.
func version(v []byte) []byte {
	n := 0
	for n < len(v) && ('0' <= v[n] && v[n] <= '9' || v[n] == '.') {
		n++
	}
	v = bytes.TrimRight(v[:n], ".")
	if len(v) == 0 || v[0] == '.' || bytes.IndexByte(v, '.') < 0 || bytes.Contains(v, []byte("..")) {
		return nil
	}
	return v
}

func (a *Analysis) setToolchain(prefix string, version []byte) {
	off := len(a.str)
	a.str = append(a.str, prefix...)
	a.str = append(a.str, version...)
	a.Toolchain = a.strFrom(off)
}

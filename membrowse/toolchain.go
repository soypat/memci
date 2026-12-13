package membrowse

import (
	"bytes"
	"encoding/binary"
)

// maxIdentSection bounds the bytes read from a section naming the toolchain.
// Real ones hold a few hundred; a larger one is not read.
const maxIdentSection = 1 << 20

// detectToolchain sets dst's toolchain, as "<name>-<version>", from what the
// ELF binary just read records of the toolchain that built it, and leaves it
// empty when the binary records none it knows. It looks, in order, for
//
//   - TinyGo's "TinyGo version X" in .comment, ahead of the clang entry the C
//     parts of its runtime also leave there;
//   - the Go version in .go.buildinfo, which Go's gc toolchain writes and
//     which has no .comment at all;
//   - the compilers the membrowse tool recognizes in .comment, in its order:
//     Arm Compiler, clang, rustc, IAR, GCC.
func (b *Builder) detectToolchain(dst *Analysis) {
	var comment, info []byte
	comment, b.comment = b.sectionData(b.comment, ".comment")
	info, b.buildinfo = b.sectionData(b.buildinfo, ".go.buildinfo")
	if name, v := toolchainOf(comment, info); v != nil {
		dst.setToolchain(name, v)
	}
}

// toolchainOf returns the toolchain the contents of a .comment and a
// .go.buildinfo section name, in the order [Builder.detectToolchain] tries
// them, or a nil version when they name none.
func toolchainOf(comment, buildinfo []byte) (name string, version []byte) {
	if v := tinygoVersion(comment); v != nil {
		return "tinygo", v
	}
	if v := goBuildVersion(buildinfo); v != nil {
		return "go", v
	}
	for _, p := range commentPatterns {
		for entry := range bytes.SplitSeq(comment, []byte{0}) {
			if v := p.match(entry); v != nil {
				return p.name, v
			}
		}
	}
	return "", nil
}

// sectionData reads the contents of the ELF section named name into buf, and
// returns them, or nil when there is no such section or it is too large to be
// one naming a toolchain, along with buf to keep for the next binary.
func (b *Builder) sectionData(buf []byte, name string) (data, keep []byte) {
	elf, ok := b.obj.ELF()
	if !ok {
		return nil, buf
	}
	s, err := elf.SectionByName(name)
	if err != nil || s.Size() > maxIdentSection {
		return nil, buf
	}
	buf, err = s.AppendData(buf[:0])
	if err != nil {
		return nil, buf
	}
	return buf, buf
}

func (a *Analysis) setToolchain(name string, version []byte) {
	off := len(a.str)
	a.str = append(a.str, name...)
	a.str = append(a.str, '-')
	a.str = append(a.str, version...)
	a.Toolchain = a.strFrom(off)
}

// tinygoVersion returns the version of a "TinyGo version X" entry in comment.
func tinygoVersion(comment []byte) []byte {
	const prefix = "TinyGo version "
	for entry := range bytes.SplitSeq(comment, []byte{0}) {
		if rest, ok := bytes.CutPrefix(entry, []byte(prefix)); ok {
			if v := versionPrefix(rest); v != nil {
				return v
			}
		}
	}
	return nil
}

// buildInfoMagic starts the .go.buildinfo section.
const buildInfoMagic = "\xff Go buildinf:"

// goBuildVersion returns the Go release of a .go.buildinfo section: "1.26.0"
// for go1.26.0. It reads the format Go 1.18 introduced, which holds its
// strings inline; an older binary's, which points to them, gets none. A
// development build's version, "devel go1.27-abcdef ...", is returned as
// "devel".
func goBuildVersion(info []byte) []byte {
	const header = 32 // Magic, pointer size, flags, padding.
	const flagInline = 2
	if len(info) < header || string(info[:len(buildInfoMagic)]) != buildInfoMagic ||
		info[len(buildInfoMagic)+1]&flagInline == 0 {
		return nil
	}
	n, w := binary.Uvarint(info[header:])
	if w <= 0 || n > uint64(len(info)-header-w) {
		return nil
	}
	v := info[header+w : header+w+int(n)]
	if i := bytes.IndexByte(v, ' '); i >= 0 {
		v = v[:i] // "go1.26.0 X:nocoverageredesign" carries experiments.
	}
	if rest, ok := bytes.CutPrefix(v, []byte("go")); ok && versionPrefix(rest) != nil {
		return rest
	}
	if len(v) == 0 {
		return nil
	}
	return v
}

// commentPattern finds a compiler's version in a .comment entry.
type commentPattern struct {
	name  string
	match func(entry []byte) []byte
}

// commentPatterns are the membrowse tool's .comment patterns, most specific
// first, so that clang wins over the GCC entry a C library leaves beside it.
// Each stands for one of its regular expressions.
var commentPatterns = [...]commentPattern{
	// Arm Compiler\D*?(\d+\.\d+(?:\.\d+)?), ignoring case: AC5's "ARM Compiler
	// 5.06" and AC6's "Arm Compiler for Embedded 6.21", ahead of the clang entry
	// AC6 also leaves.
	{"armcc", func(e []byte) []byte {
		i := indexFold(e, "arm compiler")
		if i < 0 {
			return nil
		}
		rest := e[i+len("arm compiler"):]
		for len(rest) > 0 && !isDigit(rest[0]) {
			rest = rest[1:]
		}
		return versionPrefix(rest)
	}},
	// clang version (\d+\.\d+(?:\.\d+)?)
	{"clang", func(e []byte) []byte { return versionAfter(e, "clang version ") }},
	// rustc (?:version )?(\d+\.\d+(?:\.\d+)?)
	{"rustc", func(e []byte) []byte {
		for rest := e; ; {
			i := bytes.Index(rest, []byte("rustc "))
			if i < 0 {
				return nil
			}
			rest = rest[i+len("rustc "):]
			if v := versionPrefix(bytes.TrimPrefix(rest, []byte("version "))); v != nil {
				return v
			}
		}
	}},
	// IAR.*?V(\d+\.\d+(?:\.\d+)?)
	{"iar", func(e []byte) []byte {
		i := bytes.Index(e, []byte("IAR"))
		if i < 0 {
			return nil
		}
		for rest := e[i+3:]; ; {
			j := bytes.IndexByte(rest, 'V')
			if j < 0 {
				return nil
			}
			rest = rest[j+1:]
			if v := versionPrefix(rest); v != nil {
				return v
			}
		}
	}},
	// GCC:.*\)\s+(\d+\.\d+(?:\.\d+)?), the greedy .* making it the version
	// after the last closing parenthesis that has one.
	{"gcc", func(e []byte) []byte {
		i := bytes.Index(e, []byte("GCC:"))
		if i < 0 {
			return nil
		}
		rest := e[i+len("GCC:"):]
		for j := len(rest) - 1; j >= 0; j-- {
			if rest[j] != ')' {
				continue
			}
			after := rest[j+1:]
			sp := 0
			for sp < len(after) && isSpace(after[sp]) {
				sp++
			}
			if sp > 0 {
				if v := versionPrefix(after[sp:]); v != nil {
					return v
				}
			}
		}
		return nil
	}},
}

// versionAfter returns the version following the first occurrence of prefix
// in e that one follows.
func versionAfter(e []byte, prefix string) []byte {
	for rest := e; ; {
		i := bytes.Index(rest, []byte(prefix))
		if i < 0 {
			return nil
		}
		rest = rest[i+len(prefix):]
		if v := versionPrefix(rest); v != nil {
			return v
		}
	}
}

// versionPrefix returns the version b starts with: \d+\.\d+(\.\d+)?.
func versionPrefix(b []byte) []byte {
	n := digits(b)
	if n == 0 || n == len(b) || b[n] != '.' {
		return nil
	}
	m := digits(b[n+1:])
	if m == 0 {
		return nil
	}
	end := n + 1 + m
	if end < len(b) && b[end] == '.' {
		if k := digits(b[end+1:]); k > 0 {
			end += 1 + k
		}
	}
	return b[:end]
}

func digits(b []byte) int {
	n := 0
	for n < len(b) && isDigit(b[n]) {
		n++
	}
	return n
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// indexFold returns the index of the first occurrence of the lowercase ASCII
// string lower in b, ignoring ASCII case, or -1.
func indexFold(b []byte, lower string) int {
	for i := 0; i+len(lower) <= len(b); i++ {
		j := 0
		for j < len(lower) && toLower(b[i+j]) == lower[j] {
			j++
		}
		if j == len(lower) {
			return i
		}
	}
	return -1
}

func toLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

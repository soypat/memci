package footprint

import (
	"bytes"
	"cmp"
	"slices"

	"github.com/soypat/tinyboot/build/elfutil"
	"github.com/soypat/tinyboot/build/xdwarf"
)

// defaultAux starts the line decoder's scratch comfortably past an ordinary
// line program header. A larger one is grown to on demand.
const defaultAux = 4096

// maxFileMemo bounds the per-unit table of resolved file names, so a malformed
// unit naming a huge file index cannot grow it without limit. Files past it are
// resolved every time they are used.
const maxFileMemo = 1 << 14

// readLines fills dst.Lines with the binary's line table and gives each
// symbol the source position of its lowest address.
func (b *Builder) readLines(dst *Analysis) error {
	if len(b.aux) < defaultAux {
		b.aux = resize(b.aux, defaultAux)
	}
	mark := len(dst.str)
	for {
		// A compressed .debug_line is inflated as it is walked, through a
		// lookback sized for aux, so the two grow together and a retry starts the
		// load over.
		b.dwarf.Zlib = b.Zlib
		b.dwarf.Stream = resize(b.dwarf.Stream, elfutil.StreamBufferFor(len(b.aux)))
		size, err := b.obj.LoadLines(&b.lines, &b.dwarf)
		if err != nil {
			return err
		}
		err = b.walkLines(dst, size)
		// Asserted rather than matched with errors.As, whose target would
		// escape: DecodeLineUnit returns it unwrapped, as does walkLines.
		if small, ok := err.(xdwarf.AuxTooSmallError); ok && small.Need > len(b.aux) {
			b.aux = resize(b.aux, small.Need)
			// Start over: forget what the failed walk read.
			dst.str = dst.str[:mark]
			dst.Lines = dst.Lines[:0]
			continue
		}
		// What was read before a failure is kept: it is as good as a table
		// that ended there.
		dst.indexLines()
		dst.positionSymbols()
		return err
	}
}

// walkLines appends every line range of .debug_line, size bytes long, to
// dst.Lines.
func (b *Builder) walkLines(dst *Analysis, size int64) error {
	for off := int64(0); off < size; {
		next, err := xdwarf.DecodeLineUnit(&b.unit, b.lines, off, size, b.aux)
		if err != nil {
			return err
		}
		if next <= off {
			return ErrNoProgress
		}
		b.files = resize(b.files, min(b.unit.NumFiles(), maxFileMemo))
		clear(b.files)
		for r := range b.unit.Ranges {
			file, ok := b.fileName(dst, r.File)
			if !ok {
				continue // A file outside the unit's table: leave these bytes unattributed.
			}
			dst.Lines = append(dst.Lines, Line{Start: r.Start, End: r.End, File: file, Line: r.Line, Column: r.Column})
		}
		if err := b.unit.Err(); err != nil {
			return err
		}
		off = next
	}
	return nil
}

// indexLines sorts Lines by start, keeping the table's order among equal
// starts, and builds the running maximum of their ends that overlap searches
// use.
func (a *Analysis) indexLines() {
	slices.SortStableFunc(a.Lines, func(x, y Line) int { return cmp.Compare(x.Start, y.Start) })
	a.lineMax = resize(a.lineMax, len(a.Lines))
	var m uint64
	for i := range a.Lines {
		m = max(m, a.Lines[i].End)
		a.lineMax[i] = m
	}
}

// firstLine returns the index of the first of Lines that could overlap an
// address range starting at start: Lines are sorted by start, which leaves
// their ends unordered, but their running maximum is ordered, and once it
// passes start every line reaching it lies at or after that point.
func (a *Analysis) firstLine(start uint64) int {
	lo, hi := 0, len(a.lineMax)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if a.lineMax[mid] > start {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// positionSymbols gives each symbol whose section the line table describes the
// source position of its lowest address: that of the first line of nonzero
// number overlapping it, the earliest in the table among equal starts. An
// untyped symbol gets none: it says nothing of what lies at its address, most
// often data such as a vector table, where a linker leaves line sequences of
// the code it discarded.
//
// Source positions are the line table's, so a data object -- which has no
// code to step through -- gets none. A future pass over .debug_info's
// declarations would give those their DW_AT_decl_file and DW_AT_decl_line.
func (a *Analysis) positionSymbols() {
	for i := range a.Symbols {
		sym := &a.Symbols[i]
		sec := &a.Sections[sym.Sec]
		if !sec.InLines || sym.Untyped {
			continue
		}
		start := sec.LineBase + sym.Off
		// A zero-size symbol still names an address worth attributing.
		end := start + max(sym.Size, 1)
		for j := a.firstLine(start); j < len(a.Lines) && a.Lines[j].Start < end; j++ {
			if l := &a.Lines[j]; l.End > start && l.Line != 0 {
				sym.File, sym.Line = l.File, l.Line
				break
			}
		}
	}
}

// fileName returns the name of the current unit's file idx, cleaned and named
// by [Builder.sourcePath], appending it to the arena the first time the unit
// asks for it.
func (b *Builder) fileName(dst *Analysis, idx uint64) (Str, bool) {
	memo := idx - b.unit.FileBase()
	if memo < uint64(len(b.files)) && b.files[memo].set {
		return b.files[memo].s, true
	}
	off := len(dst.str)
	var err error
	dst.str, err = b.unit.AppendFileName(dst.str, idx)
	if err != nil {
		dst.str = dst.str[:off]
		return Str{}, false
	}
	name := b.sourcePath(xdwarf.CleanPathBytes(dst.str[off:]))
	dst.str = dst.str[:off+copy(dst.str[off:], name)]
	s := dst.strFrom(off)
	if memo < uint64(len(b.files)) {
		b.files[memo] = fileRef{s: s, set: true}
	}
	return s, true
}

// sourcePath returns the name a report gives the source file at path, a
// cleaned path as the line table holds it, rewriting path's bytes in place:
//
//   - beneath [Builder.SourceRoot]: relative to it, "internal/jsonx/jsonx.go";
//   - beneath a src directory of [Builder.GoRoots], or of the copy of GOROOT
//     TinyGo keeps in its cache: the import path, "encoding/json/encode.go";
//   - elsewhere beneath one of [Builder.GoRoots]: relative to it, as TinyGo's
//     C libraries are, "lib/compiler-rt-builtins/arm/aeabi_memcpy.S";
//   - beneath [Builder.ModCache]: the module path without its version,
//     "github.com/soypat/tinyboot/build/xelf/file.go";
//   - relative and naming a module version, as Go's -trimpath records a
//     dependency: likewise without the version.
//
// The deepest root holding path wins. Other paths are kept as they are.
func (b *Builder) sourcePath(path []byte) []byte {
	rest, module, matched := path, false, false
	take := func(r []byte, ok, mod bool) {
		if ok && (!matched || len(r) < len(rest)) {
			rest, module, matched = r, mod, true
		}
	}
	r, ok := trimRoot(path, b.SourceRoot)
	take(r, ok, false)
	r, ok = trimRoot(path, b.ModCache)
	take(r, ok, true)
	for _, root := range b.GoRoots {
		r, ok = trimRoot(path, root)
		if s, isSrc := srcDir(r, ok); isSrc {
			r = s
		}
		take(r, ok, false)
	}
	if !matched {
		r, ok = tinygoRoot(path)
		take(r, ok, false)
	}
	if module || !matched && !isAbs(path) {
		return dropVersion(rest, module)
	}
	return rest
}

// srcDir returns what of a Go installation's path r lies beneath its src
// directory.
func srcDir(r []byte, ok bool) ([]byte, bool) {
	if !ok || len(r) <= len("src/") || string(r[:len("src/")]) != "src/" {
		return nil, false
	}
	return r[len("src/"):], true
}

// tinygoRoot returns what of path lies beneath the src directory of a GOROOT
// TinyGo assembles in its cache, ".../goroot-<hex digits>/src/". Its name
// changes with every TinyGo and Go release, and C sources TinyGo compiles,
// such as device/arm/interrupts.c, are named from it.
func tinygoRoot(path []byte) ([]byte, bool) {
	const marker = "/goroot-"
	for i := 0; ; {
		at := bytes.Index(path[i:], []byte(marker))
		if at < 0 {
			return nil, false
		}
		j := i + at + len(marker)
		k := j
		for k < len(path) && (path[k] >= '0' && path[k] <= '9' || path[k] >= 'a' && path[k] <= 'f') {
			k++
		}
		if k > j {
			if k < len(path) && path[k] == '/' {
				if r, ok := srcDir(path[k+1:], true); ok {
					return r, true
				}
			}
		}
		i = j
	}
}

// dropVersion removes the version from the module directory p starts with,
// "github.com/!burnt!sushi/toml@v1.2.0/decode.go", in place. With unescape set
// it also undoes the module cache's escaping of capital letters, giving
// "github.com/BurntSushi/toml/decode.go". A path naming no version is kept.
func dropVersion(p []byte, unescape bool) []byte {
	at := bytes.IndexByte(p, '@')
	if at < 0 {
		return p
	}
	slash := bytes.IndexByte(p[at:], '/')
	if slash < 0 {
		return p
	}
	n := 0
	for i := 0; i < at; i++ {
		c := p[i]
		if unescape && c == '!' && i+1 < at && p[i+1] >= 'a' && p[i+1] <= 'z' {
			i++
			c = p[i] - 'a' + 'A'
		}
		p[n] = c
		n++
	}
	n += copy(p[n:], p[at+slash:])
	return p[:n]
}

// isAbs reports whether path is absolute, on Unix or Windows.
func isAbs(path []byte) bool {
	return len(path) > 0 && path[0] == '/' ||
		len(path) > 2 && path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

// trimRoot returns name relative to root when it lies beneath it.
func trimRoot(name []byte, root string) ([]byte, bool) {
	if root == "" {
		return name, false
	}
	for len(root) > 0 && root[len(root)-1] == '/' {
		root = root[:len(root)-1] // "/" becomes "", which every absolute path lies beneath.
	}
	if len(name) <= len(root)+1 || name[len(root)] != '/' || string(name[:len(root)]) != root {
		return name, false
	}
	return name[len(root)+1:], true
}

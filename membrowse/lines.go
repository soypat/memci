package membrowse

import (
	"cmp"
	"math"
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

// attributeLines gives each symbol whose section the line table describes the
// source position of its lowest address: the position of the first line range
// overlapping it.
//
// Source positions are the line table's, so a data object -- which has no
// code to step through -- gets none. A future pass over .debug_info's
// declarations would give those their DW_AT_decl_file and DW_AT_decl_line.
func (b *Builder) attributeLines(dst *Analysis) error {
	b.spans = b.spans[:0]
	for i := range dst.Symbols {
		sym := &dst.Symbols[i]
		sec := &dst.Sections[sym.Sec]
		if !sec.InLines {
			continue
		}
		start := sec.LineBase + sym.Off
		// A zero-size symbol still names an address worth attributing.
		end := start + max(sym.Size, 1)
		b.spans = append(b.spans, symSpan{start: start, end: end, sym: int32(i), at: math.MaxUint64})
	}
	if len(b.spans) == 0 {
		return nil
	}
	slices.SortFunc(b.spans, func(x, y symSpan) int { return cmp.Compare(x.start, y.start) })
	b.maxEnd = resize(b.maxEnd, len(b.spans))
	var m uint64
	for i, s := range b.spans {
		m = max(m, s.end)
		b.maxEnd[i] = m
	}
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
		small, ok := err.(xdwarf.AuxTooSmallError)
		if !ok || small.Need <= len(b.aux) {
			return err
		}
		b.aux = resize(b.aux, small.Need)
		// Start over: forget what the failed walk attributed.
		dst.str = dst.str[:mark]
		for i := range b.spans {
			s := &b.spans[i]
			s.at = math.MaxUint64
			dst.Symbols[s.sym].File, dst.Symbols[s.sym].Line = Str{}, 0
		}
	}
}

// walkLines attributes every line range of .debug_line, size bytes long.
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
			if r.Line != 0 {
				b.attribute(dst, r)
			}
		}
		if err := b.unit.Err(); err != nil {
			return err
		}
		off = next
	}
	return nil
}

// attribute gives r's position to each symbol r overlaps that no lower range
// has given one.
func (b *Builder) attribute(dst *Analysis, r xdwarf.LineRange) {
	// First span that could reach r.Start. Spans are sorted by start, which
	// leaves their ends unordered; their running maximum is ordered, and once
	// it passes r.Start every span reaching it lies at or after that point.
	lo, hi := 0, len(b.spans)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if b.maxEnd[mid] > r.Start {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	for i := lo; i < len(b.spans) && b.spans[i].start < r.End; i++ {
		s := &b.spans[i]
		if s.end <= r.Start || r.Start >= s.at {
			continue
		}
		file, ok := b.fileName(dst, r.File)
		if !ok {
			return // A file outside the unit's table: leave these bytes unattributed.
		}
		s.at = r.Start
		sym := &dst.Symbols[s.sym]
		sym.File, sym.Line = file, r.Line
	}
}

// fileName returns the name of the current unit's file idx, cleaned and with
// the source root trimmed, appending it to the arena the first time the unit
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
	name := trimRoot(xdwarf.CleanPathBytes(dst.str[off:]), b.SourceRoot)
	dst.str = dst.str[:off+copy(dst.str[off:], name)]
	s := dst.strFrom(off)
	if memo < uint64(len(b.files)) {
		b.files[memo] = fileRef{s: s, set: true}
	}
	return s, true
}

// trimRoot returns name relative to root when it lies beneath it.
func trimRoot(name []byte, root string) []byte {
	if root == "" {
		return name
	}
	for len(root) > 0 && root[len(root)-1] == '/' {
		root = root[:len(root)-1] // "/" becomes "", which every absolute path lies beneath.
	}
	if len(name) <= len(root)+1 || name[len(root)] != '/' || string(name[:len(root)]) != root {
		return name
	}
	return name[len(root)+1:]
}

package footprint

import (
	"bytes"
	"cmp"
	"slices"
	"strconv"

	"github.com/soypat/tinyboot/build/xelf"
	"github.com/soypat/tinyboot/build/xobj"
)

// Kind is the granularity at which a [Profile] attributes a binary's bytes.
// Kinds form a rough hierarchy: a segment contains sections, a section
// contains symbols, and symbols roll up into packages or, through the line
// table, source files and lines.
type Kind uint8

const (
	KindSegment Kind = iota // segment
	KindSection             // section
	KindSymbol              // symbol
	KindPackage             // package
	KindFile                // file
	KindLine                // line
)

var kindNames = [...]string{
	KindSegment: "segment",
	KindSection: "section",
	KindSymbol:  "symbol",
	KindPackage: "package",
	KindFile:    "file",
	KindLine:    "line",
}

func (k Kind) String() string {
	if int(k) >= len(kindNames) {
		return "Kind(" + strconv.Itoa(int(k)) + ")"
	}
	return kindNames[k]
}

// ParseKind returns the Kind named s, as [Kind.String] names it.
func ParseKind(s string) (Kind, error) {
	for i, name := range kindNames {
		if name == s {
			return Kind(i), nil
		}
	}
	return 0, ErrUnknownKind
}

// Names of the entries that stand for no item of the binary. They are
// bracketed, so no symbol, section or file can be named alike.
var (
	// unattributed holds the bytes of a section that no entry of the
	// profile's kind accounts for: padding, and code no symbol or line
	// covers. With it a profile sums to its sections' sizes.
	unattributed = []byte("[unattributed]")
	// elfHeaders and wasmHeaders hold the bytes a binary spends on its
	// structure, [Analysis.HeaderBytes].
	elfHeaders  = []byte("[elf-headers]")
	wasmHeaders = []byte("[wasm-headers]")
)

// Tile is a symbol's share of its section once the symbols overlapping it
// are resolved: the bytes [Start, Start+Size) it alone accounts for. Weak
// aliases and ifunc pairs share an address, and a section's symbols counted
// as they are would sum past its size.
type Tile struct {
	Sym   int32  // Index into [Analysis.Symbols].
	Start uint64 // In the line table's address space: [Section.LineBase] plus offset.
	Size  uint64 // Zero for a symbol another covers wholly.
}

// sectionSize returns the bytes s counts for: its file bytes, or with mem its
// run-time size. It is negative for a section that occupies no memory, in a
// memory profile.
func sectionSize(s *Section, mem bool) int64 {
	switch {
	case !mem:
		return int64(s.Size)
	case s.Loaded:
		return int64(s.MemSize)
	}
	return -1
}

// Tiles appends the tiles of every symbol of a section with bytes to count,
// section by section and in address order within each. Each symbol takes the
// bytes from its start to its end that no symbol before it took, so
// overlapping symbols count their bytes once: at an address several symbols
// start at, the largest goes first, and among equals the first by name, which
// unlike the symbol table's order a rebuild does not shuffle.
func (a *Analysis) Tiles(dst []Tile, mem bool) []Tile {
	first := len(dst)
	for i := range a.Symbols {
		s := &a.Symbols[i]
		if sec := &a.Sections[s.Sec]; sectionSize(sec, mem) > 0 {
			dst = append(dst, Tile{Sym: int32(i), Start: sec.LineBase + s.Off, Size: s.Size})
		}
	}
	tiles := dst[first:]
	slices.SortFunc(tiles, func(x, y Tile) int {
		sx, sy := &a.Symbols[x.Sym], &a.Symbols[y.Sym]
		if c := cmp.Compare(sx.Sec, sy.Sec); c != 0 {
			return c
		}
		if c := cmp.Compare(x.Start, y.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(y.Size, x.Size); c != 0 {
			return c
		}
		if c := bytes.Compare(a.Bytes(sx.Name), a.Bytes(sy.Name)); c != 0 {
			return c
		}
		return cmp.Compare(x.Sym, y.Sym)
	})
	var cursor uint64
	for i := range tiles {
		t := &tiles[i]
		if i == 0 || a.Symbols[t.Sym].Sec != a.Symbols[tiles[i-1].Sym].Sec {
			cursor = t.Start
		}
		end := t.Start + t.Size
		t.Start = max(t.Start, cursor)
		t.Size = 0
		if end > t.Start {
			t.Size = end - t.Start
			cursor = end
		}
	}
	return dst
}

// Entry is one row of a [Profile]: the bytes it attributes to one item.
type Entry struct {
	// Name names the item, in the Profile's arena: "LOAD[2] r-x" for a
	// segment; the name of a section or symbol; a package path; a source
	// file. "[unattributed]", "[elf-headers]" and "[wasm-headers]" stand for
	// bytes no item accounts for, and package names "[c]" and "[type]" for
	// symbols of no package.
	Name Str
	// Section is the section the item lies in, for a symbol and for the bytes
	// of a section no item accounts for. Empty otherwise.
	Section Str
	Line    uint32 // Source line of a KindLine entry, whose Name is the file.
	Addr    uint64 // A segment's, section's or symbol's address. Zero otherwise.
	Size    int64  // Bytes in the file, or in memory for a memory profile.
}

// Profile is an [Analysis] at one granularity: the binary's bytes attributed
// to its items of one kind, which sum to the binary's size, or with Mem to
// its run-time size. A Profile's tables and arena are reused by the next
// profile into it.
type Profile struct {
	Kind Kind
	Mem  bool
	// Entries are one per item, sorted by Section, then Name, then Line, the
	// identity [Diff] joins two profiles' entries by.
	Entries []Entry
	str     []byte

	// Scratch reused from one profile to the next.
	raw      []rawEntry
	tiles    []Tile
	names    []byte  // Names made up while profiling.
	unmapped []int64 // Per section: bytes of its symbols the line table leaves out.
	rest     []int64 // Per section: bytes no symbol covers.
}

// rawEntry is an Entry before entries of one identity are summed. Its names
// alias the Analysis's arena, the Profile's names, or this package's
// constants, all of which outlive it.
type rawEntry struct {
	name, section []byte
	line          uint32
	addr          uint64
	size          int64
}

// Bytes returns the string s locates in p's arena. The result aliases it.
func (p *Profile) Bytes(s Str) []byte { return p.str[s.off : s.off+s.n : s.off+s.n] }

// Total returns the sum of p's entries: the binary's size, in the file or in
// memory.
func (p *Profile) Total() int64 {
	var n int64
	for i := range p.Entries {
		n += p.Entries[i].Size
	}
	return n
}

// Profile resets dst and fills it with a's bytes at granularity kind, as
// file bytes or, with mem, as bytes of memory, the loaded sections at their
// run-time sizes. A WebAssembly module has no segments, and no memory
// footprint to profile: its linear memory is sized at run time.
//
// The source kinds, file and line, split each symbol's bytes among the lines
// covering it. Bytes no line covers -- data, padding, code without debug
// information -- are left to [unattributed] of their section, so the profile
// still sums to the sections' sizes.
func (a *Analysis) Profile(dst *Profile, kind Kind, mem bool) error {
	dst.Kind, dst.Mem = kind, mem
	dst.Entries, dst.str, dst.raw, dst.names = dst.Entries[:0], dst.str[:0], dst.raw[:0], dst.names[:0]
	if a.Format == xobj.FormatWasm {
		switch {
		case mem:
			return ErrWasmMemory
		case kind == KindSegment:
			return ErrWasmSegment
		}
	}
	switch kind {
	case KindSegment:
		a.segments(dst)
	case KindSection:
		a.sections(dst)
	case KindSymbol, KindPackage:
		a.symbols(dst)
		if kind == KindPackage {
			a.packages(dst)
		}
	case KindFile, KindLine:
		a.sources(dst)
	default:
		return ErrUnknownKind
	}
	dst.sum()
	return nil
}

func (p *Profile) add(name, section []byte, line uint32, addr uint64, size int64) {
	p.raw = append(p.raw, rawEntry{name: name, section: section, line: line, addr: addr, size: size})
}

// segments profiles the PT_LOAD program headers, the view a loader acts on.
// In memory, a segment's bytes past its file contents are its .bss.
func (a *Analysis) segments(p *Profile) {
	for i := range a.Progs {
		ph := &a.Progs[i]
		if ph.Type != xelf.ProgTypeLoad {
			continue
		}
		off := len(p.names)
		p.names = strconv.AppendInt(append(p.names, "LOAD["...), int64(i), 10)
		p.names = appendPerms(append(p.names, "] "...), ph.Flags)
		size := ph.SizeOnFile
		if p.Mem {
			size = ph.Memsz
		}
		p.add(p.names[off:], nil, 0, ph.Vaddr, int64(size))
	}
}

// appendPerms appends segment permissions as an ls-style triad: "r-x".
func appendPerms(dst []byte, f xelf.ProgFlag) []byte {
	perm := func(set xelf.ProgFlag, c byte) byte {
		if f&set != 0 {
			return c
		}
		return '-'
	}
	return append(dst, perm(xelf.ProgFlagR, 'r'), perm(xelf.ProgFlagW, 'w'), perm(xelf.ProgFlagX, 'x'))
}

// sections profiles the sections. In the file, the binary's structure and
// whatever lies between sections are entries too, so the profile sums to the
// file's size. In memory, only loaded sections count, .bss at its run-time
// size.
func (a *Analysis) sections(p *Profile) {
	var covered int64
	for i := range a.Sections {
		s := &a.Sections[i]
		size := sectionSize(s, p.Mem)
		if size < 0 {
			continue
		}
		covered += size
		p.add(a.Bytes(s.Name), nil, 0, s.Addr, size)
	}
	if p.Mem {
		return
	}
	headers := elfHeaders
	if a.Format == xobj.FormatWasm {
		headers = wasmHeaders
	}
	p.add(headers, nil, 0, 0, a.HeaderBytes)
	covered += a.HeaderBytes
	if rest := a.FileSize - covered; rest != 0 {
		p.add(unattributed, nil, 0, 0, rest)
	}
}

// tile fills p.tiles, and p.rest with what of each section they leave.
func (a *Analysis) tile(p *Profile) {
	p.tiles = a.Tiles(p.tiles[:0], p.Mem)
	p.rest = resize(p.rest, len(a.Sections))
	for i := range a.Sections {
		p.rest[i] = max(sectionSize(&a.Sections[i], p.Mem), 0)
	}
	for _, t := range p.tiles {
		p.rest[a.Symbols[t.Sym].Sec] -= int64(t.Size)
	}
}

// addRest adds an [unattributed] entry for each section with bytes in rest.
func (a *Analysis) addRest(p *Profile, rest []int64) {
	for i, n := range rest {
		if n != 0 {
			p.add(unattributed, a.Bytes(a.Sections[i].Name), 0, 0, n)
		}
	}
}

// symbols profiles the symbols, each at its tile's size.
func (a *Analysis) symbols(p *Profile) {
	a.tile(p)
	for _, t := range p.tiles {
		s := &a.Symbols[t.Sym]
		p.add(a.Bytes(s.Name), a.Bytes(a.Sections[s.Sec].Name), 0, t.Start, int64(t.Size))
	}
	a.addRest(p, p.rest)
}

// packages rolls p's symbol entries up by the package each belongs to.
// [unattributed] rolls up into one entry, as do WebAssembly's unnamed items
// of each kind.
func (a *Analysis) packages(p *Profile) {
	for i := range p.raw {
		e := &p.raw[i]
		if a.GcWasm {
			e.name = p.gcWasmPackageOf(e.name)
		} else {
			e.name = p.packageOf(e.name)
		}
		e.section, e.addr = nil, 0
	}
}

// sources profiles source files or lines, splitting each symbol's tile among
// the lines that cover it.
func (a *Analysis) sources(p *Profile) {
	a.tile(p)
	byLine := p.Kind == KindLine
	p.unmapped = resize(p.unmapped, len(a.Sections))
	clear(p.unmapped)
	for _, t := range p.tiles {
		if t.Size == 0 {
			continue
		}
		s := &a.Symbols[t.Sym]
		if !a.Sections[s.Sec].InLines || s.Untyped {
			// Not in the line table's address space, or an address that says
			// nothing of what lies there: a line covering it would be unrelated
			// code's.
			p.unmapped[s.Sec] += int64(t.Size)
			continue
		}
		start, end := t.Start, t.Start+t.Size
		var covered int64
		for j := a.firstLine(start); j < len(a.Lines) && a.Lines[j].Start < end; j++ {
			l := &a.Lines[j]
			lo, hi := max(l.Start, start), min(l.End, end)
			if hi <= lo {
				continue
			}
			var line uint32
			if byLine {
				line = l.Line
			}
			n := int64(hi - lo)
			covered += n
			// Consecutive lines of one file make one entry already.
			if last := len(p.raw) - 1; last >= 0 && p.raw[last].line == line &&
				bytes.Equal(p.raw[last].name, a.Bytes(l.File)) {
				p.raw[last].size += n
				continue
			}
			p.add(a.Bytes(l.File), nil, line, 0, n)
		}
		if rest := int64(t.Size) - covered; rest > 0 {
			p.unmapped[s.Sec] += rest
		}
	}
	for i := range p.rest {
		p.rest[i] += p.unmapped[i]
	}
	a.addRest(p, p.rest)
}

// compareIdentity orders entries by section, then name, then line.
func compareIdentity(xsec, xname []byte, xline uint32, ysec, yname []byte, yline uint32) int {
	if c := bytes.Compare(xsec, ysec); c != 0 {
		return c
	}
	if c := bytes.Compare(xname, yname); c != 0 {
		return c
	}
	return cmp.Compare(xline, yline)
}

// sum turns p.raw into p.Entries, one per identity, sizes summed: a binary may
// hold two symbols of one name in one section, as file-local C functions.
func (p *Profile) sum() {
	slices.SortStableFunc(p.raw, func(x, y rawEntry) int {
		return compareIdentity(x.section, x.name, x.line, y.section, y.name, y.line)
	})
	for i := range p.raw {
		r := &p.raw[i]
		if i > 0 {
			if q := &p.raw[i-1]; compareIdentity(q.section, q.name, q.line, r.section, r.name, r.line) == 0 {
				p.Entries[len(p.Entries)-1].Size += r.size
				continue
			}
		}
		e := Entry{Line: r.line, Addr: r.addr, Size: r.size, Name: p.appendStr(r.name)}
		if n := len(p.Entries); n > 0 && bytes.Equal(r.section, p.Bytes(p.Entries[n-1].Section)) {
			e.Section = p.Entries[n-1].Section
		} else {
			e.Section = p.appendStr(r.section)
		}
		p.Entries = append(p.Entries, e)
	}
}

func (p *Profile) appendStr(s []byte) Str {
	off := len(p.str)
	p.str = append(p.str, s...)
	return Str{off: uint32(off), n: uint32(len(s))}
}

// Change pairs an item's entries in two profiles: indices into each one's
// Entries, -1 for the profile the item is absent from.
type Change struct{ Base, Head int32 }

// Diff appends a Change for every item of base or head, in identity order.
// Entries are matched by section, name and line; an address is no part of
// an item's identity, since code moves between builds without changing.
func Diff(dst []Change, base, head *Profile) []Change {
	i, j := 0, 0
	for i < len(base.Entries) || j < len(head.Entries) {
		c := 1 // Only base entries left.
		switch {
		case i == len(base.Entries):
			c = -1
		case j < len(head.Entries):
			b, h := &base.Entries[i], &head.Entries[j]
			c = compareIdentity(head.Bytes(h.Section), head.Bytes(h.Name), h.Line,
				base.Bytes(b.Section), base.Bytes(b.Name), b.Line)
		}
		switch {
		case c < 0:
			dst = append(dst, Change{Base: -1, Head: int32(j)})
			j++
		case c > 0:
			dst = append(dst, Change{Base: int32(i), Head: -1})
			i++
		default:
			dst = append(dst, Change{Base: int32(i), Head: int32(j)})
			i++
			j++
		}
	}
	return dst
}

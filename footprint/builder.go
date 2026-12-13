package footprint

import (
	"bytes"
	"io"
	"slices"
	"strconv"

	"github.com/soypat/archive/zlib"
	"github.com/soypat/tinyboot/build/elfutil"
	"github.com/soypat/tinyboot/build/xdwarf"
	"github.com/soypat/tinyboot/build/xelf"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
	"github.com/soypat/tinyboot/build/xwasm"
)

// Builder analyzes binaries into an [Analysis]. Its decoders and scratch
// buffers are kept between calls, so a Builder analyzing binary after binary
// allocates only while they grow to fit the largest it has read. The zero
// Builder is ready to use. A Builder is not safe for concurrent use.
type Builder struct {
	// Zlib inflates DWARF the toolchain compressed, as Go's gc toolchain does
	// by default; TinyGo does not. It must already be configured. Left nil, a
	// binary with compressed DWARF gets no source positions, and
	// [Builder.LinesErr] reports [elfutil.ErrNoZlib].
	Zlib *zlib.Reader
	// SourceRoot is the repository the binary was built from. Source paths
	// beneath it are named relative to it, "internal/jsonx/jsonx.go", so a
	// report names a file the same on every machine that builds it.
	SourceRoot string
	// GoRoots are Go installations, such as GOROOT and TinyGo's TINYGOROOT.
	// Source paths beneath their src directories are named by import path,
	// "encoding/json/encode.go", as Go's -trimpath names them, and others
	// beneath them relative to them, "lib/picolibc/newlib/libc/string/memcpy.c",
	// as for the C libraries TinyGo builds. So are those
	// beneath the copy of GOROOT TinyGo assembles in its cache, whose name
	// changes with every release.
	GoRoots []string
	// ModCache is GOMODCACHE. Source paths beneath it are named by module
	// path without the module's version,
	// "github.com/soypat/tinyboot/build/xelf/file.go", so that upgrading a
	// dependency changes the files it changes rather than renaming them all.
	// A relative path naming a version, as -trimpath writes them, loses it
	// too. Where roots nest, the deepest holding a path names it.
	ModCache string
	// NoLines skips source attribution.
	NoLines bool

	obj      xobj.File
	dwarf    elfutil.DWARFReaders
	lines    xdwarf.Sections
	unit     xdwarf.LineUnit
	aux      []byte
	secmap   []int32   // Binary section index -> Analysis.Sections index, or -1.
	files    []fileRef // Current unit's file index - FileBase -> arena name.
	scratch  []byte    // A section's contents, read to classify the module or name its toolchain.
	linesErr error
}

type fileRef struct {
	s   Str
	set bool
}

// Analyze resets dst and fills it with the footprint of the binary in bin, an
// ELF binary or a WebAssembly module size bytes long.
//
// Regions come from layout, a linker script on which [xld.Script.Resolve] has
// succeeded. A loaded section none of them holds -- or every section, when
// layout is nil -- is placed in a region inferred from the PT_LOAD segment
// holding it, as the membrowse tool does. A WebAssembly module has no address
// space to place its sections in, and gets one inferred region for its code
// and one for its data.
//
// Source attribution failing is not an error: the analysis is complete but for
// source positions, and [Builder.LinesErr] says why.
func (b *Builder) Analyze(dst *Analysis, bin io.ReaderAt, size int64, layout *xld.Script) error {
	dst.Reset()
	b.linesErr = nil
	if err := b.obj.Read(bin); err != nil {
		return err
	}
	dst.Format = b.obj.Format()
	dst.FileSize = size
	dst.HeaderBytes = b.obj.HeaderBytes()
	if w, ok := b.obj.Wasm(); ok {
		dst.GcWasm = b.isGcWasm(w)
	}
	elf, isELF := b.obj.ELF()
	if isELF {
		hdr := elf.Header()
		dst.Machine, dst.FileType, dst.Entry = hdr.Machine, hdr.Type, hdr.Entry
		for i := range elf.NumProgs() {
			p, err := elf.Prog(i)
			if err != nil {
				return err
			}
			dst.Progs = append(dst.Progs, p.ProgHeader())
		}
		b.readToolchain(dst)
	}
	if isELF && layout != nil {
		for i := range layout.NumRegions() {
			off := len(dst.str)
			dst.str = append(dst.str, layout.RegionName(i)...)
			dst.Regions = append(dst.Regions, Region{Region: layout.Region(i), Name: dst.strFrom(off)})
		}
	}
	if err := b.addSections(dst); err != nil {
		return err
	}
	if !slices.ContainsFunc(dst.Sections, func(s Section) bool { return s.Resident }) {
		return ErrNoLoadedSections
	}
	if isELF {
		b.place(dst)
	} else {
		b.placeWasm(dst)
	}
	if err := b.addSymbols(dst); err != nil {
		return err
	}
	if !b.NoLines {
		b.linesErr = b.readLines(dst)
	}
	return nil
}

// LinesErr reports why the last [Builder.Analyze] left some or all symbols
// without a source position, or nil if it attributed every one the line table
// covers. A binary built without debug information reports
// build.ErrNoDebugLine.
func (b *Builder) LinesErr() error { return b.linesErr }

// File returns the decoder holding the last binary analyzed, for what an
// [Analysis] leaves out.
func (b *Builder) File() *xobj.File { return &b.obj }

// addSections appends the binary's sections, marking those that occupy
// memory: the loaded sections of an ELF binary, the code and data of a
// WebAssembly module.
func (b *Builder) addSections(dst *Analysis) error {
	isWasm := b.obj.Format() == xobj.FormatWasm
	b.secmap = resize(b.secmap, b.obj.NumSections())
	for i := range b.secmap {
		b.secmap[i] = -1
	}
	var err error
	for sec := range b.obj.Sections {
		if sec.Index < 0 || sec.Index >= len(b.secmap) {
			continue
		}
		var name Str
		name, err = b.readName(dst, sec.Index, xobj.Symbol{})
		if err != nil {
			break
		}
		b.secmap[sec.Index] = int32(len(dst.Sections))
		dst.Sections = append(dst.Sections, Section{
			Section:  sec,
			Name:     name,
			Resident: sec.Loaded || isWasm && (sec.Class == xobj.ClassCode || sec.Class == xobj.ClassData),
			Region:   -1, LoadRegion: -1,
		})
	}
	if err == nil {
		err = b.obj.Err()
	}
	return err
}

// readName reads a section's name, or sym's when section is negative,
// straight into dst's arena. Names are tried against the arena's spare
// capacity first, and their length asked for only when it is too short, which
// soon stops happening as the arena grows.
func (b *Builder) readName(dst *Analysis, section int, sym xobj.Symbol) (Str, error) {
	off := len(dst.str)
	for range 2 {
		var n int
		var err error
		spare := dst.str[off:cap(dst.str)]
		if section >= 0 {
			n, err = b.obj.ReadSectionName(spare, section)
		} else {
			n, err = b.obj.ReadSymbolName(spare, sym)
		}
		if err == io.ErrShortBuffer {
			if section >= 0 {
				n, err = b.obj.SectionNameLen(section)
			} else {
				n, err = b.obj.SymbolNameLen(sym)
			}
			if err != nil {
				return Str{}, err
			}
			dst.str = slices.Grow(dst.str, n)
			continue
		}
		if err != nil {
			return Str{}, err
		}
		dst.str = dst.str[:off+n]
		return dst.strFrom(off), nil
	}
	return Str{}, io.ErrShortBuffer
}

// place puts each section in the smallest region holding its address, and a
// section loaded from elsewhere also in the smallest holding its load address.
// Sections no region holds get regions inferred from their PT_LOAD segments.
func (b *Builder) place(dst *Analysis) {
	declared := len(dst.Regions)
	for i := range dst.Sections {
		s := &dst.Sections[i]
		if !s.Resident {
			continue
		}
		s.Region = smallestRegion(dst.Regions, s.Addr)
		if s.Region < 0 {
			s.Region = b.inferRegion(dst, s.Addr)
		}
		if s.Size > 0 && s.LMA != s.Addr {
			s.LoadRegion = smallestRegion(dst.Regions, s.LMA)
		}
		if s.Region >= 0 {
			dst.Regions[s.Region].Used += s.MemSize
		}
		if s.LoadRegion >= 0 {
			dst.Regions[s.LoadRegion].Used += s.Size
		}
	}
	b.nameInferred(dst, declared)
}

func smallestRegion(regions []Region, addr uint64) int32 {
	best := int32(-1)
	for i := range regions {
		r := &regions[i]
		if r.Contains(addr) && (best < 0 || r.Length < regions[best].Length) {
			best = int32(i)
		}
	}
	return best
}

// inferRegion adds a region spanning the PT_LOAD segment that holds addr, and
// returns its index, or -1 if no segment holds it.
func (b *Builder) inferRegion(dst *Analysis, addr uint64) int32 {
	for _, p := range dst.Progs {
		if p.Type != xelf.ProgTypeLoad || addr < p.Vaddr || addr-p.Vaddr >= p.Memsz {
			continue
		}
		attr := xld.AttrR
		if p.Flags&xelf.ProgFlagW != 0 {
			attr |= xld.AttrW
		}
		if p.Flags&xelf.ProgFlagX != 0 {
			attr |= xld.AttrX
		}
		dst.Regions = append(dst.Regions, Region{
			Region:   xld.Region{Origin: p.Vaddr, Length: p.Memsz, Attr: attr},
			Inferred: true,
		})
		return int32(len(dst.Regions) - 1)
	}
	return -1
}

// nameInferred names the regions from index first on as membrowse does:
// "Flash (inferred)" or "RAM (inferred)", followed by the region's address when
// there is more than one of its kind.
func (b *Builder) nameInferred(dst *Analysis, first int) {
	var flash, ram int
	for _, r := range dst.Regions[first:] {
		if r.Attr&xld.AttrW != 0 {
			ram++
		} else {
			flash++
		}
	}
	for i := first; i < len(dst.Regions); i++ {
		r := &dst.Regions[i]
		kind, n := "Flash", flash
		if r.Attr&xld.AttrW != 0 {
			kind, n = "RAM", ram
		}
		off := len(dst.str)
		dst.str = append(dst.str, kind...)
		dst.str = append(dst.str, " (inferred)"...)
		if n > 1 {
			dst.str = appendHexAddr(append(dst.str, " @"...), r.Origin)
		}
		r.Name = dst.strFrom(off)
	}
}

// placeWasm gives a WebAssembly module's code and data a region each, named
// for the section and as large as its contents.
func (b *Builder) placeWasm(dst *Analysis) {
	for i := range dst.Sections {
		s := &dst.Sections[i]
		if !s.Resident {
			continue
		}
		attr := xld.AttrR | xld.AttrX
		if s.Class == xobj.ClassData {
			attr = xld.AttrR | xld.AttrW
		}
		s.Region = int32(len(dst.Regions))
		dst.Regions = append(dst.Regions, Region{
			Region:   xld.Region{Length: s.Size, Attr: attr},
			Name:     s.Name,
			Used:     s.Size,
			Inferred: true,
		})
	}
}

// addSymbols appends the binary's symbols that lie in a section of dst.
func (b *Builder) addSymbols(dst *Analysis) error {
	var err error
	for sym := range b.obj.Symbols {
		if sym.Section < 0 || sym.Section >= len(b.secmap) || b.secmap[sym.Section] < 0 {
			continue
		}
		var name Str
		name, err = b.readName(dst, -1, sym)
		if err != nil {
			break
		}
		if name.n == 0 {
			// A WebAssembly item its name section leaves unnamed: name it for
			// its index space, as bindiff does.
			kind := "[data "
			if sym.Func {
				kind = "[func "
			}
			off := len(dst.str)
			dst.str = append(dst.str, kind...)
			dst.str = append(strconv.AppendInt(dst.str, int64(sym.Index), 10), ']')
			name = dst.strFrom(off)
		}
		sec := b.secmap[sym.Section]
		dst.Symbols = append(dst.Symbols, Symbol{
			Symbol: sym,
			Name:   name,
			Addr:   dst.Sections[sec].Addr + sym.Off,
			Sec:    sec,
		})
	}
	if err == nil {
		err = b.obj.Err()
	}
	return err
}

// isGcWasm reports whether w was built by Go's gc toolchain rather than
// TinyGo. The gc linker writes a go:buildid section when it has a build ID,
// and names itself in the producers section.
func (b *Builder) isGcWasm(w *xwasm.File) bool {
	if _, err := w.SectionByName("go:buildid"); err == nil {
		return true
	}
	s, err := w.SectionByName("producers")
	if err != nil || s.Size() > 4096 {
		return false
	}
	b.scratch, err = s.AppendData(b.scratch[:0])
	return err == nil && bytes.Contains(b.scratch, []byte("Go cmd/compile"))
}

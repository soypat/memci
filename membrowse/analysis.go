package membrowse

import (
	"bytes"
	"slices"
	"strconv"

	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/tinyboot/build/xelf"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

// Str locates a string in an [Analysis]'s byte arena. [Analysis.Bytes] returns
// it, for as long as the Analysis is neither reset nor analyzed into again.
// The zero Str is the empty string.
type Str struct{ off, n uint32 }

// Len returns the string's length in bytes.
func (s Str) Len() int { return int(s.n) }

// Region is one memory region: a MEMORY entry of the linker script, or one
// inferred from a program header when the script places no region there.
type Region struct {
	xld.Region // Origin and Length (the portal's limit_size); Attr and NotAttr give its type.
	Name       Str
	// Used is the sum of the sizes of the sections placed in the region: by
	// run-time address, and by load address for a section whose bytes are
	// copied from here at startup.
	Used uint64
	// Inferred marks a region read from a PT_LOAD segment, or a WebAssembly
	// section, rather than declared. Its type is "FLASH" or "RAM", where a
	// declared region's is its attributes.
	Inferred bool
}

// Free returns the bytes left in the region, negative when it overflows.
func (r *Region) Free() int64 { return int64(r.Length) - int64(r.Used) }

// Utilization returns the percentage of the region in use, or 0 for a region
// of no length.
func (r *Region) Utilization() float64 {
	if r.Length == 0 {
		return 0
	}
	return float64(r.Used) / float64(r.Length) * 100
}

// Section is a section occupying memory at run time.
type Section struct {
	xobj.Section // Class, Addr, MemSize; Size and LMA for its load image.
	Name         Str
	// Region indexes [Analysis.Regions] with the region holding Addr, or is -1.
	Region int32
	// LoadRegion indexes the region holding the section's load image at LMA:
	// set only for a section with file bytes loaded somewhere other than Addr,
	// like .data. Otherwise -1.
	LoadRegion int32
}

// Kind returns the portal's section type: "code", "data" (written at run time,
// .bss included) or "rodata".
func (s *Section) Kind() string {
	switch s.Class {
	case xobj.ClassCode:
		return "code"
	case xobj.ClassData, xobj.ClassBSS:
		return "data"
	}
	return "rodata"
}

// Symbol is a function or data object of a section in [Analysis.Sections].
type Symbol struct {
	// The binary's view of the symbol: Off and Size within its section, Func,
	// Bind. Index and Section number it within the binary analyzed; its name
	// locator is only valid while the [Builder] holds that binary, which is why
	// Name is copied.
	xobj.Symbol
	Name Str
	// Addr is the symbol's run-time address: its section's address plus Off.
	// The low bit an ARM Thumb function's ELF value carries is not part of it;
	// [Symbol.Value] has it.
	Addr uint64
	Sec  int32 // Index into [Analysis.Sections].
	// File and Line give where the symbol is defined, when the line table
	// covers it: the source position of its lowest address. File is empty and
	// Line zero otherwise.
	File Str
	Line uint32
}

// Value is the symbol's value as its ELF symbol table records it, which a
// report gives as its address: Addr, plus 1 for an ARM Thumb function.
func (s *Symbol) Value() uint64 {
	if s.Thumb {
		return s.Addr | 1
	}
	return s.Addr
}

// Analysis is one binary's memory footprint: the portal's memory_analysis.
// Build one with a [Builder]. Its tables and arena are reused by the next
// analysis into it, so analyzing a binary into an Analysis that already held a
// similar one allocates nothing.
type Analysis struct {
	Format    xobj.Format
	Machine   xelf.Machine // ELF only.
	FileType  xelf.Type    // ELF only.
	Entry     uint64       // ELF only.
	Toolchain Str          // Empty unless set by [Analysis.SetToolchain].
	Regions   []Region
	Sections  []Section // In binary order.
	Symbols   []Symbol  // In binary order.
	Progs     []xelf.ProgHeader
	str       []byte // Arena every Str refers into.
}

// Reset empties a, keeping the memory its tables and arena hold.
func (a *Analysis) Reset() {
	*a = Analysis{
		Regions:  a.Regions[:0],
		Sections: a.Sections[:0],
		Symbols:  a.Symbols[:0],
		Progs:    a.Progs[:0],
		str:      a.str[:0],
	}
}

// Bytes returns the string s locates. The result aliases a's arena.
func (a *Analysis) Bytes(s Str) []byte { return a.str[s.off : s.off+s.n : s.off+s.n] }

// SetToolchain records the toolchain that built the binary, such as
// "tinygo-0.40.0".
func (a *Analysis) SetToolchain(s string) { a.Toolchain = a.appendStr(s) }

func (a *Analysis) appendStr(s string) Str {
	off := len(a.str)
	a.str = append(a.str, s...)
	return Str{off: uint32(off), n: uint32(len(s))}
}

// strFrom returns the Str for the arena bytes from off to the end.
func (a *Analysis) strFrom(off int) Str {
	return Str{off: uint32(off), n: uint32(len(a.str) - off)}
}

// Equal reports whether a and b describe the same footprint: whether their
// encodings, as [Analysis.AppendJSON] writes them, are equal. Two builds of a
// commit and its parent that are Equal let the report say identical and leave
// the analysis out.
func (a *Analysis) Equal(b *Analysis) bool {
	if a.Format != b.Format || a.Machine != b.Machine || a.FileType != b.FileType ||
		a.Entry != b.Entry || !bytes.Equal(a.Bytes(a.Toolchain), b.Bytes(b.Toolchain)) ||
		len(a.Regions) != len(b.Regions) || len(a.Sections) != len(b.Sections) ||
		len(a.Symbols) != len(b.Symbols) || !slices.Equal(a.Progs, b.Progs) {
		return false
	}
	for i := range a.Regions {
		r, s := &a.Regions[i], &b.Regions[i]
		if r.Region != s.Region || r.Used != s.Used || r.Inferred != s.Inferred ||
			!bytes.Equal(a.Bytes(r.Name), b.Bytes(s.Name)) {
			return false
		}
	}
	for i := range a.Sections {
		r, s := &a.Sections[i], &b.Sections[i]
		if r.Class != s.Class || r.Addr != s.Addr || r.MemSize != s.MemSize ||
			r.Size != s.Size || r.LMA != s.LMA || r.Region != s.Region ||
			r.LoadRegion != s.LoadRegion || !bytes.Equal(a.Bytes(r.Name), b.Bytes(s.Name)) {
			return false
		}
	}
	for i := range a.Symbols {
		r, s := &a.Symbols[i], &b.Symbols[i]
		if r.Addr != s.Addr || r.Size != s.Size || r.Func != s.Func || r.Untyped != s.Untyped ||
			r.Thumb != s.Thumb || r.Bind != s.Bind ||
			r.Sec != s.Sec || r.Line != s.Line ||
			!bytes.Equal(a.Bytes(r.Name), b.Bytes(s.Name)) ||
			!bytes.Equal(a.Bytes(r.File), b.Bytes(s.File)) {
			return false
		}
	}
	return true
}

// AppendJSON appends the memory_analysis object of an upload.
func (a *Analysis) AppendJSON(dst []byte) []byte {
	var w jsonx.Writer
	w.Reset(dst)
	a.write(&w)
	return w.B
}

func (a *Analysis) write(w *jsonx.Writer) {
	var buf [64]byte
	isELF := a.Format == xobj.FormatELF
	w.BeginObject()
	w.Key("architecture")
	if isELF {
		w.Bytes(appendArch(buf[:0], a.Machine))
	} else {
		w.String("WebAssembly")
	}
	if a.Toolchain.n > 0 {
		w.Key("toolchain")
		w.Bytes(a.Bytes(a.Toolchain))
	}
	if isELF {
		w.Key("entry_point")
		w.Uint(a.Entry)
		w.Key("file_type")
		w.Bytes(appendFileType(buf[:0], a.FileType))
		w.Key("machine")
		w.Bytes(appendMachine(buf[:0], a.Machine))
	}

	w.Key("memory_layout")
	w.BeginObject()
	for i := range a.Regions {
		r := &a.Regions[i]
		w.KeyBytes(a.Bytes(r.Name))
		w.BeginObject()
		w.Key("address")
		w.Uint(r.Origin)
		w.Key("limit_size")
		w.Uint(r.Length)
		w.Key("used_size")
		w.Uint(r.Used)
		w.Key("free_size")
		w.Int(r.Free())
		w.Key("utilization_percent")
		w.Float(r.Utilization())
		w.Key("type")
		switch {
		case !r.Inferred:
			w.Bytes(appendRegionType(buf[:0], r.Region))
		case r.Attr&xld.AttrW != 0:
			w.String("RAM")
		default:
			w.String("FLASH")
		}
		w.Key("sections")
		w.BeginArray()
		for j := range a.Sections {
			s := &a.Sections[j]
			if int(s.Region) == i {
				a.writeSection(w, s, s.Addr, s.MemSize)
			}
			if int(s.LoadRegion) == i {
				a.writeSection(w, s, s.LMA, s.Size)
			}
		}
		w.EndArray()
		w.EndObject()
	}
	w.EndObject()

	w.Key("symbols")
	w.BeginArray()
	for i := range a.Symbols {
		s := &a.Symbols[i]
		w.BeginObject()
		w.Key("name")
		w.Bytes(a.Bytes(s.Name))
		w.Key("address")
		w.Uint(s.Value())
		w.Key("size")
		w.Uint(s.Size)
		w.Key("type")
		w.String(symTypeName(&s.Symbol))
		w.Key("binding")
		w.String(bindName(s.Bind))
		w.Key("section")
		w.Bytes(a.Bytes(a.Sections[s.Sec].Name))
		w.Key("source_file")
		w.Bytes(a.Bytes(s.File))
		w.Key("source_line")
		w.Uint(uint64(s.Line))
		w.EndObject()
	}
	w.EndArray()

	w.Key("program_headers")
	w.BeginArray()
	for i := range a.Progs {
		p := &a.Progs[i]
		w.BeginObject()
		w.Key("type")
		w.Bytes(appendProgType(buf[:0], p.Type, a.Machine))
		w.Key("offset")
		w.Uint(p.Off)
		w.Key("virt_addr")
		w.Uint(p.Vaddr)
		w.Key("phys_addr")
		w.Uint(p.Paddr)
		w.Key("file_size")
		w.Uint(p.SizeOnFile)
		w.Key("mem_size")
		w.Uint(p.Memsz)
		w.Key("flags")
		w.Bytes(appendProgFlags(buf[:0], p.Flags))
		w.Key("align")
		w.Uint(p.Align)
		w.EndObject()
	}
	w.EndArray()
	w.EndObject()
}

func (a *Analysis) writeSection(w *jsonx.Writer, s *Section, addr, size uint64) {
	w.BeginObject()
	w.Key("name")
	w.Bytes(a.Bytes(s.Name))
	w.Key("address")
	w.Uint(addr)
	w.Key("size")
	w.Uint(size)
	w.Key("type")
	w.String(s.Kind())
	w.EndObject()
}

// appendHexAddr appends "0x" and addr in hexadecimal.
func appendHexAddr(dst []byte, addr uint64) []byte {
	return strconv.AppendUint(append(dst, "0x"...), addr, 16)
}

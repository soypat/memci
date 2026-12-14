package footprint

import (
	"slices"
	"strconv"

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
	xld.Region // Origin, Length, and the attributes it accepts.
	Name       Str
	// Used is the sum of the sizes of the sections placed in the region: by
	// run-time address, and by load address for a section whose bytes are
	// copied from here at startup.
	Used uint64
	// Inferred marks a region read from a PT_LOAD segment, or a WebAssembly
	// section, rather than declared. Attr is then the segment's permissions.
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

// Section is a section of the binary.
type Section struct {
	xobj.Section // Class, Addr, MemSize; Size and LMA for its load image.
	Name         Str
	// Resident marks a section occupying memory at run time: a loaded ELF
	// section, or a WebAssembly module's code or data. Only these are placed
	// in regions.
	Resident bool
	// Region indexes [Analysis.Regions] with the region holding Addr, or is -1.
	Region int32
	// LoadRegion indexes the region holding the section's load image at LMA:
	// set only for a section with file bytes loaded somewhere other than Addr,
	// like .data. Otherwise -1.
	LoadRegion int32
}

// Symbol is a function or data object of a section in [Analysis.Sections],
// or an untyped ELF symbol naming an address in one.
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
	// covers it: the source position of its lowest address, from
	// [Analysis.Lines]. File is empty and Line zero otherwise, and always for
	// an untyped symbol, which says nothing of what lies at its address.
	File Str
	Line uint32
}

// Line is a run of addresses the DWARF line table gives one source position.
type Line struct {
	// Start and End bound the run, [Start, End), in the line table's address
	// space: a section's bytes lie there at [Section.LineBase] plus their offset.
	Start, End uint64
	File       Str // Named as [Builder.SourceRoot] and its siblings say.
	Line       uint32
	Column     uint32
}

// Value is the symbol's value as its ELF symbol table records it, which a
// report gives as its address: Addr, plus 1 for an ARM Thumb function.
func (s *Symbol) Value() uint64 {
	if s.Thumb {
		return s.Addr | 1
	}
	return s.Addr
}

// Analysis is one binary's memory footprint.
// Build one with a [Builder]. Its tables and arena are reused by the next
// analysis into it, so analyzing a binary into an Analysis that already held a
// similar one allocates nothing.
type Analysis struct {
	Format   xobj.Format
	Machine  xelf.Machine // ELF only.
	FileType xelf.Type    // ELF only.
	Entry    uint64       // ELF only.
	// Toolchain names what built an ELF binary, "tinygo-0.45.0" or
	// "go-1.26.0", when [Builder.Analyze] finds it recorded, or as
	// [Analysis.SetToolchain] sets it.
	Toolchain Str
	// FileSize is the binary's size in bytes, and HeaderBytes those it spends
	// on structure rather than section contents: for ELF its file header and
	// header tables, for WebAssembly its preamble and section framing.
	FileSize    int64
	HeaderBytes int64
	// GcWasm marks a WebAssembly module built by Go's gc toolchain, whose
	// linker mangles the package paths in its names.
	GcWasm   bool
	Regions  []Region
	Sections []Section // Every section, in binary order.
	Symbols  []Symbol  // In binary order.
	Progs    []xelf.ProgHeader
	// Lines is the line table, sorted by Start; equal starts keep the table's
	// order. Empty when [Builder.NoLines] is set or the binary has none.
	Lines   []Line
	lineMax []uint64 // lineMax[i] is the largest End of Lines[:i+1].
	str     []byte   // Arena every Str refers into.
}

// Reset empties a, keeping the memory its tables and arena hold.
func (a *Analysis) Reset() {
	*a = Analysis{
		Regions:  a.Regions[:0],
		Sections: a.Sections[:0],
		Symbols:  a.Symbols[:0],
		Progs:    a.Progs[:0],
		Lines:    a.Lines[:0],
		lineMax:  a.lineMax[:0],
		str:      a.str[:0],
	}
}

// Bytes returns the string s locates. The result aliases a's arena.
func (a *Analysis) Bytes(s Str) []byte { return a.str[s.off : s.off+s.n : s.off+s.n] }

// OmitRegion removes the declared region named name from a placed analysis,
// along with what it holds: a section placed nowhere else is then no longer
// [Section.Resident], so a report lists neither it nor its symbols. A section
// run from the region and loaded from another, or the other way around, keeps
// its other place. It reports whether a declared region had the name.
func (a *Analysis) OmitRegion(name string) bool {
	i := slices.IndexFunc(a.Regions, func(r Region) bool {
		return !r.Inferred && string(a.Bytes(r.Name)) == name
	})
	if i < 0 {
		return false
	}
	a.Regions = slices.Delete(a.Regions, i, i+1)
	omit := func(r *int32) bool {
		if *r == int32(i) {
			*r = -1
			return true
		}
		if *r > int32(i) {
			*r--
		}
		return false
	}
	for j := range a.Sections {
		s := &a.Sections[j]
		run, load := omit(&s.Region), omit(&s.LoadRegion)
		if (run || load) && s.Region < 0 && s.LoadRegion < 0 {
			s.Resident = false
		}
	}
	return true
}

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

// appendHexAddr appends "0x" and addr in hexadecimal.
func appendHexAddr(dst []byte, addr uint64) []byte {
	return strconv.AppendUint(append(dst, "0x"...), addr, 16)
}

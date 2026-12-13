// Package elftest holds what tests of binary analysis check against: tinyboot's
// test binaries, and the standard library's account of an ELF binary.
package elftest

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/soypat/tinyboot/build/xld"
)

// Binaries of tinyboot's own test data, which its module ships; [Tinyboot]
// reads them from wherever the go command finds the module.
const (
	// BlinkyELF is TinyGo's blinky for the nRF52832, linked with
	// targets/nrf52.ld: ARM Thumb code with DWARF 4 line tables, and a .data
	// section loaded from flash.
	BlinkyELF = "testdata/pca10040-blinky.elf"
	TinyWasm  = "testdata/tiny.wasm"
	RelocObj  = "testdata/gz-reloc.o" // A relocatable object: no segments.
)

// NRF52Script is the memory map of TinyGo's targets/nrf52.ld, which BlinkyELF
// was linked with. The script's SECTIONS come from an INCLUDE that declares no
// region, so the map is all an analysis reads from it.
const NRF52Script = `
MEMORY
{
    FLASH_TEXT (rw) : ORIGIN = 0x00000000, LENGTH = 512K /* .text */
    RAM (xrw)       : ORIGIN = 0x20000000, LENGTH = 64K
}

_stack_size = 2K;
`

var tinybootDir = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/soypat/tinyboot").Output()
	if ee, ok := err.(*exec.ExitError); ok {
		err = fmt.Errorf("%w: %s", err, ee.Stderr)
	}
	return strings.TrimSpace(string(out)), err
})

// TinybootPath returns the path of the file at rel in the tinyboot module.
func TinybootPath(t testing.TB, rel string) string {
	t.Helper()
	dir, err := tinybootDir()
	if err != nil {
		t.Fatal("locating tinyboot module:", err)
	}
	return filepath.Join(dir, rel)
}

// Tinyboot returns the contents of the file at rel in the tinyboot module.
func Tinyboot(t testing.TB, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(TinybootPath(t, rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// ParseScript resets sc to the linker script src, with defsyms given as
// --defsym arguments.
func ParseScript(t testing.TB, sc *xld.Script, src string, defsyms ...string) {
	t.Helper()
	sc.Reset(nil)
	for _, d := range defsyms {
		if err := sc.Defsym(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := sc.Parse(strings.NewReader(src)); err != nil {
		t.Fatal(err)
	}
	if err := sc.Resolve(); err != nil {
		t.Fatal(err)
	}
}

// Oracle is the standard library's account of an ELF binary, which analyses
// are checked against.
type Oracle struct {
	F    *elf.File
	Secs []Section // Every section but the null ones, in section order.
	// FUNC, OBJECT and NOTYPE symbols of Secs, in symbol table order, less
	// unsized local NOTYPE ones: assembler labels and ARM mapping symbols.
	Syms []Symbol
}

type Section struct {
	Alloc    bool // SHF_ALLOC: occupies memory at run time.
	Name     string
	Addr     uint64
	MemSize  uint64 // sh_size.
	FileSize uint64 // Bytes in the file: 0 for NOBITS.
	LMA      uint64
	Kind     string // "code", "data" or "rodata".
}

type Symbol struct {
	Name       string
	Addr, Size uint64
	Value      uint64 // st_value: Addr, but with the Thumb bit of an ARM Thumb function.
	Type       elf.SymType
	Bind       elf.SymBind
	Sec        string
	Alloc      bool // Its section's.
}

// NewOracle reads bin with debug/elf.
func NewOracle(t testing.TB, bin []byte) *Oracle {
	t.Helper()
	f, err := elf.NewFile(bytes.NewReader(bin))
	if err != nil {
		t.Fatal(err)
	}
	o := &Oracle{F: f}
	for _, s := range f.Sections {
		if s.Type == elf.SHT_NULL {
			continue
		}
		sec := Section{Name: s.Name, Addr: s.Addr, MemSize: s.Size, FileSize: s.Size, LMA: s.Addr, Kind: "rodata",
			Alloc: s.Flags&elf.SHF_ALLOC != 0}
		switch {
		case s.Type == elf.SHT_NOBITS:
			sec.FileSize, sec.Kind = 0, "data"
		case s.Flags&elf.SHF_EXECINSTR != 0:
			sec.Kind = "code"
		case s.Flags&elf.SHF_WRITE != 0:
			sec.Kind = "data"
		}
		if sec.FileSize > 0 && sec.Alloc {
			// A loader copies the section's bytes from the physical address of
			// the one PT_LOAD holding it.
			var holding []*elf.Prog
			for _, p := range f.Progs {
				if p.Type == elf.PT_LOAD && s.Addr >= p.Vaddr && s.Addr-p.Vaddr < p.Memsz {
					holding = append(holding, p)
				}
			}
			if len(holding) == 1 {
				sec.LMA = holding[0].Paddr + s.Addr - holding[0].Vaddr
			}
		}
		o.Secs = append(o.Secs, sec)
	}
	syms, err := f.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range syms {
		typ, bind := elf.ST_TYPE(s.Info), elf.ST_BIND(s.Info)
		label := typ == elf.STT_NOTYPE && (bind != elf.STB_LOCAL || s.Size > 0)
		if typ != elf.STT_FUNC && typ != elf.STT_OBJECT && !label ||
			s.Section <= elf.SHN_UNDEF || s.Section >= elf.SHN_LORESERVE || int(s.Section) >= len(f.Sections) {
			continue
		}
		sec := f.Sections[s.Section]
		addr := s.Value
		if f.Machine == elf.EM_ARM && typ == elf.STT_FUNC {
			addr &^= 1 // Bit 0 marks a Thumb function.
		}
		o.Syms = append(o.Syms, Symbol{Name: s.Name, Addr: addr, Size: s.Size, Value: s.Value,
			Type: typ, Bind: bind, Sec: sec.Name, Alloc: sec.Flags&elf.SHF_ALLOC != 0})
	}
	return o
}

// LineRange is a run of addresses the line table gives one source position.
type LineRange struct {
	Start, End uint64
	File       string // Absolute: debug/dwarf joins a relative name onto CompDir.
	Line       int
	CompDir    string
}

// Is reports whether a symbol's source position is r's. Before DWARF 5 an
// analysis leaves a name relative to the unit's build directory, CompDir, as
// the line table has it.
func (r *LineRange) Is(file string, line uint32) bool {
	want := path.Clean(r.File)
	if m := tinygoGoroot.FindStringSubmatch(want); m != nil {
		want = m[1] // Named by import path, without TinyGo's cache directory.
	} else if !path.IsAbs(file) {
		file = path.Join(r.CompDir, file)
	}
	return file == want && int(line) == r.Line
}

// tinygoGoroot matches a source path in the GOROOT TinyGo assembles in its
// cache, capturing the import path and file name.
var tinygoGoroot = regexp.MustCompile(`/goroot-[0-9a-f]+/src/(.+)$`)

// LineRanges turns every compile unit's line table rows into ranges: a row
// holds until the next row of its sequence. Rows of line 0 are left out.
func (o *Oracle) LineRanges(t testing.TB) []LineRange {
	t.Helper()
	d, err := o.F.DWARF()
	if err != nil {
		t.Fatal(err)
	}
	var ranges []LineRange
	r := d.Reader()
	for {
		cu, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if cu == nil {
			return ranges
		}
		r.SkipChildren()
		compDir, _ := cu.Val(dwarf.AttrCompDir).(string)
		lr, err := d.LineReader(cu)
		if err != nil {
			t.Fatal(err)
		}
		if lr == nil {
			continue
		}
		var e, prev dwarf.LineEntry
		inSeq := false
		for {
			if err := lr.Next(&e); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if inSeq && e.Address > prev.Address && prev.Line != 0 && prev.File != nil {
				ranges = append(ranges, LineRange{prev.Address, e.Address, prev.File.Name, prev.Line, compDir})
			}
			prev, inSeq = e, !e.EndSequence
		}
	}
}

// FirstPosition returns the position of the lowest range overlapping
// [start, end) and how many distinct positions start there: 0 when no range
// overlaps it.
func FirstPosition(ranges []LineRange, start, end uint64) (first LineRange, n int) {
	for _, r := range ranges {
		switch {
		case r.End <= start || r.Start >= end:
		case n == 0 || r.Start < first.Start:
			first, n = r, 1
		case r.Start == first.Start && (r.File != first.File || r.Line != first.Line):
			n++
		}
	}
	return first, n
}

// Holding returns the smallest region of sc holding addr, or -1.
func Holding(sc *xld.Script, addr uint64) int32 {
	best := int32(-1)
	for i := range sc.NumRegions() {
		r := sc.Region(i)
		if r.Contains(addr) && (best < 0 || r.Length < sc.Region(int(best)).Length) {
			best = int32(i)
		}
	}
	return best
}

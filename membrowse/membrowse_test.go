package membrowse

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soypat/tinyboot/build"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

// The binaries analyzed here are tinyboot's own test data, which its module
// ships; they are read from wherever the go command finds the module.
const (
	// blinkyELF is TinyGo's blinky for the nRF52832, linked with
	// targets/nrf52.ld: ARM Thumb code with DWARF 4 line tables, and a .data
	// section loaded from flash.
	blinkyELF = "testdata/pca10040-blinky.elf"
	tinyWasm  = "testdata/tiny.wasm"
	relocObj  = "testdata/gz-reloc.o" // A relocatable object: no segments.
)

// nrf52Script is the memory map of TinyGo's targets/nrf52.ld, which blinkyELF
// was linked with. The script's SECTIONS come from an INCLUDE that declares no
// region, so the map is all an analysis reads from it.
const nrf52Script = `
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

// tinyboot returns the contents of the file at rel in the tinyboot module.
func tinyboot(t testing.TB, rel string) []byte {
	t.Helper()
	dir, err := tinybootDir()
	if err != nil {
		t.Fatal("locating tinyboot module:", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// parseScript resets sc to the linker script src, with defsyms given as
// --defsym arguments.
func parseScript(t testing.TB, sc *xld.Script, src string, defsyms ...string) {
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

func analyze(t testing.TB, b *Builder, dst *Analysis, bin []byte, layout *xld.Script) {
	t.Helper()
	if err := b.Analyze(dst, bytes.NewReader(bin), layout); err != nil {
		t.Fatal(err)
	}
}

// analyzeBlinky analyzes blinkyELF with its memory map.
func analyzeBlinky(t testing.TB, b *Builder, dst *Analysis) {
	t.Helper()
	var sc xld.Script
	parseScript(t, &sc, nrf52Script)
	analyze(t, b, dst, tinyboot(t, blinkyELF), &sc)
	if err := b.LinesErr(); err != nil {
		t.Fatal("lines:", err)
	}
}

// oracle is the standard library's account of an ELF binary, which analyses
// are checked against.
type oracle struct {
	f    *elf.File
	secs []oSection // Sections occupying memory (SHF_ALLOC), in section order.
	// FUNC, OBJECT and NOTYPE symbols of secs, in symbol table order, less
	// unsized local NOTYPE ones: assembler labels and ARM mapping symbols.
	syms []oSymbol
}

type oSection struct {
	name     string
	addr     uint64
	memSize  uint64 // sh_size.
	fileSize uint64 // Bytes in the file: 0 for NOBITS.
	lma      uint64
	kind     string
}

type oSymbol struct {
	name       string
	addr, size uint64
	value      uint64 // st_value: addr, but with the Thumb bit of an ARM Thumb function.
	typ        elf.SymType
	bind       elf.SymBind
	sec        string
}

func newOracle(t testing.TB, bin []byte) *oracle {
	t.Helper()
	f, err := elf.NewFile(bytes.NewReader(bin))
	if err != nil {
		t.Fatal(err)
	}
	o := &oracle{f: f}
	for _, s := range f.Sections {
		if s.Type == elf.SHT_NULL || s.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		sec := oSection{name: s.Name, addr: s.Addr, memSize: s.Size, fileSize: s.Size, lma: s.Addr, kind: "rodata"}
		switch {
		case s.Type == elf.SHT_NOBITS:
			sec.fileSize, sec.kind = 0, "data"
		case s.Flags&elf.SHF_EXECINSTR != 0:
			sec.kind = "code"
		case s.Flags&elf.SHF_WRITE != 0:
			sec.kind = "data"
		}
		if sec.fileSize > 0 {
			// A loader copies the section's bytes from the physical address of
			// the one PT_LOAD holding it.
			var holding []*elf.Prog
			for _, p := range f.Progs {
				if p.Type == elf.PT_LOAD && s.Addr >= p.Vaddr && s.Addr-p.Vaddr < p.Memsz {
					holding = append(holding, p)
				}
			}
			if len(holding) == 1 {
				sec.lma = holding[0].Paddr + s.Addr - holding[0].Vaddr
			}
		}
		o.secs = append(o.secs, sec)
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
		if sec.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		addr := s.Value
		if f.Machine == elf.EM_ARM && typ == elf.STT_FUNC {
			addr &^= 1 // Bit 0 marks a Thumb function.
		}
		o.syms = append(o.syms, oSymbol{name: s.Name, addr: addr, size: s.Size, value: s.Value,
			typ: typ, bind: bind, sec: sec.Name})
	}
	return o
}

// lineRange is a run of addresses the line table gives one source position.
type lineRange struct {
	start, end uint64
	file       string // Absolute: debug/dwarf joins a relative name onto compDir.
	line       int
	compDir    string
}

// is reports whether a symbol's source position is r's. Before DWARF 5 the
// analysis leaves a name relative to the unit's build directory, compDir, as
// the line table has it.
func (r *lineRange) is(file string, line uint32) bool {
	want := path.Clean(r.file)
	if m := tinygoGoroot.FindStringSubmatch(want); m != nil {
		want = m[1] // Named by import path, without TinyGo's cache directory.
	} else if !path.IsAbs(file) {
		file = path.Join(r.compDir, file)
	}
	return file == want && int(line) == r.line
}

// tinygoGoroot matches a source path in the GOROOT TinyGo assembles in its
// cache, capturing the import path and file name.
var tinygoGoroot = regexp.MustCompile(`/goroot-[0-9a-f]+/src/(.+)$`)

// lineRanges turns every compile unit's line table rows into ranges: a row
// holds until the next row of its sequence.
func (o *oracle) lineRanges(t testing.TB) []lineRange {
	t.Helper()
	d, err := o.f.DWARF()
	if err != nil {
		t.Fatal(err)
	}
	var ranges []lineRange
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
				ranges = append(ranges, lineRange{prev.Address, e.Address, prev.File.Name, prev.Line, compDir})
			}
			prev, inSeq = e, !e.EndSequence
		}
	}
}

// firstPosition returns the position of the lowest range overlapping
// [start, end) and how many distinct positions start there: 0 when no range
// overlaps it.
func firstPosition(ranges []lineRange, start, end uint64) (first lineRange, n int) {
	for _, r := range ranges {
		switch {
		case r.end <= start || r.start >= end:
		case n == 0 || r.start < first.start:
			first, n = r, 1
		case r.start == first.start && (r.file != first.file || r.line != first.line):
			n++
		}
	}
	return first, n
}

// holding returns the smallest region of sc holding addr, or -1.
func holding(sc *xld.Script, addr uint64) int32 {
	best := int32(-1)
	for i := range sc.NumRegions() {
		r := sc.Region(i)
		if r.Contains(addr) && (best < 0 || r.Length < sc.Region(int(best)).Length) {
			best = int32(i)
		}
	}
	return best
}

func TestAnalyzeELF(t *testing.T) {
	bin := tinyboot(t, blinkyELF)
	o := newOracle(t, bin)
	var sc xld.Script
	parseScript(t, &sc, nrf52Script)
	var b Builder
	var a Analysis
	analyze(t, &b, &a, bin, &sc)

	if a.Format != xobj.FormatELF || a.Entry != o.f.Entry ||
		elf.Machine(a.Machine) != o.f.Machine || elf.Type(a.FileType) != o.f.Type {
		t.Errorf("format %v entry %#x machine %v type %v; debug/elf: entry %#x %v %v",
			a.Format, a.Entry, a.Machine, a.FileType, o.f.Entry, o.f.Machine, o.f.Type)
	}
	if len(a.Regions) != sc.NumRegions() {
		t.Fatalf("%d regions, script declares %d", len(a.Regions), sc.NumRegions())
	}
	for i := range a.Regions {
		r := &a.Regions[i]
		if r.Inferred || r.Region != sc.Region(i) || !bytes.Equal(a.Bytes(r.Name), sc.RegionName(i)) {
			t.Errorf("region %d: %q %+v inferred %v, script declares %q %+v",
				i, a.Bytes(r.Name), r.Region, r.Inferred, sc.RegionName(i), sc.Region(i))
		}
	}

	// Each section lies in the region holding its address, and a section
	// loaded from elsewhere also in the region holding its load image.
	if len(a.Sections) != len(o.secs) {
		t.Fatalf("%d sections, debug/elf has %d occupying memory", len(a.Sections), len(o.secs))
	}
	used := make([]uint64, len(a.Regions))
	copied := 0
	for i, want := range o.secs {
		s := &a.Sections[i]
		region, load := holding(&sc, want.addr), int32(-1)
		if want.fileSize > 0 && want.lma != want.addr {
			load = holding(&sc, want.lma)
			copied++
		}
		if name := string(a.Bytes(s.Name)); name != want.name || s.Addr != want.addr || s.MemSize != want.memSize ||
			s.Size != want.fileSize || s.LMA != want.lma || s.Kind() != want.kind || s.Region != region || s.LoadRegion != load {
			t.Errorf("section %d: %s %s at %#x size %d/%d LMA %#x region %d/%d;\nwant %s %s at %#x size %d/%d LMA %#x region %d/%d",
				i, name, s.Kind(), s.Addr, s.MemSize, s.Size, s.LMA, s.Region, s.LoadRegion,
				want.name, want.kind, want.addr, want.memSize, want.fileSize, want.lma, region, load)
		}
		if region >= 0 {
			used[region] += want.memSize
		}
		if load >= 0 {
			used[load] += want.fileSize
		}
	}
	if copied == 0 {
		t.Error("no section loaded from another address: the binary no longer tests load images")
	}
	for i := range a.Regions {
		r := &a.Regions[i]
		if r.Used != used[i] || r.Free() != int64(r.Length)-int64(used[i]) ||
			math.Abs(r.Utilization()-float64(used[i])/float64(r.Length)*100) > 1e-9 {
			t.Errorf("%s: used %d free %d utilization %v, want used %d of %d",
				a.Bytes(r.Name), r.Used, r.Free(), r.Utilization(), used[i], r.Length)
		}
	}

	if len(a.Symbols) != len(o.syms) {
		t.Fatalf("%d symbols, debug/elf has %d", len(a.Symbols), len(o.syms))
	}
	var untyped, thumb int
	for i, want := range o.syms {
		s := &a.Symbols[i]
		name, sec := string(a.Bytes(s.Name)), string(a.Bytes(a.Sections[s.Sec].Name))
		if name != want.name || s.Addr != want.addr || s.Value() != want.value || s.Size != want.size ||
			s.Func != (want.typ == elf.STT_FUNC) || s.Untyped != (want.typ == elf.STT_NOTYPE) ||
			elf.SymBind(s.Bind) != want.bind || sec != want.sec {
			t.Errorf("symbol %d: %s at %#x (value %#x) size %d func %v untyped %v %v in %s;\nwant %+v",
				i, name, s.Addr, s.Value(), s.Size, s.Func, s.Untyped, elf.SymBind(s.Bind), sec, want)
		}
		if s.Untyped {
			untyped++
		}
		if s.Value() != s.Addr {
			thumb++
		}
	}

	if untyped == 0 || thumb == 0 {
		t.Errorf("%d untyped symbols, %d Thumb functions: the binary no longer tests both", untyped, thumb)
	}

	if len(a.Progs) != len(o.f.Progs) {
		t.Fatalf("%d program headers, debug/elf has %d", len(a.Progs), len(o.f.Progs))
	}
	for i, want := range o.f.Progs {
		p := &a.Progs[i]
		if elf.ProgType(p.Type) != want.Type || elf.ProgFlag(p.Flags) != want.Flags || p.Off != want.Off ||
			p.Vaddr != want.Vaddr || p.Paddr != want.Paddr || p.SizeOnFile != want.Filesz ||
			p.Memsz != want.Memsz || p.Align != want.Align {
			t.Errorf("program header %d: %+v, want %+v", i, *p, want.ProgHeader)
		}
	}
}

// TestSourceLines checks each symbol gets the position of the first line
// table range overlapping it, as debug/dwarf reads the table.
func TestSourceLines(t *testing.T) {
	bin := tinyboot(t, blinkyELF)
	ranges := newOracle(t, bin).lineRanges(t)
	var b Builder
	var a Analysis
	analyze(t, &b, &a, bin, nil)
	if err := b.LinesErr(); err != nil {
		t.Fatal(err)
	}
	var exact, relative, none, ambiguous int
	for i := range a.Symbols {
		s := &a.Symbols[i]
		file := string(a.Bytes(s.File))
		want, n := firstPosition(ranges, s.Addr, s.Addr+max(s.Size, 1))
		switch {
		case s.Untyped:
			// The vector table at address 0 lies under line sequences of code
			// the linker discarded and moved there.
			if file != "" || s.Line != 0 {
				t.Errorf("untyped %s: %s:%d", a.Bytes(s.Name), file, s.Line)
			}
		case n == 0:
			if file != "" || s.Line != 0 {
				t.Errorf("%s: %s:%d, no line range overlaps it", a.Bytes(s.Name), file, s.Line)
			}
			none++
		case n > 1:
			ambiguous++ // Ranges at one address disagree: either is right.
			if file == "" {
				t.Errorf("%s: no source file", a.Bytes(s.Name))
			}
		default:
			if !want.is(file, s.Line) {
				t.Errorf("%s: %s:%d, want %s:%d", a.Bytes(s.Name), file, s.Line, want.file, want.line)
			}
			exact++
			if !path.IsAbs(file) {
				relative++
			}
		}
	}
	if exact == 0 || relative == 0 || relative == exact {
		t.Errorf("%d symbols attributed, %d to relative names: the binary no longer tests both", exact, relative)
	}
	t.Logf("%d symbols: %d attributed (%d relative), %d ambiguous, %d outside the line table",
		len(a.Symbols), exact, relative, ambiguous, none)
}

func TestInferredRegions(t *testing.T) {
	bin := tinyboot(t, blinkyELF)
	o := newOracle(t, bin)
	var b Builder
	var a Analysis
	analyze(t, &b, &a, bin, nil)

	// Each region is a PT_LOAD segment holding a section, named for whether
	// it is writable, and by address when there are several of its kind.
	var flash, ram int
	writable := make([]bool, len(a.Regions))
	for i := range a.Regions {
		r := &a.Regions[i]
		var seg *elf.Prog
		for _, p := range o.f.Progs {
			if p.Type == elf.PT_LOAD && p.Vaddr == r.Origin && p.Memsz == r.Length {
				seg = p
			}
		}
		if !r.Inferred || seg == nil {
			t.Fatalf("region %d at %#x size %d: inferred %v, PT_LOAD %v", i, r.Origin, r.Length, r.Inferred, seg)
		}
		writable[i] = seg.Flags&elf.PF_W != 0
		if writable[i] != (r.Attr&xld.AttrW != 0) || (seg.Flags&elf.PF_X != 0) != (r.Attr&xld.AttrX != 0) {
			t.Errorf("region %d attributes %v, segment flags %v", i, r.Attr, seg.Flags)
		}
		if writable[i] {
			ram++
		} else {
			flash++
		}
	}
	if flash == 0 || ram < 2 {
		t.Fatalf("%d flash and %d RAM regions: the binary no longer tests naming", flash, ram)
	}
	for i := range a.Regions {
		r := &a.Regions[i]
		want := "Flash (inferred)"
		if writable[i] {
			want = "RAM (inferred)"
		}
		if writable[i] && ram > 1 || !writable[i] && flash > 1 {
			want += fmt.Sprintf(" @%#x", r.Origin)
		}
		if got := string(a.Bytes(r.Name)); got != want {
			t.Errorf("region %d named %q, want %q", i, got, want)
		}
	}

	used := make([]uint64, len(a.Regions))
	holds := make([]int, len(a.Regions))
	for i := range a.Sections {
		s := &a.Sections[i]
		if s.Region < 0 || !a.Regions[s.Region].Contains(s.Addr) {
			t.Fatalf("%s at %#x in region %d", a.Bytes(s.Name), s.Addr, s.Region)
		}
		used[s.Region] += s.MemSize
		holds[s.Region]++
		if s.LoadRegion >= 0 {
			if !a.Regions[s.LoadRegion].Contains(s.LMA) {
				t.Errorf("%s loaded from %#x in region %d", a.Bytes(s.Name), s.LMA, s.LoadRegion)
			}
			used[s.LoadRegion] += s.Size
		}
	}
	for i := range a.Regions {
		if holds[i] == 0 || a.Regions[i].Used != used[i] {
			t.Errorf("region %d: %d sections, used %d, want %d", i, holds[i], a.Regions[i].Used, used[i])
		}
	}
}

func TestAnalyzeWasm(t *testing.T) {
	var b Builder
	var a Analysis
	analyze(t, &b, &a, tinyboot(t, tinyWasm), nil)
	if a.Format != xobj.FormatWasm || len(a.Progs) != 0 {
		t.Errorf("format %v, %d program headers", a.Format, len(a.Progs))
	}
	if len(a.Regions) != len(a.Sections) || len(a.Sections) == 0 {
		t.Fatalf("%d regions for %d sections", len(a.Regions), len(a.Sections))
	}
	for i := range a.Sections {
		s, r := &a.Sections[i], &a.Regions[i]
		if s.Region != int32(i) || r.Used != s.Size || r.Length != s.Size || !bytes.Equal(a.Bytes(r.Name), a.Bytes(s.Name)) {
			t.Errorf("section %s: region %d %q used %d length %d", a.Bytes(s.Name), s.Region, a.Bytes(r.Name), r.Used, r.Length)
		}
	}
	if len(a.Symbols) == 0 {
		t.Fatal("no symbols")
	}
	for i := range a.Symbols {
		if a.Symbols[i].Name.Len() == 0 {
			t.Errorf("symbol %d unnamed", i)
		}
	}
	body := (&Report{Meta: testMeta(), Analysis: &a}).AppendJSON(nil)
	if !json.Valid(body) {
		t.Fatalf("invalid JSON:\n%s", body)
	}
	t.Logf("%d sections, %d symbols, lines: %v", len(a.Sections), len(a.Symbols), b.LinesErr())
}

func TestEqual(t *testing.T) {
	var b Builder
	var x, y, z Analysis
	analyzeBlinky(t, &b, &x)
	analyzeBlinky(t, &b, &y)
	if !x.Equal(&y) || !y.Equal(&x) {
		t.Error("same binary not equal")
	}
	analyze(t, &b, &z, tinyboot(t, blinkyELF), nil)
	if x.Equal(&z) {
		t.Error("equal with different regions")
	}
	y.Symbols[len(y.Symbols)/2].Size++
	if x.Equal(&y) {
		t.Error("equal with a symbol resized")
	}
	analyze(t, &b, &z, tinyboot(t, tinyWasm), nil)
	if x.Equal(&z) {
		t.Error("ELF equal to wasm")
	}
}

func TestAnalyzeErrors(t *testing.T) {
	var b Builder
	var a Analysis
	if err := b.Analyze(&a, bytes.NewReader([]byte("not a binary at all")), nil); err == nil {
		t.Error("garbage analyzed")
	}
	// An object file's sections are not yet placed: no segment holds them.
	bin := tinyboot(t, relocObj)
	o := newOracle(t, bin)
	analyze(t, &b, &a, bin, nil)
	if len(a.Regions) != 0 || len(a.Sections) != len(o.secs) || elf.Type(a.FileType) != elf.ET_REL || o.f.Type != elf.ET_REL {
		t.Errorf("object file: %d regions, %d sections (debug/elf %d), type %v", len(a.Regions), len(a.Sections), len(o.secs), a.FileType)
	}
	for i := range a.Sections {
		if s := &a.Sections[i]; s.Region != -1 || s.LoadRegion != -1 || string(a.Bytes(s.Name)) != o.secs[i].name {
			t.Errorf("%s placed in %d, %d", a.Bytes(s.Name), s.Region, s.LoadRegion)
		}
	}
	if !json.Valid(a.AppendJSON(nil)) {
		t.Error("invalid JSON")
	}
}

func testMeta() Metadata {
	commit, _ := ParseHash("0123456789abcdef0123456789abcdef01234567")
	parent, _ := ParseHash("89abcdef0123456789abcdef0123456789abcdef")
	m := Metadata{
		Target:          "pca10040",
		AnalysisVersion: "v0.0.0-test",
		Git: Git{
			Commit:        commit,
			Parent:        parent,
			Message:       "Fix \"UART\" driver\n\nLonger body.",
			Time:          time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
			Branch:        "main",
			Repository:    "owner/repo",
			DefaultBranch: "main",
			AuthorName:    "Gopher",
			AuthorEmail:   "gopher@example.com",
			PRNumber:      123,
			PRName:        "Fix UART",
			Tags:          []string{"v1.2.0"},
		},
	}
	m.Git.Ancestry.Push(commit)
	m.Git.Ancestry.Push(parent)
	return m
}

// keys fails unless obj is a JSON object holding exactly the keys want.
func keys(t *testing.T, what string, obj any, want ...string) map[string]any {
	t.Helper()
	m, ok := obj.(map[string]any)
	if !ok {
		t.Fatalf("%s: %T, want an object", what, obj)
	}
	var got []string
	for k := range m {
		got = append(got, k)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s keys %q, want %q", what, got, want)
	}
	return m
}

// uploadAnalysis is memory_analysis as upload.md documents it.
type uploadAnalysis struct {
	Architecture string `json:"architecture"`
	Toolchain    string `json:"toolchain"`
	EntryPoint   uint64 `json:"entry_point"`
	FileType     string `json:"file_type"`
	Machine      string `json:"machine"`
	MemoryLayout map[string]struct {
		Address     uint64          `json:"address"`
		LimitSize   uint64          `json:"limit_size"`
		UsedSize    uint64          `json:"used_size"`
		FreeSize    int64           `json:"free_size"`
		Utilization float64         `json:"utilization_percent"`
		Type        string          `json:"type"`
		Sections    []uploadSection `json:"sections"`
	} `json:"memory_layout"`
	Symbols []struct {
		Name       string `json:"name"`
		Address    uint64 `json:"address"`
		Size       uint64 `json:"size"`
		Type       string `json:"type"`
		Binding    string `json:"binding"`
		Section    string `json:"section"`
		SourceFile string `json:"source_file"`
		SourceLine uint32 `json:"source_line"`
	} `json:"symbols"`
	ProgramHeaders []struct {
		Type     string `json:"type"`
		Offset   uint64 `json:"offset"`
		VirtAddr uint64 `json:"virt_addr"`
		PhysAddr uint64 `json:"phys_addr"`
		FileSize uint64 `json:"file_size"`
		MemSize  uint64 `json:"mem_size"`
		Flags    string `json:"flags"`
		Align    uint64 `json:"align"`
	} `json:"program_headers"`
}

type uploadSection struct {
	Name    string `json:"name"`
	Address uint64 `json:"address"`
	Size    uint64 `json:"size"`
	Type    string `json:"type"`
}

func TestReportJSON(t *testing.T) {
	bin := tinyboot(t, blinkyELF)
	o := newOracle(t, bin)
	var sc xld.Script
	parseScript(t, &sc, nrf52Script)
	var b Builder
	var a Analysis
	analyze(t, &b, &a, bin, &sc)
	a.SetToolchain("tinygo-0.40.0")
	r := Report{Meta: testMeta(), Analysis: &a}
	body := r.AppendJSON(nil)

	// The body holds exactly the fields upload.md documents.
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("%v:\n%s", err, body)
	}
	top := keys(t, "body", doc, "metadata", "memory_analysis")
	meta := keys(t, "metadata", top["metadata"], "target_name", "analysis_version", "identical", "build_failed", "git")
	git := keys(t, "git", meta["git"], "commit_hash", "commit_message", "commit_timestamp", "base_commit_hash",
		"branch_name", "repository", "default_branch", "author_name", "author_email", "pr_number", "pr_name", "tags", "ancestry")
	if git["pr_number"] != "123" || git["commit_timestamp"] != "2026-12-01T12:00:00Z" ||
		git["commit_message"] != r.Meta.Git.Message || len(git["ancestry"].([]any)) != 2 {
		t.Errorf("git: %v", git)
	}
	ma := keys(t, "memory_analysis", top["memory_analysis"], "architecture", "toolchain", "entry_point",
		"file_type", "machine", "memory_layout", "symbols", "program_headers")
	layout := keys(t, "memory_layout", ma["memory_layout"], "FLASH_TEXT", "RAM")
	keys(t, "region", layout["RAM"], "address", "limit_size", "used_size", "free_size", "utilization_percent", "type", "sections")
	keys(t, "section", layout["RAM"].(map[string]any)["sections"].([]any)[0], "name", "address", "size", "type")
	keys(t, "symbol", ma["symbols"].([]any)[0], "name", "address", "size", "type", "binding", "section", "source_file", "source_line")
	keys(t, "program header", ma["program_headers"].([]any)[0], "type", "offset", "virt_addr", "phys_addr", "file_size", "mem_size", "flags", "align")

	// And says of the binary what debug/elf and the script do.
	var got struct {
		MemoryAnalysis uploadAnalysis `json:"memory_analysis"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	g := &got.MemoryAnalysis
	if g.Architecture != "ARM" || g.Machine != o.f.Machine.String() || g.FileType != o.f.Type.String() ||
		g.EntryPoint != o.f.Entry || g.Toolchain != "tinygo-0.40.0" {
		t.Errorf("memory_analysis: %s %s %s %#x %s", g.Architecture, g.Machine, g.FileType, g.EntryPoint, g.Toolchain)
	}
	// Region types are the MEMORY attributes, in rwx order.
	types := map[string]string{"FLASH_TEXT": "rw", "RAM": "rwx"}
	for i := range sc.NumRegions() {
		name, region := string(sc.RegionName(i)), sc.Region(i)
		var want []uploadSection
		var used uint64
		for _, s := range o.secs {
			if holding(&sc, s.addr) == int32(i) {
				want = append(want, uploadSection{s.name, s.addr, s.memSize, s.kind})
				used += s.memSize
			}
			if s.fileSize > 0 && s.lma != s.addr && holding(&sc, s.lma) == int32(i) {
				want = append(want, uploadSection{s.name, s.lma, s.fileSize, s.kind})
				used += s.fileSize
			}
		}
		l := g.MemoryLayout[name]
		if l.Address != region.Origin || l.LimitSize != region.Length || l.UsedSize != used ||
			l.FreeSize != int64(region.Length)-int64(used) || l.Type != types[name] ||
			math.Abs(l.Utilization-float64(used)/float64(region.Length)*100) > 1e-9 {
			t.Errorf("%s: %+v, want used %d of %#x at %#x, type %s", name, l, used, region.Length, region.Origin, types[name])
		}
		if !slices.Equal(l.Sections, want) {
			t.Errorf("%s sections:\n%+v\nwant\n%+v", name, l.Sections, want)
		}
	}
	if len(g.Symbols) != len(o.syms) {
		t.Fatalf("%d symbols, debug/elf has %d", len(g.Symbols), len(o.syms))
	}
	for i, want := range o.syms {
		s := &g.Symbols[i]
		typ := strings.TrimPrefix(want.typ.String(), "STT_")
		pos := &a.Symbols[i] // Positions are TestSourceLines' to check.
		// The address is the ELF symbol value, as upload.md's example and the
		// membrowse CLI give it: odd for a Thumb function.
		if s.Name != want.name || s.Address != want.value || s.Size != want.size || s.Type != typ ||
			s.Binding != strings.TrimPrefix(want.bind.String(), "STB_") || s.Section != want.sec ||
			s.SourceFile != string(a.Bytes(pos.File)) || s.SourceLine != pos.Line {
			t.Errorf("symbol %d: %+v, want %+v", i, *s, want)
		}
	}
	if len(g.ProgramHeaders) != len(o.f.Progs) {
		t.Fatalf("%d program headers, debug/elf has %d", len(g.ProgramHeaders), len(o.f.Progs))
	}
	for i, want := range o.f.Progs {
		p := &g.ProgramHeaders[i]
		var flags string
		for _, f := range []struct {
			flag   elf.ProgFlag
			letter string
		}{{elf.PF_R, "R"}, {elf.PF_W, "W"}, {elf.PF_X, "X"}} {
			if want.Flags&f.flag != 0 {
				flags += f.letter
			}
		}
		if p.Type != want.Type.String() || p.Offset != want.Off || p.VirtAddr != want.Vaddr || p.PhysAddr != want.Paddr ||
			p.FileSize != want.Filesz || p.MemSize != want.Memsz || p.Flags != flags || p.Align != want.Align {
			t.Errorf("program header %d: %+v, want %+v flags %s", i, *p, want.ProgHeader, flags)
		}
	}

	// Identical and failed builds carry no analysis; nor do optional fields
	// left empty, and a root commit's base is null.
	r.Meta = Metadata{Target: "x", Identical: true}
	r.Meta.Git.Commit = testMeta().Git.Commit
	body = r.AppendJSON(body[:0])
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	top = keys(t, "identical body", doc, "metadata")
	meta = keys(t, "identical metadata", top["metadata"], "target_name", "identical", "build_failed", "git")
	git = keys(t, "root git", meta["git"], "commit_hash", "commit_message", "commit_timestamp", "base_commit_hash")
	if v, ok := git["base_commit_hash"]; !ok || v != nil {
		t.Errorf("base_commit_hash %v", v)
	}
}

func TestAllocs(t *testing.T) {
	var b Builder
	var a Analysis
	var sc xld.Script
	parseScript(t, &sc, nrf52Script)
	bin := bytes.NewReader(tinyboot(t, blinkyELF))
	r := Report{Meta: testMeta(), Analysis: &a}
	var body []byte
	run := func() {
		if err := b.Analyze(&a, bin, &sc); err != nil {
			t.Fatal(err)
		}
		body = r.AppendJSON(body[:0])
	}
	run()
	if b.LinesErr() != nil {
		t.Fatal(b.LinesErr())
	}
	if n := testing.AllocsPerRun(5, run); n != 0 {
		t.Errorf("Analyze+AppendJSON: %v allocations, want 0", n)
	}

	var m MetricsRequest
	if n := testing.AllocsPerRun(5, func() {
		m.Reset("pca10040", r.Meta.Git.Commit)
		m.Add("github.com/soypat/memci.BenchmarkX B/op", "B/op", 24)
		m.Add("Boot time", "", 412)
		body = m.AppendJSON(body[:0])
	}); n != 0 {
		t.Errorf("MetricsRequest: %v allocations, want 0", n)
	}
}

// BenchmarkAnalyze analyzes the blinky binary with its memory map into a
// reused Analysis, as memci does for each target. memci's CI reports its
// allocations, which should stay at zero, to MemBrowse as metrics.
func BenchmarkAnalyze(b *testing.B) {
	var sc xld.Script
	parseScript(b, &sc, nrf52Script)
	bin := bytes.NewReader(tinyboot(b, blinkyELF))
	var bl Builder
	var a Analysis
	// The first pass grows the tables every later one reuses; b.Loop starts
	// counting after it.
	if err := bl.Analyze(&a, bin, &sc); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := bl.Analyze(&a, bin, &sc); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLinesSkipped(t *testing.T) {
	b := Builder{NoLines: true}
	var a Analysis
	analyze(t, &b, &a, tinyboot(t, blinkyELF), nil)
	for i := range a.Symbols {
		if a.Symbols[i].File.Len() != 0 {
			t.Fatal("NoLines attributed a source file")
		}
	}
	// A root trims the paths beneath it.
	b = Builder{}
	analyzeBlinky(t, &b, &a)
	var file string
	for i := range a.Symbols {
		if f := a.Bytes(a.Symbols[i].File); bytes.HasPrefix(f, []byte("/")) {
			file = string(f)
			break
		}
	}
	if file == "" {
		t.Fatal("no absolute source paths to trim")
	}
	root := filepath.Dir(file)
	b.SourceRoot = root + "/"
	analyzeBlinky(t, &b, &a)
	found := false
	for i := range a.Symbols {
		f := string(a.Bytes(a.Symbols[i].File))
		if strings.HasPrefix(f, root+"/") {
			t.Fatalf("%s not trimmed of %s", f, root)
		}
		found = found || f == filepath.Base(file)
	}
	if !found {
		t.Errorf("no symbol in %s after trimming", filepath.Base(file))
	}
}

func TestSourcePath(t *testing.T) {
	b := Builder{
		SourceRoot: "/work/repo/",
		GoRoots:    []string{"/usr/local/go", "/opt/tinygo", ""},
		ModCache:   "/home/u/go/pkg/mod",
	}
	for _, c := range []struct{ path, want string }{
		// The repository, relative to its root.
		{"/work/repo/internal/jsonx/jsonx.go", "internal/jsonx/jsonx.go"},
		{"/work/repo", "/work/repo"},
		{"/work/repox/a.go", "/work/repox/a.go"},
		// Go installations, by import path.
		{"/usr/local/go/src/encoding/json/encode.go", "encoding/json/encode.go"},
		{"/opt/tinygo/src/runtime/hashmap.go", "runtime/hashmap.go"},
		{"/usr/local/go/src/", "src/"},
		// Elsewhere in them, relative to them: TinyGo's C libraries.
		{"/opt/tinygo/lib/compiler-rt-builtins/arm/aeabi_memcpy.S", "lib/compiler-rt-builtins/arm/aeabi_memcpy.S"},
		{"/opt/tinygo/targets/rp2040-boot-stage2.S", "targets/rp2040-boot-stage2.S"},
		{"/usr/local/go/pkg/include/textflag.h", "pkg/include/textflag.h"},
		{"/opt/tinygox/src/a.go", "/opt/tinygox/src/a.go"},
		// TinyGo's cached GOROOT, whose name changes with every release.
		{"/home/u/.cache/tinygo/goroot-e5877d9d38ab19a9/src/device/arm/interrupts.c", "device/arm/interrupts.c"},
		{"/x/goroot-/src/a.c", "/x/goroot-/src/a.c"},
		{"/x/goroot-zz/src/a.c", "/x/goroot-zz/src/a.c"},
		{"/x/goroot-ab/srcx/a.c", "/x/goroot-ab/srcx/a.c"},
		{"/x/goroot-ab/goroot-cd/src/a.c", "a.c"},
		// The module cache, by module path, unescaped and without the version.
		{"/home/u/go/pkg/mod/github.com/soypat/tinyboot@v0.0.0-20261212184358-fbc7b9e3c3e7/build/xld/script.go",
			"github.com/soypat/tinyboot/build/xld/script.go"},
		{"/home/u/go/pkg/mod/github.com/!burnt!sushi/toml@v1.2.0/decode.go", "github.com/BurntSushi/toml/decode.go"},
		{"/home/u/go/pkg/mod/golang.org/x/mod@v0.20.0/module/module.go", "golang.org/x/mod/module/module.go"},
		{"/home/u/go/pkg/mod/cache/download/x.go", "cache/download/x.go"},
		{"/home/u/go/pkg/mod/a@v1", "a@v1"},
		// -trimpath: relative, with a version for a dependency.
		{"github.com/soypat/tinyboot@v1.0.0/build/xelf/file.go", "github.com/soypat/tinyboot/build/xelf/file.go"},
		{"github.com/!a@v1.0.0/b.go", "github.com/!a/b.go"},
		{"encoding/json/encode.go", "encoding/json/encode.go"},
		// Elsewhere: as it is.
		{"/elsewhere/a@v1/b.go", "/elsewhere/a@v1/b.go"},
		{"C:/Users/u/a@v1/b.go", "C:/Users/u/a@v1/b.go"},
		{"", ""},
	} {
		if got := string(b.sourcePath([]byte(c.path))); got != c.want {
			t.Errorf("sourcePath(%q) = %q, want %q", c.path, got, c.want)
		}
	}

	// The deepest root holding a path names it: a repository inside the
	// module cache, a module cache inside a repository.
	nested := Builder{SourceRoot: "/home/u/go/pkg/mod/github.com/x/y@v1.0.0", ModCache: "/home/u/go/pkg/mod"}
	if got := string(nested.sourcePath([]byte("/home/u/go/pkg/mod/github.com/x/y@v1.0.0/a@b/c.go"))); got != "a@b/c.go" {
		t.Errorf("repository in the module cache: %q", got)
	}
	nested = Builder{SourceRoot: "/r", ModCache: "/r/.cache/mod"}
	if got := string(nested.sourcePath([]byte("/r/.cache/mod/m@v1/c.go"))); got != "m/c.go" {
		t.Errorf("module cache in the repository: %q", got)
	}
	// A root of "/" holds every absolute path.
	if got := string((&Builder{SourceRoot: "/"}).sourcePath([]byte("/a/b.go"))); got != "a/b.go" {
		t.Errorf("root /: %q", got)
	}
}

func TestHash(t *testing.T) {
	const s = "0123456789abcdef0123456789ABCDEF01234567"
	h, err := ParseHash(s)
	if err != nil {
		t.Fatal(err)
	}
	if h.String() != strings.ToLower(s) || h.IsZero() {
		t.Errorf("%s", h)
	}
	if h2, _ := ParseHash([]byte(h.String())); h2 != h {
		t.Error("bytes round trip")
	}
	for _, bad := range []string{"", s[:39], s + "0", "g" + s[1:], " " + s[1:]} {
		if _, err := ParseHash(bad); err != ErrBadHash {
			t.Errorf("ParseHash(%q): %v", bad, err)
		}
	}
	var a Ancestry
	for i := range MaxAncestry {
		if err := a.Push(Hash{byte(i)}); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := a.Push(Hash{}); err != ErrAncestryFull {
		t.Error(err)
	}
	if hs := a.Hashes(); len(hs) != MaxAncestry || hs[1] != (Hash{1}) {
		t.Error(len(hs))
	}
	a.Reset()
	if len(a.Hashes()) != 0 {
		t.Error("reset")
	}
}

func TestMetrics(t *testing.T) {
	var m MetricsRequest
	m.Reset("stm32f4", Hash{0xab})
	for _, c := range []struct {
		name, unit string
		v          float64
		err        error
	}{
		{"Boot time", "ms", 412, nil},
		{"CoreMark", "", 389.5, nil},
		{"CoreMark", "", 1, ErrDuplicateMetric},
		{"", "", 1, ErrMetricName},
		{strings.Repeat("n", MaxMetricName), strings.Repeat("u", MaxMetricUnit), 1, nil},
		{strings.Repeat("n", MaxMetricName+1), "", 1, ErrMetricName},
		{"unit", strings.Repeat("u", MaxMetricUnit+1), 1, ErrMetricUnit},
		{"nan", "", math.NaN(), ErrNotFinite},
		{"inf", "", math.Inf(-1), ErrNotFinite},
	} {
		if err := m.Add(c.name, c.unit, c.v); err != c.err {
			t.Errorf("Add(%q, %q, %v): %v, want %v", c.name, c.unit, c.v, err, c.err)
		}
	}
	if m.Len() != 3 || string(m.Metric(0).Unit()) != "ms" || string(m.Metric(1).Name()) != "CoreMark" {
		t.Fatalf("%d metrics", m.Len())
	}
	want := `{"metadata":{"target_name":"stm32f4","git":{"commit_hash":"ab00000000000000000000000000000000000000"}},` +
		`"metrics":{"Boot time":{"value":412,"unit":"ms"},"CoreMark":389.5,"` + strings.Repeat("n", MaxMetricName) +
		`":{"value":1,"unit":"` + strings.Repeat("u", MaxMetricUnit) + `"}}}`
	if got := string(m.AppendJSON(nil)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	for i := m.Len(); i < MaxMetrics; i++ {
		if err := m.Add("metric "+strconv.Itoa(i), "", 0); err != nil {
			t.Fatal(i, err)
		}
	}
	if !m.Full() {
		t.Fatal("not full")
	}
	if err := m.Add("one more", "", 0); err != ErrMetricsFull {
		t.Error(err)
	}
	if !json.Valid(m.AppendJSON(nil)) {
		t.Error("full request is not valid JSON")
	}
}

func TestSummaryQuery(t *testing.T) {
	q := SummaryQuery{Commit: Hash{1, 2}, Files: true}
	if got := string(q.AppendQuery(nil)); got != "commit=0102000000000000000000000000000000000000&files=true" {
		t.Error(got)
	}
}

func TestDecodeResponse(t *testing.T) {
	var up Response[UploadResult]
	err := DecodeResponse([]byte(`{
		"success": true, "message": "Memory report uploaded successfully", "new_field": 1,
		"data": {
			"project_id": "uuid", "comparison_url": "https://membrowse.com/x", "is_overwritten": false,
			"alerts": {"budgets": [{"budget_name": "Absolute limit", "current_usage": {"FLASH": 1050000},
				"limits": {"FLASH": 1000000}, "exceeded_regions": ["FLASH"], "exceeded_by": {"FLASH": 50000}}]},
			"changes": {
				"regions": {"added": [], "removed": [], "modified": [], "moved": []},
				"files": {"added": [{"name": "src/uart.c", "region": "FLASH", "size": 512}],
					"modified": [{"name": "src/main.c", "region": "FLASH", "size": 4096, "old": {"size": 3900}}]},
				"symbols": {"moved": [{"name": "main", "address": 4096, "size": 300, "old": {"address": 2048}}]}
			}
		}
	}`), &up)
	if err != nil {
		t.Fatal(err)
	}
	d := &up.Data
	if !up.Success || d.Deferred() || !d.Alerts.Exceeded() || d.Alerts.Budgets[0].ExceededBy["FLASH"] != 50000 {
		t.Errorf("%+v", up)
	}
	if mod := d.Changes.Files.Modified; len(mod) != 1 || *mod[0].Old.Size != 3900 || mod[0].Old.Address != nil {
		t.Errorf("files modified: %+v", mod)
	}
	if mv := d.Changes.Symbols.Moved; len(mv) != 1 || *mv[0].Old.Address != 2048 || mv[0].Address != 4096 {
		t.Errorf("symbols moved: %+v", mv)
	}

	up = Response[UploadResult]{}
	err = DecodeResponse([]byte(`{"success": true, "message": "queued", "data": {"project_id": "uuid",
		"status": "deferred", "reason": "parent_not_yet_available", "base_sha": "abc", "claim_id": "c"}}`), &up)
	if err != nil || !up.Data.Deferred() || up.Data.Alerts.Exceeded() {
		t.Errorf("deferred: %v %+v", err, up)
	}

	var sum Response[Summary]
	err = DecodeResponse([]byte(`{"success": true, "data": {"commit_sha": "abc", "pr_number": null,
		"targets": [{"target_name": "stm32f4", "alerts": null, "changes_summary": {
			"memory_layout": {"FLASH": {"address": 134217728, "limit_size": 1048576, "used_size": 350536,
				"free_size": -1, "utilization_percent": 33.4, "type": "rx",
				"sections": [{"name": ".text", "address": 134348800, "size": 350476, "type": "code"}]}},
			"changes": {"sections": {"added": [{"name": ".text", "size": 1}]}}}}]}}`), &sum)
	if err != nil {
		t.Fatal(err)
	}
	ts := sum.Data.Targets
	if len(ts) != 1 || ts[0].ChangesSummary.MemoryLayout["FLASH"].FreeSize != -1 ||
		ts[0].ChangesSummary.MemoryLayout["FLASH"].Sections[0].Type != "code" || sum.Data.PRNumber != "" {
		t.Errorf("%+v", sum)
	}

	var met Response[MetricsResult]
	if err := DecodeResponse([]byte(`{"success": false, "error": "nope"}`), &met); err != nil || met.Success || met.Error != "nope" {
		t.Errorf("%v %+v", err, met)
	}
	if err := DecodeResponse([]byte(`{"success": true} trailing`), &met); err == nil {
		t.Error("trailing data accepted")
	}
}

func TestErrors(t *testing.T) {
	for e := ErrMetricsFull; e <= ErrNoProgress; e++ {
		if strings.HasPrefix(e.Error(), "mbErr(") {
			t.Errorf("error %d has no text", e)
		}
	}
	var err error = ErrBadHash
	if !errors.Is(err, ErrBadHash) || errors.Is(err, build.ErrNoDebugLine) {
		t.Error("errors.Is")
	}
}

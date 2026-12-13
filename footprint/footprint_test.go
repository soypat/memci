package footprint

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/soypat/memci/internal/elftest"
	"github.com/soypat/tinyboot/build"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

func analyze(t testing.TB, b *Builder, dst *Analysis, bin []byte, layout *xld.Script) {
	t.Helper()
	if err := b.Analyze(dst, bytes.NewReader(bin), int64(len(bin)), layout); err != nil {
		t.Fatal(err)
	}
}

// analyzeBlinky analyzes elftest.BlinkyELF with its memory map.
func analyzeBlinky(t testing.TB, b *Builder, dst *Analysis) {
	t.Helper()
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	analyze(t, b, dst, elftest.Tinyboot(t, elftest.BlinkyELF), &sc)
	if err := b.LinesErr(); err != nil {
		t.Fatal("lines:", err)
	}
}

func TestAnalyzeELF(t *testing.T) {
	bin := elftest.Tinyboot(t, elftest.BlinkyELF)
	o := elftest.NewOracle(t, bin)
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	var b Builder
	var a Analysis
	analyze(t, &b, &a, bin, &sc)

	if a.Format != xobj.FormatELF || a.Entry != o.F.Entry ||
		elf.Machine(a.Machine) != o.F.Machine || elf.Type(a.FileType) != o.F.Type {
		t.Errorf("format %v entry %#x machine %v type %v; debug/elf: entry %#x %v %v",
			a.Format, a.Entry, a.Machine, a.FileType, o.F.Entry, o.F.Machine, o.F.Type)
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

	// Every section is listed. Each occupying memory lies in the region
	// holding its address, and one loaded from elsewhere also in the region
	// holding its load image; the others lie in none.
	if len(a.Sections) != len(o.Secs) {
		t.Fatalf("%d sections, debug/elf has %d", len(a.Sections), len(o.Secs))
	}
	used := make([]uint64, len(a.Regions))
	copied, other := 0, 0
	for i, want := range o.Secs {
		s := &a.Sections[i]
		if !want.Alloc {
			other++
			if name := string(a.Bytes(s.Name)); name != want.Name || s.Resident || s.Size != want.FileSize ||
				s.Region != -1 || s.LoadRegion != -1 {
				t.Errorf("section %d: %s resident %v size %d region %d/%d; want %s, %d bytes, in no region",
					i, name, s.Resident, s.Size, s.Region, s.LoadRegion, want.Name, want.FileSize)
			}
			continue
		}
		region, load := elftest.Holding(&sc, want.Addr), int32(-1)
		if want.FileSize > 0 && want.LMA != want.Addr {
			load = elftest.Holding(&sc, want.LMA)
			copied++
		}
		if name := string(a.Bytes(s.Name)); name != want.Name || !s.Resident || s.Addr != want.Addr || s.MemSize != want.MemSize ||
			s.Size != want.FileSize || s.LMA != want.LMA || s.Region != region || s.LoadRegion != load {
			t.Errorf("section %d: %s at %#x size %d/%d LMA %#x region %d/%d;\nwant %s at %#x size %d/%d LMA %#x region %d/%d",
				i, name, s.Addr, s.MemSize, s.Size, s.LMA, s.Region, s.LoadRegion,
				want.Name, want.Addr, want.MemSize, want.FileSize, want.LMA, region, load)
		}
		if region >= 0 {
			used[region] += want.MemSize
		}
		if load >= 0 {
			used[load] += want.FileSize
		}
	}
	if copied == 0 || other == 0 {
		t.Errorf("%d sections loaded from another address, %d not in memory: the binary no longer tests both", copied, other)
	}
	if a.FileSize != int64(len(bin)) || a.HeaderBytes <= 0 {
		t.Errorf("file size %d (want %d), header bytes %d", a.FileSize, len(bin), a.HeaderBytes)
	}
	for i := range a.Regions {
		r := &a.Regions[i]
		if r.Used != used[i] || r.Free() != int64(r.Length)-int64(used[i]) ||
			math.Abs(r.Utilization()-float64(used[i])/float64(r.Length)*100) > 1e-9 {
			t.Errorf("%s: used %d free %d utilization %v, want used %d of %d",
				a.Bytes(r.Name), r.Used, r.Free(), r.Utilization(), used[i], r.Length)
		}
	}

	if len(a.Symbols) != len(o.Syms) {
		t.Fatalf("%d symbols, debug/elf has %d", len(a.Symbols), len(o.Syms))
	}
	var untyped, thumb int
	for i, want := range o.Syms {
		s := &a.Symbols[i]
		name, sec := string(a.Bytes(s.Name)), string(a.Bytes(a.Sections[s.Sec].Name))
		if name != want.Name || s.Addr != want.Addr || s.Value() != want.Value || s.Size != want.Size ||
			s.Func != (want.Type == elf.STT_FUNC) || s.Untyped != (want.Type == elf.STT_NOTYPE) ||
			elf.SymBind(s.Bind) != want.Bind || sec != want.Sec {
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

	if len(a.Progs) != len(o.F.Progs) {
		t.Fatalf("%d program headers, debug/elf has %d", len(a.Progs), len(o.F.Progs))
	}
	for i, want := range o.F.Progs {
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
	bin := elftest.Tinyboot(t, elftest.BlinkyELF)
	ranges := elftest.NewOracle(t, bin).LineRanges(t)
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
		want, n := elftest.FirstPosition(ranges, s.Addr, s.Addr+max(s.Size, 1))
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
			if !want.Is(file, s.Line) {
				t.Errorf("%s: %s:%d, want %s:%d", a.Bytes(s.Name), file, s.Line, want.File, want.Line)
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
	bin := elftest.Tinyboot(t, elftest.BlinkyELF)
	o := elftest.NewOracle(t, bin)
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
		for _, p := range o.F.Progs {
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
		if !s.Resident {
			if s.Region >= 0 || s.LoadRegion >= 0 {
				t.Errorf("%s, not in memory, in region %d/%d", a.Bytes(s.Name), s.Region, s.LoadRegion)
			}
			continue
		}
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
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.TinyWasm), nil)
	if a.Format != xobj.FormatWasm || len(a.Progs) != 0 {
		t.Errorf("format %v, %d program headers", a.Format, len(a.Progs))
	}
	// The code and the data each get a region; the other sections none.
	resident := 0
	for i := range a.Sections {
		s := &a.Sections[i]
		if want := s.Class == xobj.ClassCode || s.Class == xobj.ClassData; s.Resident != want {
			t.Errorf("section %s of class %v: resident %v", a.Bytes(s.Name), s.Class, s.Resident)
		}
		if !s.Resident {
			if s.Region != -1 {
				t.Errorf("section %s in region %d", a.Bytes(s.Name), s.Region)
			}
			continue
		}
		if s.Region != int32(resident) {
			t.Fatalf("section %s in region %d, want %d", a.Bytes(s.Name), s.Region, resident)
		}
		r := &a.Regions[resident]
		resident++
		if r.Used != s.Size || r.Length != s.Size || !bytes.Equal(a.Bytes(r.Name), a.Bytes(s.Name)) {
			t.Errorf("section %s: region %q used %d length %d", a.Bytes(s.Name), a.Bytes(r.Name), r.Used, r.Length)
		}
	}
	if len(a.Regions) != resident || resident != 2 || len(a.Sections) <= resident {
		t.Fatalf("%d regions for %d resident sections of %d", len(a.Regions), resident, len(a.Sections))
	}
	if len(a.Symbols) == 0 {
		t.Fatal("no symbols")
	}
	for i := range a.Symbols {
		if a.Symbols[i].Name.Len() == 0 {
			t.Errorf("symbol %d unnamed", i)
		}
	}
	t.Logf("%d sections, %d symbols, lines: %v", len(a.Sections), len(a.Symbols), b.LinesErr())
}

func TestAnalyzeErrors(t *testing.T) {
	var b Builder
	var a Analysis
	if err := b.Analyze(&a, strings.NewReader("not a binary at all"), 19, nil); err == nil {
		t.Error("garbage analyzed")
	}
	// An object file's sections are not yet placed: no segment holds them.
	bin := elftest.Tinyboot(t, elftest.RelocObj)
	o := elftest.NewOracle(t, bin)
	analyze(t, &b, &a, bin, nil)
	if len(a.Regions) != 0 || len(a.Sections) != len(o.Secs) || elf.Type(a.FileType) != elf.ET_REL || o.F.Type != elf.ET_REL {
		t.Errorf("object file: %d regions, %d sections (debug/elf %d), type %v", len(a.Regions), len(a.Sections), len(o.Secs), a.FileType)
	}
	for i := range a.Sections {
		if s := &a.Sections[i]; s.Region != -1 || s.LoadRegion != -1 || string(a.Bytes(s.Name)) != o.Secs[i].Name {
			t.Errorf("%s placed in %d, %d", a.Bytes(s.Name), s.Region, s.LoadRegion)
		}
	}
}

func TestAllocs(t *testing.T) {
	var b Builder
	var a Analysis
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	bin := bytes.NewReader(elftest.Tinyboot(t, elftest.BlinkyELF))
	run := func() {
		if err := b.Analyze(&a, bin, bin.Size(), &sc); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if b.LinesErr() != nil {
		t.Fatal(b.LinesErr())
	}
	if n := testing.AllocsPerRun(5, run); n != 0 {
		t.Errorf("Analyze: %v allocations, want 0", n)
	}
}

// BenchmarkAnalyze analyzes the blinky binary with its memory map into a
// reused Analysis, as memci does for each target. memci's CI reports its
// allocations, which should stay at zero, to MemBrowse as metrics.
func BenchmarkAnalyze(b *testing.B) {
	var sc xld.Script
	elftest.ParseScript(b, &sc, elftest.NRF52Script)
	bin := bytes.NewReader(elftest.Tinyboot(b, elftest.BlinkyELF))
	var bl Builder
	var a Analysis
	// The first pass grows the tables every later one reuses; b.Loop starts
	// counting after it.
	if err := bl.Analyze(&a, bin, bin.Size(), &sc); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := bl.Analyze(&a, bin, bin.Size(), &sc); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLinesSkipped(t *testing.T) {
	b := Builder{NoLines: true}
	var a Analysis
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.BlinkyELF), nil)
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

func TestErrors(t *testing.T) {
	for e := ErrNoLoadedSections; e <= ErrNoProgress; e++ {
		if strings.HasPrefix(e.Error(), "fpErr(") {
			t.Errorf("error %d has no text", e)
		}
	}
	var err error = ErrNoProgress
	if !errors.Is(err, ErrNoProgress) || errors.Is(err, build.ErrNoDebugLine) {
		t.Error("errors.Is")
	}
}

// TestToolchain checks an analysis names the toolchain the binary records,
// as debug/elf and debug/buildinfo read it.
func TestToolchain(t *testing.T) {
	b := Builder{NoLines: true}
	var a Analysis
	release := regexp.MustCompile(`^(?:TinyGo version |go)(\d+\.\d+(?:\.\d+)?)`)

	bin := elftest.Tinyboot(t, elftest.BlinkyELF)
	analyze(t, &b, &a, bin, nil)
	f, err := elf.NewFile(bytes.NewReader(bin))
	if err != nil {
		t.Fatal(err)
	}
	comment, err := f.Section(".comment").Data()
	if err != nil {
		t.Fatal(err)
	}
	var want string
	for _, entry := range bytes.Split(comment, []byte{0}) {
		if m := release.FindSubmatch(entry); m != nil && want == "" {
			want = "tinygo-" + string(m[1])
		}
	}
	if got := string(a.Bytes(a.Toolchain)); want == "" || got != want {
		t.Errorf("blinky: toolchain %q, want %q", got, want)
	}

	// This test, built by Go's gc toolchain, which records its release in
	// .go.buildinfo and writes no .comment.
	if info, err := buildinfo.ReadFile(os.Args[0]); err == nil && release.MatchString(info.GoVersion) {
		exe, err := os.ReadFile(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := elf.NewFile(bytes.NewReader(exe)); err == nil {
			analyze(t, &b, &a, exe, nil)
			want := "go-" + release.FindStringSubmatch(info.GoVersion)[1]
			if got := string(a.Bytes(a.Toolchain)); got != want {
				t.Errorf("test binary: toolchain %q, want %q", got, want)
			}
		}
	}

	// A WebAssembly module records none.
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.TinyWasm), nil)
	if a.Toolchain.n != 0 {
		t.Errorf("wasm: toolchain %q", a.Bytes(a.Toolchain))
	}
}

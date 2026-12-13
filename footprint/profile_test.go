package footprint

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/soypat/archive/zlib"
	"github.com/soypat/memci/internal/elftest"
)

// profileFixtures are tinyboot's binaries bindiff is tested on, and the
// others analyses are.
var profileFixtures = []string{
	"testdata/blink.elf",
	"testdata/helloc.elf",
	elftest.BlinkyELF,
	elftest.TinyWasm,
	elftest.RelocObj,
}

// bindiffEntry is an entry of bindiff's -json output.
type bindiffEntry struct {
	Name    string `json:"name"`
	Section string `json:"section"`
	Pos     struct {
		File string `json:"file"`
		Line uint32 `json:"line"`
	} `json:"pos"`
	New int64 `json:"new"`
}

type identity struct {
	section, name string
	line          uint32
}

// TestProfileMatchesBindiff checks every kind of profile, of the file and of
// memory, against what tinyboot's bindiff -- the command these profiles were
// ported from, built from the version memci requires -- makes of the same
// binary. Source files are compared as Builder names them.
func TestProfileMatchesBindiff(t *testing.T) {
	if testing.Short() {
		t.Skip("builds bindiff")
	}
	bindiff := filepath.Join(t.TempDir(), "bindiff")
	if out, err := exec.Command("go", "build", "-o", bindiff, "github.com/soypat/tinyboot/cmd/bindiff").CombinedOutput(); err != nil {
		t.Fatalf("building bindiff: %v\n%s", err, out)
	}
	var zr zlib.Reader
	if err := zr.Configure(zlib.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	b := Builder{Zlib: &zr}
	var a Analysis
	var p Profile
	for _, fixture := range profileFixtures {
		bin := elftest.Tinyboot(t, fixture)
		analyze(t, &b, &a, bin, nil)
		if err := b.LinesErr(); err != nil && fixture != "testdata/helloc.elf" {
			t.Errorf("%s: lines: %v", fixture, err)
		}
		// Symbols sharing an address and a size are aliases, and which of
		// them a profile names is arbitrary: bindiff leaves it to an unstable
		// sort. Each counts as the first of its group by name.
		alias := make(map[identity]string)
		groups := make(map[[3]uint64]string)
		for i := range a.Symbols {
			s := &a.Symbols[i]
			k := [3]uint64{uint64(s.Sec), s.Off, s.Size}
			if n, ok := groups[k]; !ok || string(a.Bytes(s.Name)) < n {
				groups[k] = string(a.Bytes(s.Name))
			}
		}
		for i := range a.Symbols {
			s := &a.Symbols[i]
			alias[identity{string(a.Bytes(a.Sections[s.Sec].Name)), string(a.Bytes(s.Name)), 0}] =
				groups[[3]uint64{uint64(s.Sec), s.Off, s.Size}]
		}
		canonical := func(kind Kind, id identity) identity {
			if n, ok := alias[id]; ok && kind == KindSymbol {
				id.name = n
			}
			return id
		}
		for kind := KindSegment; kind <= KindLine; kind++ {
			for _, mem := range []bool{false, true} {
				name := fmt.Sprintf("%s/%v/mem=%v", filepath.Base(fixture), kind, mem)
				args := []string{"-json", "-kind=" + kind.String()}
				if mem {
					args = append(args, "-mem")
				}
				out, err := exec.Command(bindiff, append(args, "profile", elftest.TinybootPath(t, fixture))...).Output()
				perr := a.Profile(&p, kind, mem)
				if (err != nil) != (perr != nil) {
					t.Errorf("%s: bindiff: %v; Profile: %v", name, err, perr)
					continue
				} else if err != nil {
					continue
				}
				var rep struct{ Entries []bindiffEntry }
				if err := json.Unmarshal(out, &rep); err != nil {
					t.Fatal(name, err)
				}
				want := make(map[identity]int64)
				var wantTotal int64
				for _, e := range rep.Entries {
					id := identity{section: e.Section, name: e.Name}
					if kind == KindFile || kind == KindLine {
						if e.Pos.File != "" {
							id.name = string(b.sourcePath([]byte(e.Pos.File)))
						}
						id.line = e.Pos.Line
					}
					want[canonical(kind, id)] += e.New
					wantTotal += e.New
				}
				got := make(map[identity]int64)
				for i := range p.Entries {
					e := &p.Entries[i]
					id := identity{string(p.Bytes(e.Section)), string(p.Bytes(e.Name)), e.Line}
					if _, dup := got[id]; dup {
						t.Errorf("%s: %+v twice", name, id)
					}
					got[canonical(kind, id)] += e.Size
					if i > 0 {
						q := &p.Entries[i-1]
						if compareIdentity(p.Bytes(q.Section), p.Bytes(q.Name), q.Line, p.Bytes(e.Section), p.Bytes(e.Name), e.Line) >= 0 {
							t.Errorf("%s: entries out of order at %d", name, i)
						}
					}
				}
				var diffs []string
				for id, n := range want {
					if got[id] != n {
						diffs = append(diffs, fmt.Sprintf("%+v: %d, bindiff %d", id, got[id], n))
					}
				}
				for id, n := range got {
					if _, ok := want[id]; !ok && n != 0 {
						diffs = append(diffs, fmt.Sprintf("%+v: %d, bindiff has none", id, n))
					}
				}
				slices.Sort(diffs)
				if len(diffs) > 0 || p.Total() != wantTotal {
					t.Errorf("%s: total %d, bindiff %d; %d entries differ:\n%s", name, p.Total(), wantTotal,
						len(diffs), strings.Join(diffs[:min(len(diffs), 10)], "\n"))
				}
				if len(rep.Entries) == 0 && kind != KindSegment {
					t.Errorf("%s: bindiff has no entries", name)
				}
			}
		}
	}
}

// TestDiff checks that Diff pairs every entry of two profiles exactly once, in
// identity order, and that a profile diffed with itself pairs each entry with
// its own.
func TestDiff(t *testing.T) {
	var b Builder
	var x, y Analysis
	analyze(t, &b, &x, elftest.Tinyboot(t, "testdata/blink.elf"), nil)
	analyze(t, &b, &y, elftest.Tinyboot(t, elftest.BlinkyELF), nil)
	var base, head Profile
	for kind := KindSegment; kind <= KindLine; kind++ {
		if err := x.Profile(&base, kind, true); err != nil {
			t.Fatal(err)
		}
		if err := y.Profile(&head, kind, true); err != nil {
			t.Fatal(err)
		}
		changes := Diff(nil, &base, &head)
		seenBase := make([]int, len(base.Entries))
		seenHead := make([]int, len(head.Entries))
		var both, sumBase, sumHead int64
		for i, c := range changes {
			if c.Base < 0 && c.Head < 0 {
				t.Fatalf("%v: change %d pairs nothing", kind, i)
			}
			if c.Base >= 0 {
				seenBase[c.Base]++
				sumBase += base.Entries[c.Base].Size
			}
			if c.Head >= 0 {
				seenHead[c.Head]++
				sumHead += head.Entries[c.Head].Size
			}
			if c.Base >= 0 && c.Head >= 0 {
				both++
				eb, eh := &base.Entries[c.Base], &head.Entries[c.Head]
				if compareIdentity(base.Bytes(eb.Section), base.Bytes(eb.Name), eb.Line,
					head.Bytes(eh.Section), head.Bytes(eh.Name), eh.Line) != 0 {
					t.Errorf("%v: change %d pairs %s with %s", kind, i, base.Bytes(eb.Name), head.Bytes(eh.Name))
				}
			}
		}
		if !slices.Equal(seenBase, slices.Repeat([]int{1}, len(seenBase))) ||
			!slices.Equal(seenHead, slices.Repeat([]int{1}, len(seenHead))) {
			t.Errorf("%v: an entry paired other than once", kind)
		}
		if sumBase != base.Total() || sumHead != head.Total() {
			t.Errorf("%v: changes sum to %d/%d, profiles to %d/%d", kind, sumBase, sumHead, base.Total(), head.Total())
		}
		if kind != KindSegment && (both == 0 || both == int64(len(changes))) {
			t.Errorf("%v: %d of %d changes in both: the binaries no longer test both", kind, both, len(changes))
		}
		for i, c := range Diff(nil, &head, &head) {
			if c.Base != int32(i) || c.Head != int32(i) {
				t.Fatalf("%v: self diff %d is %+v", kind, i, c)
			}
		}
	}
}

func TestProfileAllocs(t *testing.T) {
	var b Builder
	var a Analysis
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.BlinkyELF), nil)
	var base, head Profile
	var changes []Change
	for kind := KindSegment; kind <= KindLine; kind++ {
		run := func() {
			if err := a.Profile(&base, kind, false); err != nil {
				t.Fatal(err)
			}
			if err := a.Profile(&head, kind, true); err != nil {
				t.Fatal(err)
			}
			changes = Diff(changes[:0], &base, &head)
		}
		run()
		if n := testing.AllocsPerRun(5, run); n != 0 {
			t.Errorf("%v: Profile+Diff: %v allocations, want 0", kind, n)
		}
	}
}

func TestProfileErrors(t *testing.T) {
	var b Builder
	var a Analysis
	var p Profile
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.TinyWasm), nil)
	if err := a.Profile(&p, KindSection, true); err != ErrWasmMemory {
		t.Error(err)
	}
	if err := a.Profile(&p, KindSegment, false); err != ErrWasmSegment {
		t.Error(err)
	}
	if err := a.Profile(&p, KindLine+1, false); err != ErrUnknownKind {
		t.Error(err)
	}
	for k := KindSegment; k <= KindLine; k++ {
		if got, err := ParseKind(k.String()); got != k || err != nil {
			t.Errorf("ParseKind(%q) = %v, %v", k, got, err)
		}
	}
	if _, err := ParseKind("symbols"); err != ErrUnknownKind {
		t.Error(err)
	}
}

func TestPackageOf(t *testing.T) {
	var p Profile
	for _, tc := range []struct{ sym, want string }{
		// TinyGo, package-qualified.
		{"runtime.alloc", "runtime"},
		{"internal/task.Pause", "internal/task"},
		{"main.main", "main"},
		// Method symbols carry a receiver in parentheses.
		{"(*internal/task.Queue).Pop", "internal/task"},
		{"(internal/task.Queue).Push", "internal/task"},
		// A package path may itself contain dots; the boundary is the first
		// dot after the last slash, not the last dot overall.
		{"github.com/soypat/tinyboot.Func", "github.com/soypat/tinyboot"},
		// Compiler-generated symbols, marked with '$'.
		{"machine$alloc.38", "machine"},
		{"runtime.run$1$gowrapper", "runtime"},
		{"internal/task$string.3", "internal/task"},
		// C symbols have no package, nor does GCC's numeric discriminator on
		// a file-local symbol make one.
		{"_reset_handler", "[c]"},
		{"object.0", "[c]"},
		{"crlf_str.1", "[c]"},
		// Bracketed names: the remainder passes through, and placeholders for
		// unnamed WebAssembly items roll up by kind.
		{"[unattributed]", "[unattributed]"},
		{"[data 12]", "[data]"},
		{"[func 7]", "[func]"},
		// A spelled-out type must not supply the package boundary.
		{"reflect/types.type:named:internal/reflectlite.Kind", "reflect/types"},
		{"slices.symMergeCmpFunc[named:internal/fmtsort.KeyValue]", "slices"},
		{"internal/sync..dict.HashTrieMap[*internal/abi.Type,interface]", "internal/sync"},
		{"interface:{Error:func:{}{basic:string}}.Error$invoke", "[type]"},
		// gc's own linker symbols keep their prefix.
		{"go:func.*", "go:func"},
		{"go:string.*", "go:string"},
		{"type:*", "type"},
	} {
		if got := string(p.packageOf([]byte(tc.sym))); got != tc.want {
			t.Errorf("packageOf(%q) = %q, want %q", tc.sym, got, tc.want)
		}
	}
	for _, tc := range []struct{ sym, want string }{
		// Single-element paths: the first dot ends the package.
		{"runtime.alloc", "runtime"},
		{"time.__Duration_.Truncate", "time"},
		{"runtime.alloc_m.func1", "runtime"},
		// '/' arrives as '_'; the first dot after it ends the path.
		{"github.com_google_gopacket_layers.init", "github.com_google_gopacket_layers"},
		{"golang.zx2c4.com_wireguard_device.__Device_.Up", "golang.zx2c4.com_wireguard_device"},
		{"crypto_internal_fips140_nistec_fiat.p521Mul", "crypto_internal_fips140_nistec_fiat"},
		// The last element's dots are escaped as %2e, arriving as _2e.
		{"gopkg.in_yaml_2ev3.yaml_emitter_write_double_quoted_scalar", "gopkg.in_yaml_2ev3"},
		{"_rt0_wasm_wasip1", "[c]"},
		{"[data 99997]", "[data]"},
	} {
		if got := string(p.gcWasmPackageOf([]byte(tc.sym))); got != tc.want {
			t.Errorf("gcWasmPackageOf(%q) = %q, want %q", tc.sym, got, tc.want)
		}
	}
}

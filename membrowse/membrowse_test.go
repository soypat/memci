package membrowse

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/soypat/tinyboot/build"
	"github.com/soypat/tinyboot/build/xelf"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

var update = flag.Bool("update", false, "rewrite golden files")

// loadScript reads the linker script at path and the scripts it includes,
// which are named relative to the directory above path's, as TinyGo's targets
// name them.
func loadScript(t testing.TB, sc *xld.Script, path string, defsyms ...string) {
	t.Helper()
	sc.Reset(nil)
	for _, d := range defsyms {
		if err := sc.Defsym(d); err != nil {
			t.Fatal(err)
		}
	}
	parse := func(path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := sc.Parse(bytes.NewReader(data)); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	parse(path)
	root := filepath.Dir(filepath.Dir(path))
	for i := 0; i < sc.NumIncludes(); i++ {
		parse(filepath.Join(root, string(sc.Include(i))))
	}
	if err := sc.Resolve(); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, path string) *bytes.Reader {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(data)
}

func regionNamed(a *Analysis, name string) int32 {
	for i := range a.Regions {
		if string(a.Bytes(a.Regions[i].Name)) == name {
			return int32(i)
		}
	}
	return -1
}

func sectionNamed(a *Analysis, name string) *Section {
	for i := range a.Sections {
		if string(a.Bytes(a.Sections[i].Name)) == name {
			return &a.Sections[i]
		}
	}
	return nil
}

func analyzeNRF52(t testing.TB, b *Builder, dst *Analysis) {
	t.Helper()
	var sc xld.Script
	loadScript(t, &sc, "testdata/targets/nrf52.ld")
	if err := b.Analyze(dst, readFile(t, "testdata/pca10040-blinky.elf"), &sc); err != nil {
		t.Fatal(err)
	}
	if err := b.LinesErr(); err != nil {
		t.Fatal("lines:", err)
	}
}

func TestAnalyzeELF(t *testing.T) {
	var b Builder
	var a Analysis
	analyzeNRF52(t, &b, &a)
	if a.Format != xobj.FormatELF || a.Entry != 0xa69 {
		t.Errorf("format %v entry %#x", a.Format, a.Entry)
	}
	flash, ram := regionNamed(&a, "FLASH_TEXT"), regionNamed(&a, "RAM")
	if flash < 0 || ram < 0 || len(a.Regions) != 2 {
		t.Fatalf("regions: %d, FLASH_TEXT %d, RAM %d", len(a.Regions), flash, ram)
	}
	// Every loaded section, by run-time address; .data also by load address.
	for _, c := range []struct {
		name         string
		kind         string
		region, load int32
	}{
		{".text", "code", flash, -1},
		{".tinygo_stacksizes", "data", flash, -1},
		{".stack", "data", ram, -1},
		{".data", "data", ram, flash},
		{".bss", "data", ram, -1},
	} {
		s := sectionNamed(&a, c.name)
		if s == nil {
			t.Errorf("%s missing", c.name)
			continue
		}
		if s.Kind() != c.kind || s.Region != c.region || s.LoadRegion != c.load {
			t.Errorf("%s: kind %s region %d load %d, want %s %d %d", c.name, s.Kind(), s.Region, s.LoadRegion, c.kind, c.region, c.load)
		}
	}
	if len(a.Sections) != 5 {
		t.Errorf("%d sections, want 5", len(a.Sections))
	}
	if got := sectionNamed(&a, ".data").LMA; got != 0x10c8 {
		t.Errorf(".data LMA %#x", got)
	}
	// Used is what the sections placed in a region add up to.
	if got, want := a.Regions[flash].Used, uint64(0x10c4+4+4); got != want {
		t.Errorf("FLASH_TEXT used %d, want %d", got, want)
	}
	if got, want := a.Regions[ram].Used, uint64(0x800+4+0xe0); got != want {
		t.Errorf("RAM used %d, want %d", got, want)
	}
	if r := &a.Regions[ram]; r.Free() != 64<<10-int64(r.Used) || math.Abs(r.Utilization()-float64(r.Used)/(64<<10)*100) > 1e-9 {
		t.Errorf("RAM free %d utilization %v", r.Free(), r.Utilization())
	}

	var funcs, withFile int
	seen := map[string]bool{}
	for i := range a.Symbols {
		s := &a.Symbols[i]
		sec := &a.Sections[s.Sec]
		if s.Addr != sec.Addr+s.Off {
			t.Errorf("%s: address %#x, section at %#x + %#x", a.Bytes(s.Name), s.Addr, sec.Addr, s.Off)
		}
		if s.Func {
			funcs++
		}
		file := string(a.Bytes(s.File))
		if file == "" {
			if s.Line != 0 {
				t.Errorf("%s: line %d without a file", a.Bytes(s.Name), s.Line)
			}
			continue
		}
		withFile++
		seen[file] = true
		if s.Line == 0 || strings.Contains(file, "/./") || strings.Contains(file, "//") {
			t.Errorf("%s: %s:%d", a.Bytes(s.Name), file, s.Line)
		}
	}
	if funcs == 0 || withFile < funcs*3/4 {
		t.Errorf("%d of %d functions have a source file", withFile, funcs)
	}
	t.Logf("%d symbols, %d functions, %d with a source file, %d files", len(a.Symbols), funcs, withFile, len(seen))
}

func TestInferredRegions(t *testing.T) {
	var b Builder
	var a Analysis
	if err := b.Analyze(&a, readFile(t, "testdata/pca10040-blinky.elf"), nil); err != nil {
		t.Fatal(err)
	}
	var names []string
	for i := range a.Regions {
		if !a.Regions[i].Inferred {
			t.Errorf("region %d not inferred", i)
		}
		names = append(names, string(a.Bytes(a.Regions[i].Name)))
	}
	want := []string{
		"Flash (inferred)",
		"RAM (inferred) @0x10c4",
		"RAM (inferred) @0x20000000",
		"RAM (inferred) @0x20000800",
		"RAM (inferred) @0x20000808",
	}
	if !slices.Equal(names, want) {
		t.Errorf("regions %q, want %q", names, want)
	}
	for i := range a.Sections {
		if s := &a.Sections[i]; s.Region < 0 || s.LoadRegion >= 0 {
			t.Errorf("%s: region %d load %d", a.Bytes(s.Name), s.Region, s.LoadRegion)
		}
	}
}

func TestAnalyzeWasm(t *testing.T) {
	var b Builder
	var a Analysis
	if err := b.Analyze(&a, readFile(t, "testdata/tiny.wasm"), nil); err != nil {
		t.Fatal(err)
	}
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
	analyzeNRF52(t, &b, &x)
	analyzeNRF52(t, &b, &y)
	if !x.Equal(&y) || !y.Equal(&x) {
		t.Error("same binary not equal")
	}
	if err := b.Analyze(&z, readFile(t, "testdata/pca10040-blinky.elf"), nil); err != nil {
		t.Fatal(err)
	}
	if x.Equal(&z) {
		t.Error("equal with different regions")
	}
	y.Symbols[len(y.Symbols)/2].Size++
	if x.Equal(&y) {
		t.Error("equal with a symbol resized")
	}
	if err := b.Analyze(&z, readFile(t, "testdata/tiny.wasm"), nil); err != nil {
		t.Fatal(err)
	}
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
	if err := b.Analyze(&a, readFile(t, "testdata/gz-reloc.o"), nil); err != nil {
		t.Fatal(err)
	}
	if len(a.Regions) != 0 || len(a.Sections) == 0 || a.FileType != xelf.TypeRelocatable {
		t.Errorf("object file: %d regions, %d sections, type %v", len(a.Regions), len(a.Sections), a.FileType)
	}
	for i := range a.Sections {
		if a.Sections[i].Region != -1 {
			t.Errorf("%s placed", a.Bytes(a.Sections[i].Name))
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

func TestReportJSON(t *testing.T) {
	var b Builder
	var a Analysis
	analyzeNRF52(t, &b, &a)
	a.SetToolchain("tinygo-0.40.0")
	r := Report{Meta: testMeta(), Analysis: &a}
	body := r.AppendJSON(nil)
	golden := "testdata/pca10040.upload.json"
	if *update {
		var buf bytes.Buffer
		json.Indent(&buf, body, "", "  ")
		os.WriteFile(golden, append(buf.Bytes(), '\n'), 0o644)
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, compact.Bytes()) {
		t.Errorf("body differs from %s; run go test -update and review the diff", golden)
	}

	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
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
	if ma["architecture"] != "ARM" || ma["machine"] != "EM_ARM" || ma["file_type"] != "ET_EXEC" ||
		ma["entry_point"] != float64(0xa69) || ma["toolchain"] != "tinygo-0.40.0" {
		t.Errorf("memory_analysis: %v %v %v %v %v", ma["architecture"], ma["machine"], ma["file_type"], ma["entry_point"], ma["toolchain"])
	}
	layout := keys(t, "memory_layout", ma["memory_layout"], "FLASH_TEXT", "RAM")
	ram := keys(t, "RAM", layout["RAM"], "address", "limit_size", "used_size", "free_size", "utilization_percent", "type", "sections")
	if ram["type"] != "rwx" || ram["used_size"] != float64(0x8e4) || len(ram["sections"].([]any)) != 3 {
		t.Errorf("RAM: %v", ram)
	}
	flash := layout["FLASH_TEXT"].(map[string]any)
	fsecs := flash["sections"].([]any)
	if flash["type"] != "rw" || len(fsecs) != 3 {
		t.Fatalf("FLASH_TEXT: %v", flash)
	}
	data := keys(t, "section", fsecs[2], "name", "address", "size", "type")
	if data["name"] != ".data" || data["address"] != float64(0x10c8) || data["type"] != "data" {
		t.Errorf(".data load image: %v", data)
	}
	syms := ma["symbols"].([]any)
	if len(syms) != len(a.Symbols) {
		t.Fatalf("%d symbols, want %d", len(syms), len(a.Symbols))
	}
	keys(t, "symbol", syms[0], "name", "address", "size", "type", "binding", "section", "source_file", "source_line")
	phs := ma["program_headers"].([]any)
	if len(phs) != 6 {
		t.Fatalf("%d program headers", len(phs))
	}
	ph := keys(t, "program header", phs[0], "type", "offset", "virt_addr", "phys_addr", "file_size", "mem_size", "flags", "align")
	if ph["type"] != "PT_LOAD" || ph["flags"] != "RX" {
		t.Errorf("program header: %v", ph)
	}
	if ph := phs[5].(map[string]any); ph["type"] != "PT_GNU_STACK" || ph["flags"] != "RW" {
		t.Errorf("program header: %v", ph)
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
	loadScript(t, &sc, "testdata/targets/nrf52.ld")
	bin := readFile(t, "testdata/pca10040-blinky.elf")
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

func TestLinesSkipped(t *testing.T) {
	b := Builder{NoLines: true}
	var a Analysis
	if err := b.Analyze(&a, readFile(t, "testdata/pca10040-blinky.elf"), nil); err != nil {
		t.Fatal(err)
	}
	for i := range a.Symbols {
		if a.Symbols[i].File.Len() != 0 {
			t.Fatal("NoLines attributed a source file")
		}
	}
	// A root trims the paths beneath it.
	b = Builder{}
	analyzeNRF52(t, &b, &a)
	var file string
	for i := range a.Symbols {
		if f := a.Bytes(a.Symbols[i].File); bytes.HasPrefix(f, []byte("/")) {
			file = string(f)
			break
		}
	}
	if file == "" {
		t.Skip("no absolute source paths to trim")
	}
	root := filepath.Dir(file)
	b.SourceRoot = root + "/"
	analyzeNRF52(t, &b, &a)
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

func TestTrimRoot(t *testing.T) {
	for _, c := range []struct{ name, root, want string }{
		{"/src/a/b.go", "/src", "a/b.go"},
		{"/src/a/b.go", "/src/", "a/b.go"},
		{"/src/a/b.go", "", "/src/a/b.go"},
		{"/srcx/b.go", "/src", "/srcx/b.go"},
		{"/src", "/src", "/src"},
		{"/src/", "/src", "/src/"},
		{"/", "/", "/"},
		{"/a/b.go", "/", "a/b.go"},
	} {
		if got := string(trimRoot([]byte(c.name), c.root)); got != c.want {
			t.Errorf("trimRoot(%q, %q) = %q, want %q", c.name, c.root, got, c.want)
		}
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

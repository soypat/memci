package membrowse

import (
	"bytes"
	"debug/elf"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/elftest"
	"github.com/soypat/tinyboot/build"
	"github.com/soypat/tinyboot/build/xld"
)

func analyze(t testing.TB, b *footprint.Builder, dst *footprint.Analysis, bin []byte, layout *xld.Script) {
	t.Helper()
	if err := b.Analyze(dst, bytes.NewReader(bin), int64(len(bin)), layout); err != nil {
		t.Fatal(err)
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
			PRAuthor:      "gopher",
			Forced:        true,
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
	bin := elftest.Tinyboot(t, elftest.BlinkyELF)
	o := elftest.NewOracle(t, bin)
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	var b footprint.Builder
	var a footprint.Analysis
	analyze(t, &b, &a, bin, &sc)
	a.SetToolchain("tinygo-0.40.0")
	r := Report{Meta: testMeta(), Analysis: AppendAnalysis(nil, &a)}
	body := r.AppendJSON(nil)

	// The body holds exactly the fields upload.md documents.
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("%v:\n%s", err, body)
	}
	top := keys(t, "body", doc, "metadata", "memory_analysis")
	meta := keys(t, "metadata", top["metadata"], "target_name", "analysis_version", "identical", "build_failed", "repository", "git")
	if repo := keys(t, "repository", meta["repository"], "name", "default_branch"); repo["name"] != "owner/repo" || repo["default_branch"] != "main" {
		t.Errorf("repository: %v", repo)
	}
	git := keys(t, "git", meta["git"], "commit_hash", "commit_message", "commit_timestamp", "base_commit_hash",
		"branch_name", "repository", "default_branch", "author_name", "author_email", "pr_number", "pr_name",
		"pr_author_name", "forced", "tags", "ancestry")
	if git["pr_number"] != "123" || git["commit_timestamp"] != "2026-12-01T12:00:00Z" || git["pr_author_name"] != "gopher" ||
		git["forced"] != true || git["commit_message"] != r.Meta.Git.Message || len(git["ancestry"].([]any)) != 2 {
		t.Errorf("git: %v", git)
	}
	// A push, as most are, names no pull request and is not forced. A
	// repository not known is not named.
	m := testMeta()
	m.Git.PRNumber, m.Git.Forced, m.Git.Repository = 0, false, ""
	var push any
	if err := json.Unmarshal(m.AppendJSON(nil), &push); err != nil {
		t.Fatal(err)
	}
	keys(t, "push metadata", push, "target_name", "analysis_version", "identical", "build_failed", "git")
	keys(t, "push git", push.(map[string]any)["git"], "commit_hash", "commit_message", "commit_timestamp", "base_commit_hash",
		"branch_name", "default_branch", "author_name", "author_email", "tags", "ancestry")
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
	if g.Architecture != "ARM" || g.Machine != o.F.Machine.String() || g.FileType != o.F.Type.String() ||
		g.EntryPoint != o.F.Entry || g.Toolchain != "tinygo-0.40.0" {
		t.Errorf("memory_analysis: %s %s %s %#x %s", g.Architecture, g.Machine, g.FileType, g.EntryPoint, g.Toolchain)
	}
	// Region types are the MEMORY attributes, in rwx order.
	types := map[string]string{"FLASH_TEXT": "rw", "RAM": "rwx"}
	for i := range sc.NumRegions() {
		name, region := string(sc.RegionName(i)), sc.Region(i)
		var want []uploadSection
		var used uint64
		for _, s := range o.Secs {
			if !s.Alloc {
				continue // Only sections occupying memory are reported.
			}
			if elftest.Holding(&sc, s.Addr) == int32(i) {
				want = append(want, uploadSection{s.Name, s.Addr, s.MemSize, s.Kind})
				used += s.MemSize
			}
			if s.FileSize > 0 && s.LMA != s.Addr && elftest.Holding(&sc, s.LMA) == int32(i) {
				want = append(want, uploadSection{s.Name, s.LMA, s.FileSize, s.Kind})
				used += s.FileSize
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
	var syms []elftest.Symbol
	var symIdx []int // Index of each of syms in a.Symbols, which lists them all.
	for i, s := range o.Syms {
		if s.Alloc {
			syms = append(syms, s)
			symIdx = append(symIdx, i)
		}
	}
	if len(g.Symbols) != len(syms) {
		t.Fatalf("%d symbols, debug/elf has %d in memory of %d", len(g.Symbols), len(syms), len(o.Syms))
	}
	for i, want := range syms {
		s := &g.Symbols[i]
		typ := strings.TrimPrefix(want.Type.String(), "STT_")
		pos := &a.Symbols[symIdx[i]] // Positions are TestSourceLines' to check.
		// The address is the ELF symbol value, as upload.md's example and the
		// membrowse CLI give it: odd for a Thumb function.
		if s.Name != want.Name || s.Address != want.Value || s.Size != want.Size || s.Type != typ ||
			s.Binding != strings.TrimPrefix(want.Bind.String(), "STB_") || s.Section != want.Sec ||
			s.SourceFile != string(a.Bytes(pos.File)) || s.SourceLine != pos.Line {
			t.Errorf("symbol %d: %+v, want %+v", i, *s, want)
		}
	}
	if len(g.ProgramHeaders) != len(o.F.Progs) {
		t.Fatalf("%d program headers, debug/elf has %d", len(g.ProgramHeaders), len(o.F.Progs))
	}
	for i, want := range o.F.Progs {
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
	var b footprint.Builder
	var a footprint.Analysis
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	analyze(t, &b, &a, elftest.Tinyboot(t, elftest.BlinkyELF), &sc)
	r := Report{Meta: testMeta()}
	var analysis, body []byte
	if n := testing.AllocsPerRun(5, func() {
		analysis = AppendAnalysis(analysis[:0], &a)
		r.Analysis = analysis
		body = r.AppendJSON(body[:0])
	}); n != 0 {
		t.Errorf("AppendAnalysis+AppendJSON: %v allocations, want 0", n)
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

// TestAnalysisJSON checks analyses without a linker script, of a WebAssembly
// module and of an object file nothing is placed in, encode as JSON, and that
// two analyses of one binary encode alike, which is what makes a report
// identical to its parent's.
func TestAnalysisJSON(t *testing.T) {
	var b footprint.Builder
	var x, y footprint.Analysis
	for _, bin := range []string{elftest.BlinkyELF, elftest.TinyWasm, elftest.RelocObj} {
		analyze(t, &b, &x, elftest.Tinyboot(t, bin), nil)
		if body := AppendAnalysis(nil, &x); !json.Valid(body) {
			t.Errorf("%s: invalid JSON:\n%s", bin, body)
		}
	}
	var sc xld.Script
	elftest.ParseScript(t, &sc, elftest.NRF52Script)
	blinky := elftest.Tinyboot(t, elftest.BlinkyELF)
	analyze(t, &b, &x, blinky, &sc)
	analyze(t, &b, &y, blinky, &sc)
	if !bytes.Equal(AppendAnalysis(nil, &x), AppendAnalysis(nil, &y)) {
		t.Error("one binary encodes two ways")
	}
	analyze(t, &b, &y, blinky, nil)
	if bytes.Equal(AppendAnalysis(nil, &x), AppendAnalysis(nil, &y)) {
		t.Error("encodes alike with different regions")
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

	var met Response[MetricsResult]
	if err := DecodeResponse([]byte(`{"success": false, "error": "nope"}`), &met); err != nil || met.Success || met.Error != "nope" {
		t.Errorf("%v %+v", err, met)
	}
	if err := DecodeResponse([]byte(`{"success": true} trailing`), &met); err == nil {
		t.Error("trailing data accepted")
	}
}

func TestErrors(t *testing.T) {
	for e := ErrMetricsFull; e <= ErrAncestryFull; e++ {
		if strings.HasPrefix(e.Error(), "mbErr(") {
			t.Errorf("error %d has no text", e)
		}
	}
	var err error = ErrBadHash
	if !errors.Is(err, ErrBadHash) || errors.Is(err, build.ErrNoDebugLine) {
		t.Error("errors.Is")
	}
}

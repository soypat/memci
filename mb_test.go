package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/xld"
)

// writeFiles writes each file under dir, at its slash-separated name.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadScript(t *testing.T) {
	// TinyGo's layout: a target includes another as "targets/<name>.ld",
	// relative to the directory above both.
	tinygo := t.TempDir()
	writeFiles(t, tinygo, map[string]string{
		"targets/nrf52.ld": `
MEMORY
{
    FLASH_TEXT (rw) : ORIGIN = 0x00000000, LENGTH = 512K /* .text */
    RAM (xrw)       : ORIGIN = 0x20000000, LENGTH = 64K
}
_stack_size = 2K;
INCLUDE "targets/arm.ld"
`,
		"targets/arm.ld": `_heap_end = ORIGIN(RAM) + LENGTH(RAM);`,
	})
	t.Setenv("MEMCI_TEST_LD", tinygo)
	var sc xld.Script
	for _, c := range []struct{ ld, dir string }{
		{"targets/nrf52.ld", tinygo},
		{"$MEMCI_TEST_LD/targets/nrf52.ld", t.TempDir()},
		{filepath.Join(tinygo, "targets", "nrf52.ld"), t.TempDir()},
	} {
		if err := loadScript(&sc, target{LD: c.ld}, c.dir); err != nil {
			t.Fatal(c.ld, err)
		}
		if sc.NumRegions() != 2 || sc.NumIncludes() != 1 {
			t.Fatalf("%s: %d regions, %d includes", c.ld, sc.NumRegions(), sc.NumIncludes())
		}
		if r := sc.Region(sc.RegionIndex([]byte("RAM"))); r.Origin != 0x20000000 || r.Length != 64<<10 {
			t.Errorf("%s: RAM %+v", c.ld, r)
		}
		// Only the included script defines it.
		if v, err := sc.Symbol("_heap_end"); err != nil || v != 0x20010000 {
			t.Errorf("%s: _heap_end %#x, %v", c.ld, v, err)
		}
	}
	if err := loadScript(&sc, target{LD: "missing.ld"}, tinygo); !os.IsNotExist(err) {
		t.Errorf("missing script: %v", err)
	}

	// An include found beside the script, one found only in the checkout,
	// and one found nowhere, which is left out.
	checkout := t.TempDir()
	writeFiles(t, checkout, map[string]string{
		"fw/board/fw.ld":     "INCLUDE \"memory.ld\"\nINCLUDE \"ld/flash.ld\"\n",
		"fw/board/memory.ld": `MEMORY { FLASH (rx) : ORIGIN = 0x10000000, LENGTH = __flash_size }`,
		"fw/board/bare.ld":   "INCLUDE \"memory.ld\"\nINCLUDE \"missing.ld\"\n",
		"ld/flash.ld":        `__flash_size = 1M;`,
	})
	for _, c := range []struct {
		ld     string
		defsym []string
		length uint64 // 0: resolving fails.
	}{
		{"fw/board/fw.ld", nil, 1 << 20},
		{"fw/board/bare.ld", nil, 0},
		{"fw/board/bare.ld", []string{"__flash_size=2048K"}, 2 << 20},
	} {
		err := loadScript(&sc, target{LD: c.ld, Defsym: c.defsym}, checkout)
		if c.length == 0 {
			if err == nil {
				t.Errorf("%s: undefined symbol resolved", c.ld)
			}
			continue
		}
		if err != nil {
			t.Fatal(c.ld, err)
		}
		if r := sc.Region(0); sc.NumRegions() != 1 || r.Origin != 0x10000000 || r.Length != c.length {
			t.Errorf("%s %v: %d regions, FLASH %+v", c.ld, c.defsym, sc.NumRegions(), r)
		}
	}
}

func TestParseTargetsMembrowse(t *testing.T) {
	for _, c := range []struct {
		fields    string // Added to a target with a build and an elf.
		artifacts artifactSet
		err       string // In the error; "" for none.
	}{
		{fields: `"membrowse": true, "ld": "targets/nrf52.ld", "defsym": ["_stack_size=4K"]`},
		{fields: `"ld": "targets/nrf52.ld"`, err: `needs "membrowse": true`},
		{fields: `"defsym": ["_stack_size=4K"]`, err: `needs "membrowse": true`},
		{fields: `"upload_artifacts": []`},
		{fields: `"upload_artifacts": ["elf", "elf"]`, artifacts: artifactELF},
		{fields: `"upload_artifacts": ["bindiff", "elf"]`, artifacts: artifactELF | artifactBindiff},
		{fields: `"upload_artifacts": ["all", "elf"]`, artifacts: artifactAll},
		// The upload body always rides in the report's artifact.
		{fields: `"membrowse": true, "upload_artifacts": ["membrowse"]`, err: `unknown upload_artifacts entry "membrowse"`},
		{fields: `"upload_artifacts": ["ram"]`, err: `unknown upload_artifacts entry "ram"`},
		{fields: `"upload_artifacts": "elf"`, err: "cannot unmarshal"},
	} {
		got, err := parseTargets(`[{"build": "tinygo build -o fw.elf", "elf": "fw.elf", ` + c.fields + `}]`)
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.fields, err)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: error %v, want one saying %q", c.fields, err, c.err)
		case err == nil && got[0].artifacts != c.artifacts:
			t.Errorf("%s: artifacts %b, want %b", c.fields, got[0].artifacts, c.artifacts)
		}
	}
}

func TestBenchMetrics(t *testing.T) {
	head := map[key]*Metrics{
		{"example.com/m/pkg", "BenchmarkA"}:                       {BytesPerOp: []float64{10, 12, 11}, AllocsPerOp: []float64{1, 1, 1}},
		{"example.com/m", "BenchmarkB"}:                           {BytesPerOp: []float64{0}, AllocsPerOp: []float64{0}},
		{"example.com/m", "Benchmark" + strings.Repeat("X", 100)}: {AllocsPerOp: []float64{3}},
	}
	reqs := benchMetrics(head, "example.com/m", "fw", membrowse.Hash{1})
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	r := &reqs[0]
	var names []string
	for i := range r.Len() {
		names = append(names, string(r.Metric(i).Name())+"="+string(r.Metric(i).Unit()))
	}
	// The name too long for the portal is left out; the rest come sorted.
	want := "BenchmarkB B/op=B/op,BenchmarkB allocs/op=allocs/op,pkg.BenchmarkA B/op=B/op,pkg.BenchmarkA allocs/op=allocs/op"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("metrics %s\nwant    %s", got, want)
	}
	if v := r.Metric(2).Value; v != 11 {
		t.Errorf("median %v", v)
	}
	if r.Target != "fw" || r.Commit != (membrowse.Hash{1}) {
		t.Errorf("target %q commit %v", r.Target, r.Commit)
	}

	// The portal's limit per request splits the metrics.
	many := map[key]*Metrics{}
	for i := range 150 {
		many[key{"m", "Benchmark" + strconv.Itoa(i)}] = &Metrics{BytesPerOp: []float64{1}, AllocsPerOp: []float64{1}}
	}
	reqs = benchMetrics(many, "m", "fw", membrowse.Hash{})
	if len(reqs) != 2 || reqs[0].Len() != membrowse.MaxMetrics || reqs[1].Len() != 300-membrowse.MaxMetrics {
		t.Errorf("%d requests", len(reqs))
	}
}

func TestChangeRows(t *testing.T) {
	old := int64(3900)
	rows := changeRows("fw", &membrowse.ChangeSet{
		Added:    []membrowse.Change{{Name: "a.c", Size: 512}},
		Removed:  []membrowse.Change{{Name: "b.c", Size: 100}},
		Modified: []membrowse.Change{{Name: "main.c", Size: 4096, Old: &membrowse.ChangeOld{Size: &old}}},
		Moved:    []membrowse.Change{{Name: "f", Size: 8, Old: &membrowse.ChangeOld{}}},
	})
	if len(rows) != 4 {
		t.Fatalf("%d rows", len(rows))
	}
	if r := rows[0]; !r.Added() || r.Delta() != 512 {
		t.Errorf("added %+v", r)
	}
	if r := rows[1]; !r.Removed() || r.Delta() != -100 {
		t.Errorf("removed %+v", r)
	}
	if r := rows[2]; r.Delta() != 196 || r.Added() || r.Removed() {
		t.Errorf("modified %+v", r)
	}
	if r := rows[3]; r.Delta() != 0 {
		t.Errorf("moved %+v", r)
	}
}

func TestFileSafe(t *testing.T) {
	if got := fileSafe("a/b\nc"); got != "a_b_c" {
		t.Error(got)
	}
}

// checkMembrowseDir checks the bodies an end to end run left in dir.
func checkMembrowseDir(t *testing.T, dir, target string, metrics ...string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, target+".upload.json"))
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		Metadata struct {
			Target    string `json:"target_name"`
			Identical bool   `json:"identical"`
			Git       struct {
				Commit string `json:"commit_hash"`
			} `json:"git"`
		} `json:"metadata"`
		Analysis *struct {
			Layout  map[string]json.RawMessage `json:"memory_layout"`
			Symbols []struct {
				Name string `json:"name"`
				File string `json:"source_file"`
			} `json:"symbols"`
		} `json:"memory_analysis"`
	}
	if err := json.Unmarshal(body, &up); err != nil {
		t.Fatal(err)
	}
	if up.Metadata.Target != target || len(up.Metadata.Git.Commit) != 40 || up.Analysis == nil {
		t.Fatalf("%s: %+v", target, up.Metadata)
	}
	var files int
	for _, s := range up.Analysis.Symbols {
		if s.File != "" {
			files++
			// Paths are relative to the checkout: neither absolute fixture
			// directory should show.
			if strings.Contains(s.File, "testdata/httpsrv") {
				t.Errorf("%s: source path %s", s.Name, s.File)
			}
		}
	}
	if len(up.Analysis.Layout) == 0 || files == 0 {
		t.Errorf("%s: %d regions, %d of %d symbols with a file", target, len(up.Analysis.Layout), files, len(up.Analysis.Symbols))
	}
	t.Logf("%s: %d bytes, %d regions, %d of %d symbols with a file", target, len(body), len(up.Analysis.Layout), files, len(up.Analysis.Symbols))
	if len(metrics) == 0 {
		return
	}
	body, err = os.ReadFile(filepath.Join(dir, "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range metrics {
		if !strings.Contains(string(body), m) {
			t.Errorf("metrics.json lacks %q:\n%s", m, body)
		}
	}
}

func TestAnalysisVersion(t *testing.T) {
	info := func(version string, settings ...debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: version}, Settings: settings}
	}
	rev := debug.BuildSetting{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"}
	dirty := debug.BuildSetting{Key: "vcs.modified", Value: "true"}
	clean := debug.BuildSetting{Key: "vcs.modified", Value: "false"}
	for _, c := range []struct {
		info *debug.BuildInfo
		ref  string
		want string
	}{
		{info("v1.2.3", rev), "v1", "v1.2.3"}, // go install memci@v1.2.3.
		{info("(devel)", rev), "v1", "v1"},    // Built by the action at a ref.
		{info("(devel)", rev, clean), "", "0123456789ab"},
		{info("(devel)", rev, dirty), "", "0123456789ab-dirty"},
		{info("(devel)"), "", ""}, // Nothing known: the field is left out.
		{info(""), "", ""},
	} {
		if got := analysisVersion(c.info, c.ref); got != c.want {
			t.Errorf("%+v %q: %q, want %q", c.info.Main, c.ref, got, c.want)
		}
	}
}

// TestGitMetadataForced checks a force push is reported as one, and that
// nothing else is.
func TestGitMetadataForced(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "a"})
	for _, c := range [][]string{{"git", "init", "-q"}, {"git", "add", "."},
		{"git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "fixture"}} {
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
	}
	event := filepath.Join(t.TempDir(), "event.json")
	writeFiles(t, filepath.Dir(event), map[string]string{"event.json": `{"forced": true, "repository": {"default_branch": "main"}}`})
	for _, c := range []struct {
		event string
		want  bool
	}{{"push", true}, {"pull_request", false}} {
		t.Setenv("GITHUB_EVENT_NAME", c.event)
		t.Setenv("GITHUB_EVENT_PATH", event)
		g, err := gitMetadata(config{}, dir)
		if err != nil {
			t.Fatal(err)
		}
		if g.Forced != c.want || g.DefaultBranch != "main" {
			t.Errorf("%s: forced %v, default branch %q", c.event, g.Forced, g.DefaultBranch)
		}
		m := membrowse.Metadata{Target: "x", Git: g}
		if got := strings.Contains(string(m.AppendJSON(nil)), `"forced":true`); got != c.want {
			t.Errorf("%s: body has forced: %v", c.event, got)
		}
	}
}

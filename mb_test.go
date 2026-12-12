package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build/xld"
)

func TestLoadScript(t *testing.T) {
	t.Setenv("MEMCI_TEST_LD", "membrowse/testdata")
	var sc xld.Script
	for _, ld := range []string{
		"membrowse/testdata/targets/nrf52.ld",
		"$MEMCI_TEST_LD/targets/nrf52.ld",
	} {
		// nrf52.ld includes "targets/arm.ld", relative to the directory above
		// it, as TinyGo's targets do.
		if err := loadScript(&sc, target{LD: ld}, "."); err != nil {
			t.Fatal(ld, err)
		}
		if sc.NumRegions() != 2 || sc.NumIncludes() != 1 {
			t.Fatalf("%s: %d regions, %d includes", ld, sc.NumRegions(), sc.NumIncludes())
		}
		if r := sc.Region(sc.RegionIndex([]byte("RAM"))); r.Origin != 0x20000000 || r.Length != 64<<10 {
			t.Errorf("RAM %+v", r)
		}
	}
	if err := loadScript(&sc, target{LD: "missing.ld"}, "."); !os.IsNotExist(err) {
		t.Errorf("missing script: %v", err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "fw.ld"), []byte(`MEMORY { FLASH (rx) : ORIGIN = 0x10000000, LENGTH = __flash_size }`), 0o644)
	if err := loadScript(&sc, target{LD: "fw.ld"}, dir); err == nil {
		t.Error("undefined symbol resolved")
	}
	if err := loadScript(&sc, target{LD: "fw.ld", Defsym: []string{"__flash_size=2048K"}}, dir); err != nil {
		t.Fatal(err)
	}
	if r := sc.Region(0); r.Length != 2<<20 {
		t.Errorf("FLASH %+v", r)
	}
}

func TestParseTargetsMembrowse(t *testing.T) {
	got, err := parseTargets(`[{"build": "tinygo build -o fw.elf", "elf": "fw.elf", "ld": "targets/nrf52.ld", "defsym": ["_stack_size=4K"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].LD != "targets/nrf52.ld" || len(got[0].Defsym) != 1 {
		t.Errorf("%+v", got[0])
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

package main

import (
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/soypat/memci/internal/jsonx"
	"github.com/soypat/memci/membrowse"
)

// fixtureConfig is the pipeline pointed at the httpsrv fixture, whose head copy
// allocates once more per call and links in encoding/json.
func fixtureConfig(t *testing.T) config {
	t.Helper()
	return config{
		baseDir: "testdata/httpsrv/base",
		headDir: "testdata/httpsrv/head",
		baseRef: "main", headRef: "pr",
		benchPattern: "./...",
		count:        "3",
		benchtime:    "500x",
		testTimeout:  "5m",
		targets:      ".",
		kind:         "package",
		marker:       defaultMarker,
		tolBytes:     8, tolPct: 1,
		top:          25,
		failOnGrowth: -1,
	}
}

// TestEndToEnd runs the real pipeline -- two go builds and two benchmark
// runs -- over the httpsrv fixture.
func TestEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds and benchmarks two checkouts")
	}
	cfg := fixtureConfig(t)
	// A listed target rather than the -targets sugar, which cannot ask for a
	// MemBrowse report or artifacts.
	cfg.targets = ""
	cfg.targetsJSON = `[{"name": "httpsrvfixture", "build": "go build -trimpath -buildvcs=false -o srv.elf .", "elf": "srv.elf",
		"membrowse": true, "upload_artifacts": ["elf"]}]`
	cleanELFs(t, cfg, "srv.elf")
	cfg.artifactsDir = t.TempDir()

	r, report := measureRun(t, cfg)
	checkMembrowse(t, r, "httpsrvfixture")
	reqs := benchMetrics(r.Bench, "httpsrvfixture", membrowse.Hash{}, io.Discard)
	if len(reqs) != 1 || !strings.Contains(string(reqs[0].AppendJSON(nil)), `"BenchmarkGreet allocs/op":{"value":2,"unit":"allocs/op"}`) {
		t.Errorf("metrics do not carry the head's median allocs/op: %d requests", len(reqs))
	}
	// The artifacts are the binaries measured.
	arts := checkArtifacts(t, filepath.Join(cfg.artifactsDir, "httpsrvfixture"), "base-srv.elf", "head-srv.elf")
	if string(arts["base-srv.elf"]) == string(arts["head-srv.elf"]) {
		t.Error("artifacts are not two different builds")
	}
	if len(r.Targets) != 1 || r.Targets[0].Name != "httpsrvfixture" {
		t.Fatalf("targets = %+v, want one httpsrvfixture", r.Targets)
	}
	if g := growth(r, 0); g <= 0 {
		t.Errorf("growth = %d bytes; head links in encoding/json so it must be larger", g)
	}

	got := html.UnescapeString(report)
	for _, want := range []string{
		"encoding/json",  // Only head imports it, so it is a new package.
		"BenchmarkGreet", // 1 -> 2 allocs/op.
		"allocs/op",      // Which means the allocation table exists.
		"httpsrvfixture", // The binary is named.
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report is missing %q:\n%s", want, got)
		}
	}
	// With one target there is nothing to hold the total against, so the totals
	// table must not appear.
	if strings.Contains(got, "**Totals**") {
		t.Errorf("a single target produced a totals table:\n%s", got)
	}
	// The build line is the report's record of exactly what was measured.
	if !strings.Contains(got, "<code>go build -trimpath -buildvcs=false") {
		t.Errorf("report does not show the build command:\n%s", got)
	}

	// BenchmarkStable is byte for byte identical on both sides. If it shows up,
	// the "only what moved" rule is broken -- which is the whole report.
	if strings.Contains(got, "BenchmarkStable") {
		t.Errorf("an unchanged benchmark appeared in the report:\n%s", got)
	}
	assertRectangular(t, report)
}

// TestEndToEndNoChange compares the base fixture against itself. Two builds of
// identical source with -trimpath and -buildvcs=false are byte identical, so
// the report must be empty rather than full of near-zero rows.
func TestEndToEndNoChange(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds and benchmarks two checkouts")
	}
	cfg := fixtureConfig(t)
	cfg.headDir = cfg.baseDir

	r, report := measureRun(t, cfg)
	if g := growth(r, 0); g != 0 {
		t.Errorf("growth = %d bytes comparing a tree against itself; the build is not reproducible", g)
	}
	if strings.Contains(report, "| base | head |") {
		t.Errorf("comparing a tree against itself produced tables:\n%s", report)
	}
}

// TestEndToEndJSONTargets builds the same package twice under different flags,
// which is what the JSON target list exists for, and checks the two land side
// by side with the command that produced each.
func TestEndToEndJSONTargets(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds two checkouts twice over")
	}
	cfg := fixtureConfig(t)
	cfg.targets = ""      // Only the explicit list below.
	cfg.benchPattern = "" // Benchmarks are unaffected by targets; skip them here.
	cfg.targetsJSON = `[
		{"name": "plain", "build": "go build -trimpath -buildvcs=false -o plain.elf .", "elf": "plain.elf"},
		{"name": "stripped", "build": "go build -trimpath -buildvcs=false -ldflags=-w -o stripped.elf .", "elf": "stripped.elf", "mem": true}
	]`
	cleanELFs(t, cfg, "plain.elf", "stripped.elf")

	r, report := measureRun(t, cfg)
	if len(r.Targets) != 2 || r.Targets[0].Name != "plain" || r.Targets[1].Name != "stripped" {
		t.Fatalf("targets = %+v, want plain then stripped in listed order", r.Targets)
	}
	for i, tr := range r.Targets {
		if g := growth(r, i); g <= 0 {
			t.Errorf("%s growth = %d bytes; head links in encoding/json so it must be larger", tr.Name, g)
		}
	}

	got := html.UnescapeString(report)
	for _, want := range []string{
		"**Totals**",                                          // Two targets earn the side by side table,
		"| <code>plain</code> |", "| <code>stripped</code> |", // one row each.
		"| <code>stripped</code> | `-mem` |",                                            // Which says what it is counting, since they differ.
		"_`-mem`: counts only the loadable image and `.bss`",                            // And what that means.
		"<code>go build -trimpath -buildvcs=false -ldflags=-w -o stripped.elf .</code>", // The exact build line.
		"Binary size: <code>plain</code> +",                                             // The headline carries both.
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report is missing %q:\n%s", want, got)
		}
	}
	assertRectangular(t, report)
}

// TestJSONTargetsBuildInBothCheckouts pins the trap the two builds share: they
// run the same command, so the head build must not land on the base binary
// before it is analyzed.
func TestJSONTargetsBuildInBothCheckouts(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds two checkouts")
	}
	cfg := fixtureConfig(t)
	cfg.targets = ""
	cfg.benchPattern = ""
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -trimpath -buildvcs=false -o srv.elf .", "elf": "srv.elf"}]`
	cleanELFs(t, cfg, "srv.elf")

	r, _ := measureRun(t, cfg)
	// If the head build had overwritten the base one, the diff would be of a
	// binary against itself and report no change at all.
	if len(r.Targets) != 1 || growth(r, 0) == 0 {
		t.Fatalf("targets = %+v; the two checkouts differ so the size must too", r.Targets)
	}
}

// TestJSONTargetsUnflaggedWorktree reproduces the action's layout: head is a
// clone, base a git worktree at a path of different length, and the build
// command passes neither -trimpath nor -buildvcs=false. Identical source must
// still measure identical, or every PR carries a phantom +160 B in "go" and
// "runtime" from the VCS stamp only the head gets.
func TestJSONTargetsUnflaggedWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds two checkouts")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	cfg := fixtureConfig(t)
	cfg.targets = ""
	cfg.benchPattern = ""
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf", "membrowse": true}]`

	tmp := t.TempDir()
	cfg.headDir = filepath.Join(tmp, "head")
	cfg.baseDir = filepath.Join(tmp, "_temp", "base")
	if err := os.CopyFS(cfg.headDir, os.DirFS("testdata/httpsrv/base")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=memci", "-c", "user.email=memci@example.com"}, args...)...)
		cmd.Dir = cfg.headDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", ".")
	git("add", "-A")
	git("commit", "-qm", "base")
	git("worktree", "add", "-q", "--detach", cfg.baseDir, "HEAD")

	r, _ := measureRun(t, cfg)
	if len(r.Targets) != 1 || growth(r, 0) != 0 {
		t.Fatalf("targets = %+v; same commit in a clone and a worktree must build identical", r.Targets)
	}
	// The report names the base measured against as its parent, and still
	// carries its analysis: only -identical marks it identical.
	out, err := command(cfg, cfg.baseDir, []string{"git", "rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if base := strings.TrimSpace(string(out)); r.Git.Parent != base || r.Targets[0].Identical || r.Targets[0].MemoryAnalysis == nil {
		t.Errorf("parent %s, identical %v; want the base %s, not identical", r.Git.Parent, r.Targets[0].Identical, base)
	}
}

// TestEndToEndHeadOnly runs a build list the head extends: the target the
// base's list lacks is built on the head alone, named in the report rather
// than compared, and still reported to MemBrowse.
func TestEndToEndHeadOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds two checkouts")
	}
	cfg := fixtureConfig(t)
	cfg.targets = ""
	cfg.benchPattern = ""
	// Copies, since each side gets a build list of its own.
	cfg.baseDir, cfg.headDir = t.TempDir(), t.TempDir()
	for dir, src := range map[string]string{cfg.baseDir: "testdata/httpsrv/base", cfg.headDir: "testdata/httpsrv/head"} {
		if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
	}
	const srv = `{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf", "upload_artifacts": ["elf"]}`
	writeFiles(t, cfg.baseDir, map[string]string{"memci.json": "[" + srv + "]"})
	writeFiles(t, cfg.headDir, map[string]string{"memci.json": "[" + srv + `,
		{"name": "fresh", "build": "go build -o fresh.elf .", "elf": "fresh.elf", "membrowse": true, "upload_artifacts": ["elf"]}]`})
	cfg.targetsJSON = "memci.json"
	cfg.artifactsDir = t.TempDir()
	for _, dir := range []string{cfg.baseDir, cfg.headDir} {
		for _, c := range [][]string{{"git", "init", "-q"}, {"git", "add", "."},
			{"git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "fixture"}} {
			if _, err := command(cfg, dir, c); err != nil {
				t.Skip("git:", err)
			}
		}
	}

	r, report := measureRun(t, cfg)
	if len(r.Targets) != 2 || r.Targets[0].Name != "srv" || growth(r, 0) <= 0 || !r.Targets[1].HeadOnly {
		t.Errorf("targets = %+v, want srv compared and grown, and fresh new", r.Targets)
	}
	got := html.UnescapeString(report)
	if !strings.Contains(got, "New in <code>pr</code>'s build list, so not compared: <code>fresh</code> (") ||
		!strings.Contains(got, "Binary size +") {
		t.Errorf("report does not compare srv and name fresh:\n%s", got)
	}
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "srv"), "base-srv.elf", "head-srv.elf")
	// Nothing on the base to keep; the report is the head's in full.
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "fresh"), "head-fresh.elf")
	checkMembrowse(t, r, "fresh")
	if r.Targets[1].Identical {
		t.Error("a target new on the head was reported identical to its base")
	}
}

// TestEndToEndNoBase measures a shallow clone, as CI checks out, without a
// base: the targets with MemBrowse reports are built once, others not at all,
// every benchmark runs once, nothing is compared, and the MemBrowse report
// names the commit's own parent.
func TestEndToEndNoBase(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds and benchmarks a checkout")
	}
	src := t.TempDir()
	if err := os.CopyFS(src, os.DirFS("testdata/httpsrv/head")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, src, "init", "-q")
	gitIn(t, src, "add", ".")
	gitIn(t, src, "commit", "-qm", "one")
	gitIn(t, src, "commit", "-q", "--allow-empty", "-m", "two")
	cfg := fixtureConfig(t)
	cfg.baseDir, cfg.headDir = "", filepath.Join(t.TempDir(), "head")
	gitIn(t, ".", "clone", "-q", "--depth=1", "file://"+src, cfg.headDir)
	cfg.targets = ""
	// A build that fails: without a report to make, it must not run.
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf", "membrowse": true},
		{"name": "other", "build": "false", "elf": "other.elf"}]`

	r, report := measureRun(t, cfg)
	if len(r.Targets) != 1 || !r.Targets[0].HeadOnly || r.Targets[0].Head == 0 || r.BaseRef != "" {
		t.Errorf("targets = %+v, base %q; want srv measured alone", r.Targets, r.BaseRef)
	}
	checkMembrowse(t, r, "srv")
	if parent := gitIn(t, src, "rev-parse", "HEAD~1"); r.Git == nil || r.Git.Parent != parent {
		t.Errorf("git %+v, want the parent %s", r.Git, parent)
	}
	if r.Bench == nil || len(r.Bench.Results) == 0 {
		t.Fatal("no benchmarks")
	}
	for _, b := range r.Bench.Results {
		if b.BytesBase != nil || b.AllocsBase != nil || b.AllocsHead == nil {
			t.Errorf("%s: %+v, want the head's alone", b.Name, b)
		}
	}
	got := html.UnescapeString(report)
	if !strings.Contains(got, "report of <code>pr</code>") || strings.Contains(got, "vs.") ||
		!strings.Contains(got, "Measured without a base, so not compared: <code>srv</code> (") {
		t.Errorf("report does not say srv was measured alone:\n%s", got)
	}

	// With no target to report, there is nothing to build.
	cfg.targetsJSON = `[{"name": "other", "build": "false", "elf": "other.elf"}]`
	if _, err := measure(cfg); err == nil || !strings.Contains(err.Error(), `"membrowse": true`) {
		t.Errorf("error %v, want one saying no target has a MemBrowse report", err)
	}
}

// TestIdenticalNotBuilt checks -identical without a base builds no target
// that is there for its MemBrowse report alone: the report reuses its
// parent's, and nothing compares it.
func TestIdenticalNotBuilt(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "docs")
	cfg := config{headDir: dir, headRef: "pr", kind: "package", marker: defaultMarker, identical: true,
		// A build that fails: -identical must not run it.
		targetsJSON: `[{"name": "fw", "build": "false", "elf": "fw.elf", "membrowse": true}]`}
	r, report := measureRun(t, cfg)
	if len(r.Targets) != 1 || !r.Targets[0].Identical || r.Targets[0].MemoryAnalysis != nil || r.Git == nil {
		t.Errorf("targets %+v, git %+v; want fw reported identical, unbuilt", r.Targets, r.Git)
	}
	if got := html.UnescapeString(report); !strings.Contains(got, "<code>fw</code> (not built: identical to its parent)") {
		t.Errorf("report does not say fw was not built:\n%s", got)
	}
}

// measureRun measures cfg, and returns what it measured and its report,
// checking both survive memci.json: what publish reads renders the same.
func measureRun(t *testing.T, cfg config) (*Run, string) {
	t.Helper()
	r, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	data, err := jsonx.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	read, err := decodeRun(data)
	if err != nil {
		t.Fatal(err)
	}
	var want, got strings.Builder
	if err := render(&want, r, nil); err != nil {
		t.Fatal(err)
	}
	if err := render(&got, read, nil); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Errorf("memci.json renders\n%s\nwhere the run renders\n%s", got.String(), want.String())
	}
	t.Logf("%d bytes of memci.json:\n%s", len(data), want.String())
	return read, want.String()
}

// growth is how many bytes the i'th target grew by.
func growth(r *Run, i int) int64 { return r.Targets[i].Head - r.Targets[i].Base }

// checkArtifacts fails unless dir holds exactly the files named, and returns
// their contents.
func checkArtifacts(t *testing.T, dir string, names ...string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	files := make(map[string][]byte)
	for _, e := range entries {
		got = append(got, e.Name())
		if files[e.Name()], err = os.ReadFile(filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Errorf("%s holds %q, want %q", dir, got, names)
	}
	return files
}

// cleanELFs removes binaries a build command left in the fixture checkouts. In
// CI the checkout is disposable; the fixture directories are not.
func cleanELFs(t *testing.T, cfg config, names ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, dir := range []string{cfg.baseDir, cfg.headDir} {
			for _, name := range names {
				os.Remove(filepath.Join(dir, name))
			}
		}
	})
}

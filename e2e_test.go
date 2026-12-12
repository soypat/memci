package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
		bindiff:      findBindiff(t),
		tolBytes:     8, tolPct: 1,
		top:          25,
		failOnGrowth: -1,
	}
}

// TestEndToEnd runs the real pipeline -- two go builds, two benchmark runs and
// a bindiff invocation -- over the httpsrv fixture.
//
// It needs bindiff, which memci does not depend on at build time. Point
// MEMCI_BINDIFF at a copy, or have one on PATH, to run it.
func TestEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds and benchmarks two checkouts")
	}
	cfg := fixtureConfig(t)
	// A listed target rather than the -targets sugar, which cannot ask for a
	// MemBrowse report or artifacts.
	cfg.targets = ""
	cfg.targetsJSON = `[{"name": "httpsrvfixture", "build": "go build -trimpath -buildvcs=false -o srv.elf .", "elf": "srv.elf",
		"membrowse": true, "upload_artifacts": ["all"]}]`
	cleanELFs(t, cfg, "srv.elf")
	cfg.membrowseDir = t.TempDir()
	cfg.artifactsDir = t.TempDir()

	sections, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	checkMembrowseDir(t, cfg.membrowseDir, "httpsrvfixture", `"BenchmarkGreet allocs/op":{"value":2,"unit":"allocs/op"}`)
	// The artifacts are the binaries measured and their diff.
	arts := checkArtifacts(t, filepath.Join(cfg.artifactsDir, "httpsrvfixture"), "base-srv.elf", "head-srv.elf", "bindiff.json")
	if !json.Valid(arts["bindiff.json"]) || string(arts["base-srv.elf"]) == string(arts["head-srv.elf"]) {
		t.Error("artifacts are not the diff of two different builds")
	}
	if len(growths) != 1 || growths[0].target != "httpsrvfixture" {
		t.Fatalf("growths = %v, want one httpsrvfixture entry", growths)
	}
	if growths[0].bytes <= 0 {
		t.Errorf("growth = %d bytes; head links in encoding/json so it must be larger", growths[0].bytes)
	}

	var b strings.Builder
	if err := render(&b, defaultMarker, "Report", "", sections); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	t.Log("\n" + got)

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
	if !strings.Contains(got, "`go build -trimpath -buildvcs=false") {
		t.Errorf("report does not show the build command:\n%s", got)
	}

	// BenchmarkStable is byte for byte identical on both sides. If it shows up,
	// the "only what moved" rule is broken -- which is the whole report.
	if strings.Contains(got, "BenchmarkStable") {
		t.Errorf("an unchanged benchmark appeared in the report:\n%s", got)
	}
	assertRectangular(t, got)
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

	sections, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if growths[0].bytes != 0 {
		t.Errorf("growth = %d bytes comparing a tree against itself; the build is not reproducible", growths[0].bytes)
	}
	var b strings.Builder
	if err := render(&b, defaultMarker, "Report", "", sections); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "| base | head |") {
		t.Errorf("comparing a tree against itself produced tables:\n%s", b.String())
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

	sections, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(growths) != 2 || growths[0].target != "plain" || growths[1].target != "stripped" {
		t.Fatalf("growths = %v, want plain then stripped in listed order", growths)
	}
	for _, g := range growths {
		if g.bytes <= 0 {
			t.Errorf("%s growth = %d bytes; head links in encoding/json so it must be larger", g.target, g.bytes)
		}
	}

	var b strings.Builder
	if err := render(&b, defaultMarker, "Report", "", sections); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	t.Log("\n" + got)

	for _, want := range []string{
		"**Totals**",                // Two targets earn the side by side table,
		"| plain |", "| stripped |", // one row each.
		"| stripped | `-mem` |",                                              // Which says what it is counting, since they differ.
		"_`-mem`: counts only the loadable image and `.bss`",                 // And what that means.
		"`go build -trimpath -buildvcs=false -ldflags=-w -o stripped.elf .`", // The exact build line.
		"Binary size: `plain` +",                                             // The headline carries both.
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report is missing %q:\n%s", want, got)
		}
	}
	assertRectangular(t, got)
}

// TestJSONTargetsBuildInBothCheckouts pins the trap the two builds share: they
// run the same command, so the head build must not land on the base binary
// before bindiff has read it.
func TestJSONTargetsBuildInBothCheckouts(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds two checkouts")
	}
	cfg := fixtureConfig(t)
	cfg.targets = ""
	cfg.benchPattern = ""
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -trimpath -buildvcs=false -o srv.elf .", "elf": "srv.elf"}]`
	cleanELFs(t, cfg, "srv.elf")

	_, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// If the head build had overwritten the base one, the diff would be of a
	// binary against itself and report no change at all.
	if len(growths) != 1 || growths[0].bytes == 0 {
		t.Fatalf("growths = %v; the two checkouts differ so the size must too", growths)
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
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf"}]`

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

	_, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(growths) != 1 || growths[0].bytes != 0 {
		t.Fatalf("growths = %v; same commit in a clone and a worktree must build identical", growths)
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
	const srv = `{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf", "upload_artifacts": ["all"]}`
	writeFiles(t, cfg.baseDir, map[string]string{"memci.json": "[" + srv + "]"})
	writeFiles(t, cfg.headDir, map[string]string{"memci.json": "[" + srv + `,
		{"name": "fresh", "build": "go build -o fresh.elf .", "elf": "fresh.elf", "membrowse": true, "upload_artifacts": ["all"]}]`})
	cfg.targetsJSON = "memci.json"
	cfg.artifactsDir = t.TempDir()
	cfg.membrowseDir = t.TempDir()
	for _, dir := range []string{cfg.baseDir, cfg.headDir} {
		for _, c := range [][]string{{"git", "init", "-q"}, {"git", "add", "."},
			{"git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "fixture"}} {
			if _, err := command(cfg, dir, c); err != nil {
				t.Skip("git:", err)
			}
		}
	}

	sections, growths, err := measure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(growths) != 1 || growths[0].target != "srv" || growths[0].bytes <= 0 {
		t.Errorf("growths = %v, want srv alone, grown", growths)
	}
	var b strings.Builder
	if err := render(&b, defaultMarker, "Report", "", sections); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	t.Log("\n" + got)
	if !strings.Contains(got, "New in `pr`'s build list, so not compared: `fresh`.") ||
		!strings.Contains(got, "Binary size `srv` +") && !strings.Contains(got, "Binary size +") {
		t.Errorf("report does not compare srv and name fresh:\n%s", got)
	}
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "srv"), "base-srv.elf", "head-srv.elf", "bindiff.json")
	// Nothing on the base to keep or diff; the report is the head's in full.
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "fresh"), "head-fresh.elf")
	checkArtifacts(t, cfg.membrowseDir, "fresh.upload.json")
	body, err := os.ReadFile(filepath.Join(cfg.membrowseDir, "fresh.upload.json"))
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		Metadata struct {
			Identical bool `json:"identical"`
		} `json:"metadata"`
		Analysis json.RawMessage `json:"memory_analysis"`
	}
	if err := json.Unmarshal(body, &up); err != nil || up.Metadata.Identical || len(up.Analysis) == 0 {
		t.Errorf("fresh's upload body: %v %+v", err, up)
	}
}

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

func findBindiff(t *testing.T) string {
	t.Helper()
	if cmd := os.Getenv("MEMCI_BINDIFF"); cmd != "" {
		return cmd
	}
	path, err := exec.LookPath("bindiff")
	if err != nil {
		t.Skip("bindiff not found; set MEMCI_BINDIFF or install github.com/soypat/tinyboot/cmd/bindiff")
	}
	return path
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

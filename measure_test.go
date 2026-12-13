package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/internal/elftest"
	"github.com/soypat/tinyboot/build/xld"
)

// gitIn runs git in dir, apart from this machine's configuration, and
// returns its output. It skips the test without git.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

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

func TestParseTargetsLinkerScript(t *testing.T) {
	for _, c := range []struct {
		fields  string // Added to a target with a build and an elf.
		keepELF bool
		err     string // In the error; "" for none.
	}{
		{fields: `"membrowse": true, "ld": "targets/nrf52.ld", "defsym": ["_stack_size=4K"]`},
		// A script sizes the target's regions in the report, MemBrowse or not.
		{fields: `"ld": "targets/nrf52.ld", "defsym": ["_stack_size=4K"]`},
		{fields: `"defsym": ["_stack_size=4K"]`, err: "there is no ld"},
		{fields: `"upload_artifacts": []`},
		{fields: `"upload_artifacts": ["elf", "elf"]`, keepELF: true},
		// The data file and the MemBrowse reports always ride in the report's
		// artifact.
		{fields: `"upload_artifacts": ["bindiff"]`, err: `unknown upload_artifacts entry "bindiff"`},
		{fields: `"upload_artifacts": ["ram"]`, err: `unknown upload_artifacts entry "ram"`},
		{fields: `"upload_artifacts": "elf"`, err: "cannot unmarshal"},
		{fields: `"name": "a\nb"`, err: "control character"},
	} {
		got, err := parseTargets(`[{"build": "tinygo build -o fw.elf", "elf": "fw.elf", ` + c.fields + `}]`)
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.fields, err)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: error %v, want one saying %q", c.fields, err, c.err)
		case err == nil && got[0].keepELF != c.keepELF:
			t.Errorf("%s: keepELF %v, want %v", c.fields, got[0].keepELF, c.keepELF)
		}
	}
}

func TestFileSafe(t *testing.T) {
	if got := fileSafe("a/b\nc"); got != "a_b_c" {
		t.Error(got)
	}
}

// checkMembrowse checks the MemBrowse report a run made of target.
func checkMembrowse(t *testing.T, r *Run, target string) {
	t.Helper()
	var tr *TargetRun
	for i := range r.Targets {
		if r.Targets[i].Name == target {
			tr = &r.Targets[i]
		}
	}
	if tr == nil || !tr.Membrowse || r.Git == nil || len(r.Git.Commit) != 40 {
		t.Fatalf("%s: no MemBrowse report: %+v, git %+v", target, tr, r.Git)
	}
	var a struct {
		Layout  map[string]json.RawMessage `json:"memory_layout"`
		Symbols []struct {
			Name string `json:"name"`
			File string `json:"source_file"`
		} `json:"symbols"`
	}
	if err := json.Unmarshal(tr.MemoryAnalysis, &a); err != nil {
		t.Fatal(err)
	}
	var files int
	for _, s := range a.Symbols {
		if s.File != "" {
			files++
			// Paths are relative to the checkout: neither absolute fixture
			// directory should show.
			if strings.Contains(s.File, "testdata/httpsrv") {
				t.Errorf("%s: source path %s", s.Name, s.File)
			}
		}
	}
	if len(a.Layout) == 0 || files == 0 {
		t.Errorf("%s: %d regions, %d of %d symbols with a file", target, len(a.Layout), files, len(a.Symbols))
	}
	t.Logf("%s: %d bytes, %d regions, %d of %d symbols with a file", target, len(tr.MemoryAnalysis), len(a.Layout), files, len(a.Symbols))
}

// TestSizerMeasure measures tinyboot's firmware binaries as the two builds of
// a target, without building them.
func TestSizerMeasure(t *testing.T) {
	blinky := elftest.TinybootPath(t, elftest.BlinkyELF)
	blink := elftest.TinybootPath(t, "testdata/blink.elf")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"nrf52.ld": elftest.NRF52Script})
	cfg := config{baseDir: dir, headDir: dir, baseRef: "main", headRef: "pr"}
	fw := target{Name: "fw", LD: "nrf52.ld", Mem: true, Membrowse: true}
	// The base is the parent a report names, so a build alike is identical.
	for _, c := range []struct {
		name       string
		base, head string
		identical  bool
	}{
		{"same", blinky, blinky, true},
		{"changed", blink, blinky, false},
	} {
		s := &sizer{kind: footprint.KindSymbol}
		tr, err := s.measure(cfg, fw, c.base, c.head)
		if err != nil {
			t.Fatal(c.name, err)
		}
		if tr.Identical != c.identical || (tr.MemoryAnalysis == nil) != c.identical {
			t.Errorf("%s: identical %v with %d bytes of analysis", c.name, tr.Identical, len(tr.MemoryAnalysis))
		}
		// The changes account for the whole difference, and only for it.
		var sum int64
		for _, ch := range tr.Changes {
			if ch.Base == ch.Head {
				t.Errorf("%s: unchanged %+v", c.name, ch)
			}
			sum += ch.Head - ch.Base
		}
		if sum != tr.Head-tr.Base || tr.Head == 0 || (c.base == c.head) != (len(tr.Changes) == 0) {
			t.Errorf("%s: %d changes adding to %d; %d -> %d", c.name, len(tr.Changes), sum, tr.Base, tr.Head)
		}
		var names []string
		for _, g := range tr.Regions {
			names = append(names, g.Name)
			if g.Head == 0 || c.base == c.head && g.Base != g.Head {
				t.Errorf("%s: region %+v", c.name, g)
			}
		}
		if strings.Join(names, ",") != "FLASH_TEXT,RAM" || tr.Regions[0].Limit != 512<<10 {
			t.Errorf("%s: regions %+v", c.name, tr.Regions)
		}
	}

	// -identical marks the report identical whatever the builds measure, and
	// still compares them.
	idCfg := cfg
	idCfg.identical = true
	forced, err := (&sizer{kind: footprint.KindSymbol}).measure(idCfg, fw, blink, blinky)
	if err != nil || !forced.Identical || forced.MemoryAnalysis != nil || len(forced.Changes) == 0 {
		t.Errorf("-identical: %v; identical %v with %d bytes of analysis, %d changes",
			err, forced.Identical, len(forced.MemoryAnalysis), len(forced.Changes))
	}

	// A region the head's script renames is gone, and the new name new.
	cfg.baseDir = t.TempDir()
	writeFiles(t, cfg.baseDir, map[string]string{"nrf52.ld": strings.Replace(elftest.NRF52Script, "FLASH_TEXT", "FLASH", 1)})
	tr, err := (&sizer{kind: footprint.KindSection}).measure(cfg, fw, blinky, blinky)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range tr.Regions {
		got = append(got, fmt.Sprintf("%s %d>%d", g.Name, min(g.Base, 1), min(g.Head, 1)))
	}
	if want := "FLASH_TEXT 0>1,RAM 1>1,FLASH 1>0"; strings.Join(got, ",") != want {
		t.Errorf("renamed region: %s, want %s", strings.Join(got, ","), want)
	}

	// A target new on the head has nothing to compare, and is reported whole.
	fw.headOnly = true
	s := &sizer{kind: footprint.KindPackage}
	tr, err = s.measure(cfg, fw, "", blinky)
	if err != nil || tr.Base != 0 || tr.Head == 0 || tr.Changes != nil || tr.Regions != nil || tr.Identical || tr.MemoryAnalysis == nil {
		t.Errorf("head only: %v; %d -> %d, %d changes, %d regions, identical %v",
			err, tr.Base, tr.Head, len(tr.Changes), len(tr.Regions), tr.Identical)
	}
}

// TestGitMetadataEvent checks what a GitHub event adds to a commit's
// metadata: the pull request's author, and a force push on its first attempt
// only, since a re-run replays the event but resets no branch.
func TestGitMetadataEvent(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	event := filepath.Join(t.TempDir(), "event.json")
	writeFiles(t, filepath.Dir(event), map[string]string{"event.json": `{"forced": true,
		"pull_request": {"number": 7, "title": "Fix", "user": {"login": "octocat"}}}`})
	t.Setenv("GITHUB_EVENT_PATH", event)
	for _, c := range []struct {
		event, attempt string
		forced         bool
	}{
		{"push", "1", true},
		{"push", "2", false},
		{"pull_request", "1", false},
	} {
		t.Setenv("GITHUB_EVENT_NAME", c.event)
		t.Setenv("GITHUB_RUN_ATTEMPT", c.attempt)
		g, err := gitMetadata(config{}, dir)
		if err != nil || g.Forced != c.forced || g.PRNumber != 7 || g.PRAuthor != "octocat" {
			t.Errorf("%s attempt %s: forced %v, pull request %d by %q, %v", c.event, c.attempt, g.Forced, g.PRNumber, g.PRAuthor, err)
		}
	}
}

// TestGitMetadataAncestry checks a shallow clone, as CI checks out, reports
// the first-parent history of the commit its reports are filed under,
// fetching it: on a pull request the head GitHub merged into its base, not
// the merge.
func TestGitMetadataAncestry(t *testing.T) {
	src := t.TempDir()
	gitIn(t, src, "init", "-q", "-b", "main")
	commit := func(msg string) string {
		gitIn(t, src, "commit", "-q", "--allow-empty", "-m", msg)
		return gitIn(t, src, "rev-parse", "HEAD")
	}
	commit("c1")
	fork := commit("c2")
	tip := commit("c3")
	gitIn(t, src, "switch", "-q", "-c", "feature", fork)
	commit("f1")
	head := commit("f2")
	// GitHub's merge of the pull request: the base's tip, then the head.
	merge := gitIn(t, src, "commit-tree", gitIn(t, src, "rev-parse", "HEAD^{tree}"), "-p", tip, "-p", head, "-m", "merge")
	gitIn(t, src, "branch", "merge", merge)
	line := func(rev string) []string { return strings.Fields(gitIn(t, src, "rev-list", "--first-parent", rev)) }
	event := func(prHead string) string {
		path := filepath.Join(t.TempDir(), "event.json")
		writeFiles(t, filepath.Dir(path), map[string]string{"event.json": `{"pull_request": {"number": 7, "head": {"sha": "` + prHead + `"}}}`})
		return path
	}
	for _, c := range []struct {
		name, branch, event string
		parent              string
		want                []string
	}{
		{"pull request", "merge", event(head), tip, line(head)},
		{"push", "main", "", fork, line(tip)},
		{"merge of another head", "merge", event(fork), tip, line(merge)},
	} {
		dst := filepath.Join(t.TempDir(), "clone")
		gitIn(t, ".", "clone", "-q", "--depth=1", "-b", c.branch, "file://"+src, dst)
		t.Setenv("GITHUB_EVENT_PATH", c.event)
		g, err := gitMetadata(config{}, dst)
		var got []string
		for _, h := range g.Ancestry.Hashes() {
			got = append(got, h.String())
		}
		if err != nil || !slices.Equal(got, c.want) || g.Parent.String() != c.parent {
			t.Errorf("%s: parent %s, ancestry %q, %v; want %s, %q", c.name, g.Parent, got, err, c.parent, c.want)
		}
	}
}

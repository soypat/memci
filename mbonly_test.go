package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// onlyConfig is -membrowse-only over the httpsrv head fixture, copied into a
// repository of its own. No bindiff is needed: nothing is diffed.
func onlyConfig(t *testing.T) config {
	t.Helper()
	cfg := config{
		membrowseOnly: true,
		headRef:       "pr",
		count:         "1",
		benchtime:     "500x",
		testTimeout:   "5m",
		membrowseDir:  t.TempDir(),
	}
	cfg.headDir = gitFixture(t, cfg)
	return cfg
}

// gitFixture copies the httpsrv head fixture into a fresh repository with one
// commit, the checkout -membrowse-only reads its git metadata from.
func gitFixture(t *testing.T, cfg config) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/httpsrv/head")); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{{"git", "init", "-q"}, {"git", "add", "."},
		{"git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "fixture"}} {
		if _, err := command(cfg, dir, c); err != nil {
			t.Skip("git:", err)
		}
	}
	return dir
}

// readUploadBody reads the upload body memci wrote for target.
func readUploadBody(t *testing.T, dir, target string) (identical bool, analysis json.RawMessage) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, target+".upload.json"))
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		Metadata struct {
			Identical bool `json:"identical"`
		} `json:"metadata"`
		Analysis json.RawMessage `json:"memory_analysis"`
	}
	if err := json.Unmarshal(body, &up); err != nil {
		t.Fatal(err)
	}
	return up.Metadata.Identical, up.Analysis
}

func TestMembrowseOnlyFlags(t *testing.T) {
	base := config{membrowseOnly: true, membrowseDir: "x", targetsJSON: "[]", headDir: "."}
	for _, tc := range []struct {
		name string
		edit func(*config)
		want string
	}{
		{"no dir", func(c *config) { c.membrowseDir = "" }, "needs -membrowse-dir"},
		{"base", func(c *config) { c.baseDir = "b" }, "-base has no use"},
		{"out", func(c *config) { c.out = "r.md" }, "-o has no use"},
		{"no targets", func(c *config) { c.targetsJSON = "" }, "nothing to report"},
	} {
		cfg := base
		tc.edit(&cfg)
		if err := membrowseOnly(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error saying %q", tc.name, err, tc.want)
		}
	}
}

// TestMembrowseOnly builds one checkout and writes its upload bodies: the
// membrowse target's report in full and the benchmark metrics. No base exists
// to build or diff against.
func TestMembrowseOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and benchmarks a checkout")
	}
	cfg := onlyConfig(t)
	cfg.benchPattern = "./..."
	// "other" asks for no report, so it is not built: were it, the build would
	// fail.
	cfg.targetsJSON = `[{"name": "srv", "build": "go build -o srv.elf .", "elf": "srv.elf", "membrowse": true},
		{"name": "other", "build": "false", "elf": "other.elf"}]`
	if err := membrowseOnly(cfg); err != nil {
		t.Fatal(err)
	}
	checkMembrowseDir(t, cfg.membrowseDir, "srv", `"BenchmarkGreet allocs/op"`)
	if identical, _ := readUploadBody(t, cfg.membrowseDir, "srv"); identical {
		t.Error("report marked identical without -membrowse-identical")
	}
	if _, err := os.Stat(filepath.Join(cfg.membrowseDir, "other.upload.json")); err == nil {
		t.Error("a body for a target without membrowse")
	}
}

// TestMembrowseOnlyIdentical marks the report identical and builds nothing.
func TestMembrowseOnlyIdentical(t *testing.T) {
	cfg := onlyConfig(t)
	cfg.membrowseIdentical = true
	// A build that fails: -membrowse-identical must not run it.
	cfg.targetsJSON = `[{"name": "srv", "build": "false", "elf": "srv.elf", "membrowse": true}]`
	if err := membrowseOnly(cfg); err != nil {
		t.Fatal(err)
	}
	identical, analysis := readUploadBody(t, cfg.membrowseDir, "srv")
	if !identical || analysis != nil {
		t.Errorf("identical = %v, memory_analysis = %s; want identical with no analysis", identical, analysis)
	}
}

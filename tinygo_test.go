package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/soypat/memci/footprint"
)

// TestTinyGoMainHost runs the firmware memci's CI sizes on the host, where its
// self-check -- analyzing an ELF image it writes, against what it wrote -- runs
// as it would on the board.
func TestTinyGoMainHost(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs testdata/tinygo-main")
	}
	out, err := exec.Command("go", "run", "./testdata/tinygo-main").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "PASS\n") {
		t.Fatalf("%v:\n%s", err, out)
	}
	t.Logf("\n%s", out)
}

// TestEndToEndTinyGo builds the firmware for the Raspberry Pi Pico as memci's
// own CI does, and checks its MemBrowse report places TinyGo's sections in the
// regions of TinyGo's linker script, which the report sizes.
func TestEndToEndTinyGo(t *testing.T) {
	if testing.Short() {
		t.Skip("end to end test builds firmware twice")
	}
	if _, err := exec.LookPath("tinygo"); err != nil {
		t.Skip("tinygo not found")
	}
	if os.Getenv("TINYGOROOT") == "" {
		root, err := exec.Command("tinygo", "env", "TINYGOROOT").Output()
		if err != nil {
			t.Fatal("tinygo env TINYGOROOT:", err)
		}
		t.Setenv("TINYGOROOT", strings.TrimSpace(string(root)))
	}
	elf := filepath.Join(t.TempDir(), "tinygo-main.elf")
	list, err := json.Marshal([]map[string]any{{
		"name":             "pico",
		"build":            "tinygo build -o " + shellQuote(elf) + " -target=pico ./testdata/tinygo-main",
		"elf":              elf,
		"mem":              true,
		"membrowse":        true,
		"ld":               "$TINYGOROOT/targets/rp2040.ld",
		"defsym":           []string{"__flash_size=2048K", "__num_stacks=2"},
		"upload_artifacts": []string{"elf"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{
		baseDir: ".", headDir: ".", baseRef: "base", headRef: "head",
		targetsJSON: string(list),
		kind:        "file",
		top:         25, failOnGrowth: -1,
		marker:       defaultMarker,
		artifactsDir: t.TempDir(),
	}
	r, _ := measureRun(t, cfg)
	pico := &r.Targets[0]
	if len(r.Targets) != 1 || growth(r, 0) != 0 || len(pico.Changes) != 0 {
		t.Errorf("%d targets, grown %d bytes, %d changes; one source tree built twice must measure the same",
			len(r.Targets), growth(r, 0), len(pico.Changes))
	}
	// Sized by the script, and flash by the defsym.
	var sized []string
	for _, g := range pico.Regions {
		sized = append(sized, g.Name)
		if g.Base != g.Head || g.Name == "FLASH_TEXT" && g.Limit != 2048<<10-256 {
			t.Errorf("region %+v", g)
		}
	}
	slices.Sort(sized)
	if !slices.Equal(sized, []string{"BOOT2_TEXT", "FLASH_TEXT", "RAM"}) {
		t.Errorf("regions %q", sized)
	}
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "pico"), "base-tinygo-main.elf", "head-tinygo-main.elf")
	// Its base is the parent its report names, so the report is identical and
	// carries no analysis. The head build, still at elf, analyzed as a target
	// new on the head has one.
	if !pico.Identical || pico.MemoryAnalysis != nil {
		t.Errorf("identical %v with %d bytes of analysis; want identical to its base", pico.Identical, len(pico.MemoryAnalysis))
	}
	targets, err := parseTargets(string(list))
	if err != nil {
		t.Fatal(err)
	}
	targets[0].headOnly = true
	s := &sizer{kind: footprint.KindFile}
	s.builder.GoRoots, s.builder.ModCache = toolchainRoots(cfg)
	if *pico, err = s.measure(cfg, targets[0], "", elf); err != nil {
		t.Fatal(err)
	}

	var up struct {
		Analysis struct {
			Machine   string `json:"machine"`
			Toolchain string `json:"toolchain"`
			Layout    map[string]struct {
				Address  uint64 `json:"address"`
				Limit    uint64 `json:"limit_size"`
				Used     uint64 `json:"used_size"`
				Sections []struct {
					Name    string `json:"name"`
					Address uint64 `json:"address"`
					Size    uint64 `json:"size"`
				} `json:"sections"`
			} `json:"memory_layout"`
			Symbols []struct {
				Name    string `json:"name"`
				Address uint64 `json:"address"`
				Type    string `json:"type"`
				File    string `json:"source_file"`
				Line    int    `json:"source_line"`
			} `json:"symbols"`
		}
	}
	if err := json.Unmarshal(pico.MemoryAnalysis, &up.Analysis); err != nil {
		t.Fatal(err)
	}
	a := &up.Analysis
	// The TinyGo that built it: "tinygo version 0.45.0[-dev-…] linux/amd64 (...)".
	v, err := exec.Command("tinygo", "version").Output()
	release := regexp.MustCompile(`^tinygo version (\d+\.\d+(?:\.\d+)?)`).FindSubmatch(v)
	if err != nil || release == nil || a.Toolchain != "tinygo-"+string(release[1]) {
		t.Errorf("toolchain %q, want tinygo version's %q (%v)", a.Toolchain, v, err)
	}
	var regions []string
	for name := range a.Layout {
		regions = append(regions, name)
	}
	slices.Sort(regions)
	// The script's regions, flash sized by the defsym, and none inferred.
	if !slices.Equal(regions, []string{"BOOT2_TEXT", "FLASH_TEXT", "RAM"}) || a.Machine != "EM_ARM" ||
		a.Layout["FLASH_TEXT"].Address != 0x10000100 || a.Layout["FLASH_TEXT"].Limit != 2048<<10-256 {
		t.Fatalf("%s regions %q, FLASH_TEXT %+v", a.Machine, regions, a.Layout["FLASH_TEXT"])
	}
	holds := func(region, section string) (addr uint64, ok bool) {
		for _, s := range a.Layout[region].Sections {
			if s.Name == section {
				return s.Address, true
			}
		}
		return 0, false
	}
	_, boot2 := holds("BOOT2_TEXT", ".boot2")
	_, text := holds("FLASH_TEXT", ".text")
	dataVMA, dataRAM := holds("RAM", ".data")
	dataLMA, dataFlash := holds("FLASH_TEXT", ".data")
	if !boot2 || !text || !dataRAM || !dataFlash || dataVMA == dataLMA {
		t.Errorf("placement: .boot2 %v, .text %v, .data in RAM %v at %#x and in flash %v at %#x",
			boot2, text, dataRAM, dataVMA, dataFlash, dataLMA)
	}
	for name, r := range a.Layout {
		var sum uint64
		for _, s := range r.Sections {
			sum += s.Size
		}
		if r.Used != sum || name != "BOOT2_TEXT" && r.Used == 0 {
			t.Errorf("%s: used %d, sections add to %d", name, r.Used, sum)
		}
	}
	// Source paths are relative to the checkout, or import paths for Go's
	// and TinyGo's own sources, or relative to TINYGOROOT for its C libraries:
	// never where this machine keeps them, nor a module's version.
	goroot, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	roots := append(strings.Fields(string(goroot)), os.Getenv("TINYGOROOT"))
	var run, isrVector bool
	files := map[string]bool{}
	for _, s := range a.Symbols {
		for _, root := range roots {
			if strings.HasPrefix(s.File, root+"/") {
				t.Errorf("%s: %s names this machine's %s", s.Name, s.File, root)
			}
		}
		if strings.Contains(s.File, "@v") || strings.Contains(s.File, "/goroot-") {
			t.Errorf("%s: %s names a version", s.Name, s.File)
		}
		if dir, _, ok := strings.Cut(s.File, "/"); ok {
			files[dir] = true
		}
		switch s.Name {
		case "main.run":
			// A Thumb function's address is its symbol value, bit 0 set.
			run = s.File == "testdata/tinygo-main/main.go" && s.Line > 0 && s.Type == "FUNC" && s.Address&1 == 1
			if !run {
				t.Errorf("main.run: %+v", s)
			}
		case "__isr_vector":
			// The vector table, which the linker script names: no code.
			isrVector = s.Type == "NOTYPE" && s.File == "" && s.Address == 0x10000100
			if !isrVector {
				t.Errorf("__isr_vector: %+v", s)
			}
		}
	}
	if !run || !isrVector {
		t.Errorf("main.run found %v, __isr_vector found %v", run, isrVector)
	}
	for _, dir := range []string{"runtime", "encoding", "device", "lib"} {
		if !files[dir] {
			t.Errorf("no source file in %s/; directories: %v", dir, files)
		}
	}
}

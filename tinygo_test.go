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
// regions of TinyGo's linker script.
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
		kind:        "package",
		bindiff:     findBindiff(t),
		top:         25, failOnGrowth: -1,
		artifactsDir: t.TempDir(),
		membrowseDir: t.TempDir(),
	}
	if _, growths, err := measure(cfg); err != nil {
		t.Fatal(err)
	} else if len(growths) != 1 || growths[0].bytes != 0 {
		t.Errorf("growths = %v; one source tree built twice must measure the same", growths)
	}
	checkArtifacts(t, filepath.Join(cfg.artifactsDir, "pico"), "base-tinygo-main.elf", "head-tinygo-main.elf")
	arts := checkArtifacts(t, cfg.membrowseDir, "pico.upload.json")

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
				Name string `json:"name"`
				File string `json:"source_file"`
				Line int    `json:"source_line"`
			} `json:"symbols"`
		} `json:"memory_analysis"`
	}
	if err := json.Unmarshal(arts["pico.upload.json"], &up); err != nil {
		t.Fatal(err)
	}
	a := &up.Analysis
	if !strings.HasPrefix(a.Toolchain, "tinygo-") {
		t.Errorf("toolchain %q, want TinyGo's", a.Toolchain)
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
	// Source paths are relative to the checkout.
	found := false
	for _, s := range a.Symbols {
		if s.Name == "main.run" {
			found = s.File == "testdata/tinygo-main/main.go" && s.Line > 0
			if !found {
				t.Errorf("main.run at %s:%d", s.File, s.Line)
			}
		}
	}
	if !found {
		t.Error("no main.run symbol with its source position")
	}
}

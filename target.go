package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/soypat/memci/internal/jsonx"
)

// target is one binary to measure: a command that builds it, and where that
// command leaves the ELF. The same command runs in both checkouts.
type target struct {
	Name  string `json:"name"`  // Label in the report. Defaults to the ELF's base name.
	Build string `json:"build"` // Shell command, run from the root of each checkout.
	ELF   string `json:"elf"`   // Where Build leaves the binary, relative to the checkout unless absolute.
	// Mem measures the loadable image plus .bss rather than the file's bytes.
	// Firmware ships an image into scarce RAM; a host binary ships a file whose
	// .bss is a virtual reservation nobody pays for.
	Mem bool `json:"mem"`
	// Membrowse has the target's head build reported to MemBrowse, by
	// memci -publish.
	Membrowse bool `json:"membrowse"`
	// LD is the linker script whose MEMORY regions the report sizes, and a
	// MemBrowse report places sections in, relative to the checkout unless
	// absolute. Environment variables are expanded, so a TinyGo target can name
	// "$TINYGOROOT/targets/nrf52.ld". Without one, a MemBrowse report infers
	// regions from the binary's segments.
	LD string `json:"ld"`
	// Defsym defines symbols the script expects from the linker command line,
	// as --defsym does: "__flash_size=2048K".
	Defsym []string `json:"defsym"`
	// OmitRegions names MEMORY regions of LD left out of the report, with the
	// sections placed in them: TinyGo's BOOT2_TEXT on the RP2040, a fixed 256
	// bytes. Sections are placed first, so what an omitted region holds is not
	// placed in another instead.
	OmitRegions []string `json:"omit_regions"`
	// ToolchainCommand is a shell command printing the name of what built the
	// binary, such as "zig version", for its MemBrowse report. It runs as Build
	// does, after it, in each checkout. Without one the report names the
	// toolchain the binary records, if it records one memci knows.
	ToolchainCommand string `json:"toolchain_command"`
	// UploadArtifacts names the files of this target kept as workflow
	// artifacts, copied to -artifacts-dir: "elf" for the base and head
	// binaries.
	UploadArtifacts []string `json:"upload_artifacts"`

	keepELF bool // UploadArtifacts holds "elf".
	// headOnly marks a target the base revision's build list does not have:
	// it is built on the head alone, and there is nothing to compare.
	headOnly bool
}

// parseTargets decodes the -targets-json value. An action input can only ever
// be a string, so a workflow passes this as a block scalar.
func parseTargets(raw string) ([]target, error) {
	var out []target
	// A typo in a field name would otherwise be ignored and the target measured
	// on the wrong basis.
	if err := jsonx.Decode([]byte(raw), &out, jsonx.DisallowUnknownFields); err != nil {
		return nil, fmt.Errorf("parsing -targets-json: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("-targets-json is an empty list")
	}
	for i := range out {
		if out[i].Build == "" {
			return nil, fmt.Errorf("target %d has no build command", i)
		}
		if out[i].ELF == "" {
			return nil, fmt.Errorf("target %q has no elf path", out[i].Build)
		}
		if out[i].Name == "" {
			out[i].Name = defaultName(out[i].ELF)
		}
		t := &out[i]
		if len(t.Defsym) > 0 && t.LD == "" {
			return nil, fmt.Errorf("target %q: defsym defines symbols of a linker script, and there is no ld", t.Name)
		}
		if len(t.OmitRegions) > 0 && t.LD == "" {
			return nil, fmt.Errorf("target %q: omit_regions names regions of a linker script, and there is no ld", t.Name)
		}
		if t.ToolchainCommand != "" && !t.Membrowse {
			return nil, fmt.Errorf("target %q: toolchain_command names the toolchain in a MemBrowse report, and membrowse is not set", t.Name)
		}
		for _, name := range t.UploadArtifacts {
			if name != "elf" {
				return nil, fmt.Errorf("target %q: unknown upload_artifacts entry %q; want elf", t.Name, name)
			}
			t.keepELF = true
		}
	}
	if err := uniqueNames(out); err != nil {
		return nil, err
	}
	return out, nil
}

// defaultName is the ELF's base name without its extension, so that
// "build/fw.elf" is reported as "fw".
func defaultName(elf string) string {
	base := path.Base(filepath.ToSlash(elf))
	return strings.TrimSuffix(base, path.Ext(base))
}

// uniqueNames rejects a list where two targets would be reported under one
// name. Two builds writing the same ELF is fine and expected -- they run one
// after the other -- but they need telling apart in the report.
func uniqueNames(targets []target) error {
	seen := make(map[string]bool, len(targets))
	for _, t := range targets {
		if !validTargetName(t.Name) {
			return fmt.Errorf("target name %q: want at most %d bytes and no control character", t.Name, maxTargetName)
		}
		if seen[t.Name] {
			return fmt.Errorf("two targets are both named %q; give at least one an explicit name", t.Name)
		}
		seen[t.Name] = true
	}
	return nil
}

// sugarTargets expands the -targets package patterns into one host build per
// main package, so the common case need not be spelled out in JSON. Only
// packages on both revisions are built; a hand written build gets no such
// treatment, and one that fails on the base revision fails the run.
func sugarTargets(cfg config, outDir string) ([]target, error) {
	pkgs, err := mainPackages(cfg)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no main packages matched %q", cfg.targets)
	}
	out := make([]target, 0, len(pkgs))
	for _, pkg := range pkgs {
		name := path.Base(pkg)
		elf := filepath.Join(outDir, name) // Keeps artifacts out of the checkout.
		out = append(out, target{
			Name: name,
			// -trimpath and -buildvcs=false drop the two things that differ
			// between checkouts for reasons unrelated to the change: the build
			// directory and the stamped commit.
			Build: fmt.Sprintf("go build -trimpath -buildvcs=false -o %s %s",
				shellQuote(elf), shellQuote(pkg)),
			ELF: elf,
		})
	}
	return out, uniqueNames(out)
}

// shellQuote makes an argument safe for the shell the build command runs in, so
// a temp directory with a space in it does not split into two arguments.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// elfPath resolves where a target's binary landed in one checkout, as an
// absolute path.
func (t target) elfPath(dir string) string {
	p := t.ELF
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

// build runs a target's build command in one checkout. It goes through a shell
// so it can be written the way it would be typed.
func build(cfg config, t target, dir string) error {
	_, err := commandEnv(cfg, dir, []string{"sh", "-c", t.Build}, []string{buildGOFLAGS()})
	return err
}

// maxToolchain bounds the name a toolchain command prints.
const maxToolchain = 256

// toolchain runs t's toolchain command in one checkout, with the environment
// its build had, and returns the one line it prints.
func toolchain(cfg config, t target, dir string) (string, error) {
	out, err := commandEnv(cfg, dir, []string{"sh", "-c", t.ToolchainCommand}, []string{buildGOFLAGS()})
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(out))
	if !printable(name, maxToolchain) {
		return "", fmt.Errorf("toolchain_command %q printed %q: want one line of at most %d bytes",
			t.ToolchainCommand, truncate(name, 64), maxToolchain)
	}
	return name, nil
}

// buildGOFLAGS returns the GOFLAGS every build runs with. The checkouts differ
// in two ways unrelated to the change, and both reach the binary:
//   - Directory: absolute source paths land in .gopclntab and DWARF, so paths
//     of different lengths shift the size.
//   - VCS stamp: the base is a git worktree, whose .git is a file, and cmd/go
//     only takes a .git directory as a repo root. The head gets vcs.* build
//     settings and a pseudo-version the base lacks, and that text is stored
//     twice (go:buildinfo and runtime.modinfo.str), about 320 bytes.
//
// The inherited GOFLAGS go last so the caller can still override these, and
// flags in the build command itself override GOFLAGS altogether.
func buildGOFLAGS() string {
	flags := "-trimpath -buildvcs=false"
	if inherited := os.Getenv("GOFLAGS"); inherited != "" {
		flags += " " + inherited
	}
	return "GOFLAGS=" + flags
}

// stash copies a freshly built binary aside. Both sides run the same build
// command, so the head build can otherwise land on top of the base one.
func stash(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("the build did not produce %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

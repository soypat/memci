package membrowse

import (
	"bytes"
	"encoding/binary"
	"os"
	"runtime"
	"strings"
	"testing"
)

// The membrowse tool's own test cases for its .comment patterns, each a whole
// .comment section, and what it detects in them.
func TestCommentToolchain(t *testing.T) {
	for _, c := range []struct{ comment, want string }{
		{"GCC: (15:10.3-2021.07-4) 10.3.1 20210621 (release)", "gcc-10.3.1"},
		{"GCC: (crosstool-NG esp-14.2.0_20241119) 14.2.0", "gcc-14.2.0"},
		{"GCC: (GNU) 12.2.0", "gcc-12.2.0"},
		{"clang version 15.0.7", "clang-15.0.7"},
		{"Ubuntu clang version 14.0.0-1ubuntu1", "clang-14.0.0"},
		{"IAR ANSI C/C++ Compiler V9.40.1.375/W32 for ARM", "iar-9.40.1"},
		{"rustc 1.75.0 (82e1608df 2023-12-21)", "rustc-1.75.0"},
		{"rustc version 1.75.0", "rustc-1.75.0"},
		{"ARM Compiler 5.06 update 7 (build 960)", "armcc-5.06"},
		{"Component: Arm Compiler for Embedded 6.21 Tool: armlink", "armcc-6.21"},
		// clang wins over the GCC entry a C library leaves beside it, whatever
		// their order.
		{"GCC: (GNU) 12.2.0\x00clang version 15.0.7", "clang-15.0.7"},
		// TinyGo's runtime leaves a clang entry too; TinyGo is what built it.
		{"Linker: LLD 22.1.4\x00TinyGo version 0.45.0\x00clang version 22.1.4", "tinygo-0.45.0"},
		{"TinyGo version 0.35.0-dev-b34e349b", "tinygo-0.35.0"},
		{"some random bytes", ""},
		{"Linker: LLD 18.1.2", ""},
		{"", ""},
	} {
		var got string
		if name, v := toolchainOf([]byte(c.comment), nil); v != nil {
			got = name + "-" + string(v)
		}
		if got != c.want {
			t.Errorf("%q: %q, want %q", c.comment, got, c.want)
		}
	}
}

func buildInfo(version string, flags byte) []byte {
	b := make([]byte, 32)
	copy(b, buildInfoMagic)
	b[len(buildInfoMagic)] = 8
	b[len(buildInfoMagic)+1] = flags
	b = binary.AppendUvarint(b, uint64(len(version)))
	b = append(b, version...)
	return binary.AppendUvarint(b, 0) // No module information.
}

func TestGoBuildVersion(t *testing.T) {
	for _, c := range []struct {
		info []byte
		want string
	}{
		{buildInfo("go1.26.0", 2), "1.26.0"},
		{buildInfo("go1.26.0 X:nocoverageredesign", 2), "1.26.0"},
		{buildInfo("devel go1.27-abcdef Tue Dec 1 2026", 2), "devel"},
		{buildInfo("go1.26.0", 0), ""}, // Strings pointed to: Go before 1.18.
		{buildInfo("go1.26.0", 2)[:31], ""},
		{append(buildInfo("", 2)[:32], 0xff), ""}, // Length runs past the end.
		{nil, ""},
	} {
		if got := string(goBuildVersion(c.info)); got != c.want {
			t.Errorf("%q: %q, want %q", c.info, got, c.want)
		}
	}
}

func TestAnalyzeToolchain(t *testing.T) {
	var b Builder
	var a Analysis
	if err := b.Analyze(&a, bytes.NewReader(tinyboot(t, blinkyELF)), nil); err != nil {
		t.Fatal(err)
	}
	if got := string(a.Bytes(a.Toolchain)); got != "tinygo-0.35.0" {
		t.Errorf("blinky: toolchain %q", got)
	}

	// The test binary itself was built by Go's gc toolchain, which records its
	// version in .go.buildinfo and leaves no .comment.
	if runtime.GOOS != "linux" {
		t.Skip("the test binary is not an ELF binary")
	}
	exe, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Analyze(&a, bytes.NewReader(exe), nil); err != nil {
		t.Fatal(err)
	}
	want := "go-" + strings.TrimPrefix(strings.Fields(runtime.Version())[0], "go")
	if strings.HasPrefix(runtime.Version(), "devel") {
		want = "go-devel"
	}
	if got := string(a.Bytes(a.Toolchain)); got != want {
		t.Errorf("test binary: toolchain %q, want %q", got, want)
	}

	// A WebAssembly module records none.
	if err := b.Analyze(&a, bytes.NewReader(tinyboot(t, tinyWasm)), nil); err != nil {
		t.Fatal(err)
	}
	if a.Toolchain.n != 0 {
		t.Errorf("wasm: toolchain %q", a.Bytes(a.Toolchain))
	}
}

// A gc-built binary with cgo carries a GCC entry too; Go is what built it.
func TestGoOverComment(t *testing.T) {
	name, v := toolchainOf([]byte("GCC: (GNU) 12.2.0"), buildInfo("go1.26.0", 2))
	if name != "go" || string(v) != "1.26.0" {
		t.Errorf("%s-%s", name, v)
	}
}

// Command tinygo-main is firmware built from memci's core packages. It
// analyzes an ELF image it writes itself, as memci analyzes a target's build,
// checks the analysis against what it wrote, and encodes the MemBrowse
// requests memci would send. memci's CI builds it for the Raspberry Pi Pico
// and reports that build to MemBrowse, so the footprint of memci's core on a
// microcontroller is tracked commit by commit.
//
// It needs no hardware: go run ./testdata/tinygo-main runs the same checks on
// the host. It prints PASS, or FAIL and why.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/soypat/memci/footprint"
	"github.com/soypat/memci/membrowse"
	"github.com/soypat/tinyboot/build"
	"github.com/soypat/tinyboot/build/xld"
	"github.com/soypat/tinyboot/build/xobj"
)

// script is the memory map of TinyGo's targets/rp2040.ld, whose flash size
// comes from the linker command line as --defsym=__flash_size=2048K.
const script = `
MEMORY
{
    /* Reserve exactly 256 bytes at start of flash for second stage bootloader */
    BOOT2_TEXT (rx) : ORIGIN = 0x10000000, LENGTH = 256
    FLASH_TEXT (rx) : ORIGIN = 0x10000000 + 256, LENGTH = __flash_size - 256
    RAM (rwx)       : ORIGIN = 0x20000000, LENGTH = 256k
}

/* More flash data,32 bytes! */

_stack_size = 2K;
`

var ramdata [32]byte

const flashSize = 2048 << 10

func main() {
	if err := run(os.Stdout); err != nil {
		os.Stdout.WriteString("FAIL: " + err.Error() + "\n")
		os.Exit(1)
	}
}

// checker keeps the first failed check.
type checker struct{ err error }

func (c *checker) check(ok bool, what string) {
	if !ok && c.err == nil {
		c.err = errors.New(what)
	}
}

func run(w io.Writer) error {
	var sc xld.Script
	sc.Reset(nil)
	if err := sc.Defsym("__flash_size=2048K"); err != nil {
		return err
	}
	if err := sc.Parse(strings.NewReader(script)); err != nil {
		return err
	}
	if err := sc.Resolve(); err != nil {
		return err
	}
	bin := appendELF(nil)
	var b footprint.Builder
	var a footprint.Analysis
	for range 2 { // The second pass reuses every table the first grew.
		if err := b.Analyze(&a, bytes.NewReader(bin), int64(len(bin)), &sc); err != nil {
			return err
		}
	}

	var c checker
	c.check(errors.Is(b.LinesErr(), build.ErrNoDebugLine), "a binary without DWARF reports no line table")
	c.check(a.Format == xobj.FormatELF && a.Entry == entry, "format or entry point")

	boot2 := int32(sc.RegionIndex([]byte("BOOT2_TEXT")))
	flash := int32(sc.RegionIndex([]byte("FLASH_TEXT")))
	ram := int32(sc.RegionIndex([]byte("RAM")))
	c.check(len(a.Regions) == 3 && boot2 >= int32(ramdata[31]) && flash >= int32(ramdata[1]) && ram >= int32(ramdata[0]), "regions")
	if c.err != nil {
		return c.err
	}
	for i := range a.Regions {
		r := &a.Regions[i]
		c.check(!r.Inferred && bytes.Equal(a.Bytes(r.Name), sc.RegionName(i)), "region declared by the script")
	}
	c.check(a.Regions[flash].Origin == 0x10000100 && a.Regions[flash].Length == flashSize-256, "FLASH_TEXT evaluated")

	// Each section in the region its address is in; .data also in flash,
	// where its initial value is loaded from.
	sections := [...]struct {
		name               string
		addr, size, lma    uint64
		class              xobj.Class
		region, loadRegion int32
	}{
		{".text", textAddr, textSize, textAddr, xobj.ClassCode, flash, -1},
		{".data", dataAddr, dataSize, dataLMA, xobj.ClassData, ram, flash},
		{".bss", bssAddr, bssSize, bssAddr, xobj.ClassBSS, ram, -1},
	}
	n := 0
	for i := range a.Sections {
		s := &a.Sections[i]
		if !s.Resident {
			c.check(s.Region < 0 && s.LoadRegion < 0, "section in no region")
			continue
		}
		c.check(n < len(sections), "loaded sections")
		if c.err != nil {
			return c.err
		}
		want := sections[n]
		n++
		c.check(string(a.Bytes(s.Name)) == want.name && s.Addr == want.addr && s.MemSize == want.size &&
			s.LMA == want.lma && s.Class == want.class && s.Region == want.region && s.LoadRegion == want.loadRegion,
			"section "+want.name)
	}
	c.check(n == len(sections) && len(a.Sections) > n, "loaded sections")
	c.check(a.FileSize == int64(len(bin)) && a.HeaderBytes > 0, "file size")
	c.check(a.Regions[boot2].Used == 0, "BOOT2_TEXT used")
	c.check(a.Regions[flash].Used == textSize+dataSize, "FLASH_TEXT used")
	c.check(a.Regions[ram].Used == dataSize+bssSize, "RAM used")

	listed := 0
	for _, want := range symbols {
		if !want.skipped {
			listed++
		}
	}
	c.check(len(a.Symbols) == listed, "symbols")
	if c.err != nil {
		return c.err
	}
	i := 0
	for _, want := range symbols {
		if want.skipped {
			continue
		}
		s := &a.Symbols[i]
		i++
		bind := xobj.BindLocal
		if want.global {
			bind = xobj.BindGlobal
		}
		// The address is the symbol's first byte, the value what the symbol
		// table holds: one more for a Thumb function.
		c.check(string(a.Bytes(s.Name)) == want.name && s.Addr == want.addr && s.Value() == uint64(want.value) &&
			s.Size == uint64(want.size) && s.Func == (want.typ == sttFunc) && s.Untyped == (want.typ == sttNoType) &&
			s.Thumb == (want.value&1 != 0) && s.Bind == bind && string(a.Bytes(a.Sections[s.Sec].Name)) == want.sectionStr,
			"symbol "+want.name)
	}

	// The requests memci sends for this build.
	commit, err := membrowse.ParseHash("0123456789abcdef0123456789abcdef01234567")
	c.check(err == nil, "parsing a commit hash")
	meta := membrowse.Metadata{Target: "pico", Git: membrowse.Git{Commit: commit, Message: "firmware"}}
	meta.Git.Ancestry.Push(commit)
	r := membrowse.Report{Meta: meta, Analysis: membrowse.AppendAnalysis(nil, &a)}
	upload := r.AppendJSON(nil)
	c.check(json.Valid(upload) && bytes.Contains(upload, []byte(`"reset_handler"`)) &&
		bytes.Contains(upload, []byte(`{"name":".text","address":268435712,"size":`)), "upload body")

	var m membrowse.MetricsRequest
	m.Reset("pico", commit)
	c.check(m.Add("upload body", "B", float64(len(upload))) == nil, "metric")
	c.check(m.Add("symbols", "", float64(len(a.Symbols))) == nil, "metric")
	c.check(m.Add("symbols", "", 0) == membrowse.ErrDuplicateMetric, "duplicate metric")
	metrics := m.AppendJSON(nil)
	c.check(json.Valid(metrics), "metrics body")

	var resp membrowse.Response[membrowse.UploadResult]
	err = membrowse.DecodeResponse([]byte(`{"success": true, "message": "uploaded", "data": {
		"project_id": "p", "comparison_url": "https://membrowse.com/c",
		"alerts": {"budgets": [{"budget_name": "flash", "exceeded_regions": ["FLASH_TEXT"],
			"exceeded_by": {"FLASH_TEXT": 12}}]}}}`), &resp)
	c.check(err == nil && resp.Success && resp.Data.Alerts.Exceeded() &&
		resp.Data.Alerts.Budgets[0].ExceededBy["FLASH_TEXT"] == 12, "decoding an upload response")
	if c.err != nil {
		return c.err
	}

	out := append([]byte(nil), "PASS\n"...)
	for i := range a.Regions {
		rg := &a.Regions[i]
		out = append(out, "  "...)
		out = append(out, a.Bytes(rg.Name)...)
		out = append(out, ' ')
		out = strconv.AppendUint(out, rg.Used, 10)
		out = append(out, '/')
		out = strconv.AppendUint(out, rg.Length, 10)
		out = append(out, " bytes\n"...)
	}
	out = append(out, "  upload body "...)
	out = strconv.AppendInt(out, int64(len(upload)), 10)
	out = append(out, " bytes, metrics body "...)
	out = strconv.AppendInt(out, int64(len(metrics)), 10)
	out = append(out, " bytes\n"...)
	_, err = w.Write(out)
	return err
}

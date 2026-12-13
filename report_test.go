package main

import (
	"html"
	"strings"
	"testing"
)

func renderString(t *testing.T, sections []section) string {
	t.Helper()
	var b strings.Builder
	if err := renderSections(&b, defaultMarker, "Report", "`pr` compared against `main`.", sections); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestRenderEmptyTablesAreOmitted(t *testing.T) {
	// The whole point of the report is that it lists changes. Tables with no
	// rows are not rendered, and a report of nothing but those says so in one
	// line instead of printing empty structure.
	got := renderString(t, []section{{
		scope:    "5 benchmarks",
		headline: "Allocations unchanged.",
		tables: []table{
			{heading: "allocs/op", item: "Benchmark", format: trimFloat},
			{heading: "B/op", item: "Benchmark", format: trimFloat},
		},
	}})
	if strings.Contains(got, "allocs/op") || strings.Contains(got, "|") {
		t.Errorf("an empty section was rendered:\n%s", got)
	}
	if !strings.Contains(got, "No change across 5 benchmarks.") {
		t.Errorf("a report with nothing in it does not say so:\n%s", got)
	}
}

func TestRenderNothingChangedNamesWhatWasMeasured(t *testing.T) {
	// "Nothing moved" and "nothing was measured" look identical from the
	// outside, so the one line the report does print distinguishes them. The
	// per-half clauses are dropped: repeating "unchanged" twice says less.
	got := renderString(t, []section{
		{scope: "1 binary", headline: "Binary size unchanged."},
		{scope: "5 benchmarks", headline: "Allocations unchanged."},
	})
	if !strings.Contains(got, "No change across 1 binary and 5 benchmarks.") {
		t.Errorf("the report does not say what it measured:\n%s", got)
	}
	if strings.Contains(got, "Binary size unchanged.") {
		t.Errorf("the per-half clauses were repeated under the summary:\n%s", got)
	}
	// And with nothing measured at all there is still a sentence.
	if got := renderString(t, nil); !strings.Contains(got, "No change.") {
		t.Errorf("an empty report says nothing:\n%s", got)
	}
}

func TestRenderHeadlinesShareOneParagraph(t *testing.T) {
	// Both halves report in a single sentence pair under the title, in section
	// order, with the tables following underneath.
	rows := []Row{{Name: "runtime", Base: 10, Head: 20, baseOK: true, headOK: true}}
	got := renderString(t, []section{
		{scope: "1 binary", headline: "Binary size +193 B: `blinky` +193 B.",
			tables: []table{{heading: "blinky — +193 B", item: "package", format: humanBytes, rows: rows}}},
		{scope: "5 benchmarks", headline: "Allocations +2 B/op across 1 benchmark."},
	})
	want := "Binary size +193 B: `blinky` +193 B. Allocations +2 B/op across 1 benchmark.\n\n"
	if !strings.Contains(got, want) {
		t.Errorf("the halves do not share one paragraph:\n%s", got)
	}
	if strings.Index(got, want) > strings.Index(got, "| package |") {
		t.Errorf("the paragraph does not come before the tables:\n%s", got)
	}
}

func TestRenderFoldsDetailsAway(t *testing.T) {
	rows := []Row{{Group: "httpsrv", Name: "encoding/json", Unit: "bytes", Head: 59092, headOK: true}}
	got := renderString(t, []section{{
		headline: "Total go +54.62 KiB, tinygo +1.2 KiB.",
		tables: []table{{
			heading: "Totals", group: "binary", item: "toolchain", format: humanBytes,
			rows: []Row{{Group: "httpsrv", Name: "go", Base: 100, Head: 200, baseOK: true, headOK: true}},
		}},
		details: []table{
			{heading: "httpsrv (go) — +57.71 KiB", item: "package", format: humanBytes, rows: rows},
			{heading: "httpsrv (tinygo) — +1.2 KiB", item: "package", format: humanBytes, rows: rows},
		},
		detailsSummary: "Breakdown by package",
	}})

	// The headline and the totals stay in front of the fold; everything that
	// explains them goes behind it, in one block rather than one per binary.
	head, tail, found := strings.Cut(got, "<details>")
	if !found {
		t.Fatalf("no details element:\n%s", got)
	}
	if !strings.Contains(head, "Total go +54.62 KiB") || !strings.Contains(head, "| binary | toolchain |") {
		t.Errorf("the headline or the totals table was folded away:\n%s", head)
	}
	if strings.Count(got, "<details>") != 1 || strings.Count(got, "</details>") != 1 {
		t.Errorf("want exactly one details element:\n%s", got)
	}
	for _, want := range []string{"httpsrv (go) — +57.71 KiB", "httpsrv (tinygo) — +1.2 KiB"} {
		if !strings.Contains(tail, want) {
			t.Errorf("breakdown %q is not inside the details:\n%s", want, tail)
		}
	}
	// GitHub renders Markdown in a details block only when blank lines separate
	// it from the tags. Without these the tables show up as literal pipes.
	if !strings.Contains(got, "<summary>Breakdown by package</summary>\n\n") {
		t.Errorf("no blank line after the summary:\n%s", got)
	}
	if !strings.Contains(got, "\n\n</details>") {
		t.Errorf("no blank line before the closing tag:\n%s", got)
	}
	assertRectangular(t, got)
}

func TestRenderDetailsOnlySection(t *testing.T) {
	// A section whose only content is folded away still has to render: the old
	// rule looked at the visible tables alone and would have dropped it.
	got := renderString(t, []section{{
		details: []table{{heading: "httpsrv", item: "package", format: humanBytes,
			rows: []Row{{Name: "runtime", Base: 10, Head: 20, baseOK: true, headOK: true}}}},
	}})
	if !strings.Contains(got, "<details>") || !strings.Contains(got, "| <code>runtime</code> |") {
		t.Errorf("a section with only folded tables was dropped:\n%s", got)
	}
	// And with no summary of its own it still gets a usable label.
	if !strings.Contains(got, "<summary>Breakdown</summary>") {
		t.Errorf("no default summary label:\n%s", got)
	}
}

func TestRenderEmptyDetailsAreOmitted(t *testing.T) {
	// Tables with no rows render nothing, so the details element they would have
	// gone into must not appear empty.
	got := renderString(t, []section{{
		headline: "No change across 2 binaries.",
		details:  []table{{heading: "httpsrv", item: "package", format: humanBytes}},
	}})
	if strings.Contains(got, "<details>") {
		t.Errorf("an empty details element was rendered:\n%s", got)
	}
}

func TestRenderMarkerIsFirst(t *testing.T) {
	// The commenter finds its previous comment by this marker; if it moves or
	// disappears every push posts a new comment.
	got := renderString(t, nil)
	if !strings.HasPrefix(got, defaultMarker) {
		t.Errorf("report does not start with the marker:\n%s", got)
	}
}

func TestRenderSizeTable(t *testing.T) {
	rows := []Row{
		{Group: "httpsrv", Name: "encoding/json", Unit: "bytes", Head: 59092, headOK: true},
		{Group: "httpsrv", Name: "runtime", Unit: "bytes", Base: 501482, Head: 502301, baseOK: true, headOK: true},
		{Group: "httpsrv", Name: "old/pkg", Unit: "bytes", Base: 4096, baseOK: true},
	}
	got := renderString(t, []section{{
		headline: "Total +54.62 KiB.",
		tables: []table{{
			heading: "httpsrv — +54.62 KiB",
			item:    "package", format: humanBytes, rows: rows, omitted: 3,
		}},
	}})

	// A size table names its binary in the heading, so repeating it in every
	// row would be noise; the grouping column is dropped.
	got = html.UnescapeString(got)
	if strings.Contains(got, "<code>httpsrv</code> | <code>encoding/json</code>") {
		t.Errorf("the redundant grouping column was rendered:\n%s", got)
	}
	for _, want := range []string{
		"| package | base | head | Δ |  |",
		"| <code>encoding/json</code> | — | 57.71 KiB | +57.71 KiB | new |",
		"| <code>old/pkg</code> | 4 KiB | — | -4 KiB | gone |",
		"_3 smaller change(s) not shown._",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing line %q in:\n%s", want, got)
		}
	}
	// Every row must have the same number of cells as the header, or GitHub
	// silently mangles the table.
	assertRectangular(t, got)
}

func TestRenderBenchTableKeepsGroupColumn(t *testing.T) {
	// Benchmarks from different packages share one table, so the package has to
	// stay visible.
	got := renderString(t, []section{{
		tables: []table{{
			heading: "allocs/op", group: "Package", item: "Benchmark", format: trimFloat,
			rows: []Row{{Group: "filesystem", Name: "BenchmarkStat", Base: 1, Head: 3, baseOK: true, headOK: true}},
		}},
	}})
	if !strings.Contains(got, "| Package | Benchmark | base | head | Δ |  |") {
		t.Errorf("the grouping column was dropped from a benchmark table:\n%s", got)
	}
	if !strings.Contains(got, "| <code>filesystem</code> | <code>BenchmarkStat</code> | 1 | 3 | +2 | +200.0% |") {
		t.Errorf("unexpected benchmark row in:\n%s", got)
	}
	assertRectangular(t, got)
}

func TestRenderEscapesPipes(t *testing.T) {
	// Go type and symbol names contain pipes often enough to matter, and an
	// unescaped one silently splits the row into an extra column.
	got := renderString(t, []section{{
		tables: []table{{
			item: "symbol", format: humanBytes,
			rows: []Row{{Name: "pkg.fn[chan|int]", Base: 10, Head: 20, baseOK: true, headOK: true}},
		}},
	}})
	if strings.Contains(got, `[chan|int]`) || !strings.Contains(html.UnescapeString(got), `pkg.fn[chan|int]`) {
		t.Errorf("a pipe in a name was not escaped:\n%s", got)
	}
	assertRectangular(t, got)
}

// assertRectangular checks every Markdown table in s has a constant column
// count. GitHub drops cells past the header width without complaining, so a
// mismatch loses data in the rendered comment.
func assertRectangular(t *testing.T, s string) {
	t.Helper()
	want, inTable := 0, false
	for i, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(line, "|") {
			inTable = false
			continue
		}
		// An escaped pipe is cell content, not a separator.
		n := strings.Count(strings.ReplaceAll(line, `\|`, ""), "|")
		if !inTable {
			want, inTable = n, true
			continue
		}
		if n != want {
			t.Errorf("line %d has %d column separators, want %d:\n\t%s", i+1, n, want, line)
		}
	}
}

func TestToleranceDropsUnchanged(t *testing.T) {
	// The report is a list of changes. A row whose measurement did not move is
	// the single most common case and must never reach a table.
	r := Row{Base: 100, Head: 100, baseOK: true, headOK: true}
	if (tolerance{}).significant(r) {
		t.Error("an unchanged row is significant")
	}
}

func TestToleranceBounds(t *testing.T) {
	row := func(base, head float64) Row {
		return Row{Base: base, Head: head, baseOK: true, headOK: true}
	}
	tol := tolerance{abs: 8, pct: 1}
	for _, tc := range []struct {
		name string
		row  Row
		want bool
	}{
		{"below both bounds", row(1000, 1004), false},
		{"above bytes, below percent", row(10000, 10020), false},
		{"above percent, below bytes", row(100, 104), false},
		{"above both bounds", row(1000, 1100), true},
		{"shrinkage counts too", row(1000, 900), true},
		// The bounds say "smaller than", so a change that lands exactly on them
		// is reported.
		{"exactly on both bounds", row(800, 808), true},
		{"exactly on bytes, under percent", row(1600, 1608), false},
	} {
		if got := tol.significant(tc.row); got != tc.want {
			t.Errorf("%s: significant = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestToleranceAlwaysKeepsAppearances(t *testing.T) {
	// A benchmark or symbol that appeared or vanished is structural news, not
	// noise, however small the quantity involved.
	tol := tolerance{abs: 1e9, pct: 1e9}
	added := Row{Head: 1, headOK: true}
	removed := Row{Base: 1, baseOK: true}
	if !tol.significant(added) || !tol.significant(removed) {
		t.Error("an appearance or disappearance was filtered out as noise")
	}
	// A row absent from both sides is not news; it is nothing.
	if tol.significant(Row{}) {
		t.Error("an empty row is significant")
	}
}

func TestZeroToleranceKeepsEveryChange(t *testing.T) {
	// Allocation counts and binary sizes are exact, so the smallest possible
	// change must survive.
	r := Row{Base: 1000, Head: 1001, baseOK: true, headOK: true}
	if !(tolerance{}).significant(r) {
		t.Error("a one unit change was dropped at zero tolerance")
	}
}

func TestBenchRowsMarksOneSidedRows(t *testing.T) {
	bytesRows, _ := benchRows([]BenchResult{
		{Package: "p", Name: "Both", BytesBase: ptr(10.0), BytesHead: ptr(12.0)},
		{Package: "p", Name: "OnlyBase", BytesBase: ptr(5.0)},
		{Package: "p", Name: "OnlyHead", BytesHead: ptr(7.0)},
	})
	if len(bytesRows) != 3 {
		t.Fatalf("got %d rows, want 3", len(bytesRows))
	}
	byName := map[string]Row{}
	for _, r := range bytesRows {
		byName[r.Name] = r
	}
	if r := byName["OnlyHead"]; !r.Added() || r.Removed() {
		t.Errorf("OnlyHead: added=%v removed=%v, want added", r.Added(), r.Removed())
	}
	if r := byName["OnlyBase"]; !r.Removed() || r.Added() {
		t.Errorf("OnlyBase: added=%v removed=%v, want removed", r.Added(), r.Removed())
	}
	if r := byName["Both"]; r.Added() || r.Removed() || r.Delta() != 2 {
		t.Errorf("Both: %+v, want a plain +2 change", r)
	}
}

func TestBenchRowsDistinguishesZeroFromAbsent(t *testing.T) {
	// A benchmark that legitimately reports 0 allocs/op must not be confused
	// with one that does not exist on that side; they render differently.
	_, rows := benchRows([]BenchResult{{Package: "p", Name: "B", AllocsBase: ptr(0.0), AllocsHead: ptr(3.0)}})
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].Added() {
		t.Error("a measured zero was reported as an addition")
	}
	if !rows[0].baseOK {
		t.Error("a measured zero was recorded as unmeasured")
	}
}

func ptr[T any](v T) *T { return &v }

func TestSortRowsByMagnitude(t *testing.T) {
	rows := []Row{
		{Name: "small", Base: 100, Head: 101, baseOK: true, headOK: true},
		{Name: "shrunk", Base: 100, Head: 50, baseOK: true, headOK: true},
		{Name: "grown", Base: 100, Head: 130, baseOK: true, headOK: true},
	}
	sortRows(rows)
	want := []string{"shrunk", "grown", "small"}
	for i, name := range want {
		if rows[i].Name != name {
			t.Fatalf("position %d is %q, want %q (a large shrink must outrank a small growth)",
				i, rows[i].Name, name)
		}
	}
}

func TestSortRowsIsStableByName(t *testing.T) {
	rows := []Row{
		{Group: "b", Name: "x", Base: 1, Head: 2, baseOK: true, headOK: true},
		{Group: "a", Name: "y", Base: 1, Head: 2, baseOK: true, headOK: true},
	}
	sortRows(rows)
	if rows[0].Group != "a" {
		t.Error("equal deltas are not ordered by group, so the report is not reproducible")
	}
}

func TestTrim(t *testing.T) {
	rows := make([]Row, 10)
	shown, omitted := trim(rows, 4)
	if len(shown) != 4 || omitted != 6 {
		t.Errorf("trim(10, 4) = %d shown, %d omitted; want 4, 6", len(shown), omitted)
	}
	if shown, omitted := trim(rows, 0); len(shown) != 10 || omitted != 0 {
		t.Errorf("trim(10, 0) = %d shown, %d omitted; want all rows", len(shown), omitted)
	}
	if shown, omitted := trim(rows, 20); len(shown) != 10 || omitted != 0 {
		t.Errorf("trim(10, 20) = %d shown, %d omitted; want all rows", len(shown), omitted)
	}
}

func TestPercent(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  Row
		want string
	}{
		{"growth", Row{Base: 100, Head: 150, baseOK: true, headOK: true}, "+50.0%"},
		{"shrinkage", Row{Base: 100, Head: 50, baseOK: true, headOK: true}, "-50.0%"},
		{"added", Row{Head: 10, headOK: true}, "new"},
		{"removed", Row{Base: 10, baseOK: true}, "gone"},
		{"from a measured zero", Row{Base: 0, Head: 10, baseOK: true, headOK: true}, ""},
	} {
		if got := percent(tc.row); got != tc.want {
			t.Errorf("%s: percent = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1 KiB"},
		{1536, "1.50 KiB"},
		{1 << 20, "1 MiB"},
		{-2048, "-2 KiB"},
	} {
		if got := humanBytes(tc.in); got != tc.want {
			t.Errorf("humanBytes(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSignedBy(t *testing.T) {
	if got := signedBy(1024, humanBytes); got != "+1 KiB" {
		t.Errorf("growth = %q, want +1 KiB", got)
	}
	if got := signedBy(-1024, humanBytes); got != "-1 KiB" {
		t.Errorf("shrinkage = %q, want -1 KiB", got)
	}
}

func TestTotalsTable(t *testing.T) {
	rows := []Row{
		{Name: "host", Unit: "bytes", Base: 100, Head: 150, baseOK: true, headOK: true},
		{Name: "fw", Unit: "bytes", Flags: "`-mem`", Base: 100, Head: 90, baseOK: true, headOK: true},
	}

	// One target's total is already in the headline, so the table would only
	// repeat it.
	if _, ok := totalsTable(rows[:1]); ok {
		t.Error("a single target produced a totals table")
	}

	tbl, ok := totalsTable(rows)
	if !ok {
		t.Fatal("two targets produced no totals table")
	}
	if tbl.rows[0].Name != "host" {
		t.Errorf("rows not ordered by magnitude: %+v", tbl.rows)
	}
	if tbl.flags == "" || !strings.Contains(tbl.footer, "`-mem`") {
		t.Errorf("the table does not say the two rows count different things: flags %q, footer %q", tbl.flags, tbl.footer)
	}
	var b strings.Builder
	tbl.render(&b)
	got := b.String()
	for _, want := range []string{"| target | flags |", "| <code>host</code> |  |", "| <code>fw</code> | `-mem` |"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// The table comes first; the explanation of its flags follows it.
	if strings.Index(got, "| target |") > strings.Index(got, "loadable image") {
		t.Errorf("the flags footnote is above the table:\n%s", got)
	}
	assertRectangular(t, got)
}

func TestTotalsTableDropsUnchangedTargets(t *testing.T) {
	rows := []Row{
		{Name: "host", Unit: "bytes", Base: 100, Head: 100, baseOK: true, headOK: true},
		{Name: "fw", Unit: "bytes", Base: 100, Head: 100, baseOK: true, headOK: true},
	}
	if _, ok := totalsTable(rows); ok {
		t.Error("targets that did not move produced a totals table")
	}
}

func TestTotalsTableWithoutFlags(t *testing.T) {
	// With no flags in play there is nothing to put in the column or explain.
	rows := []Row{
		{Name: "a", Unit: "bytes", Base: 100, Head: 150, baseOK: true, headOK: true},
		{Name: "b", Unit: "bytes", Base: 100, Head: 90, baseOK: true, headOK: true},
	}
	tbl, _ := totalsTable(rows)
	if tbl.flags != "" || tbl.footer != "" {
		t.Errorf("targets without flags produced a flags column or footer: %q, %q", tbl.flags, tbl.footer)
	}
}

func TestQuantity(t *testing.T) {
	// A firmware repo often has one command and one benchmark, and "1 binaries"
	// in a PR comment reads like a bug.
	if got := quantity(1, "binary", "binaries"); got != "1 binary" {
		t.Errorf("got %q", got)
	}
	if got := quantity(3, "binary", "binaries"); got != "3 binaries" {
		t.Errorf("got %q", got)
	}
}

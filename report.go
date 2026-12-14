package main

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// render writes the report of r as Markdown, linking each target's MemBrowse
// report in links, which is keyed by target name and may be nil.
//
// r may come from a job that ran the change's code, which chose every string
// in it: the names of targets, symbols, packages, files and benchmarks, the
// revisions' names, the title and the build commands. Each is rendered with
// [literal], so the report, posted as the repository's bot, holds no link,
// mention or markup of the change's making.
func render(w io.Writer, r *Run, links map[string]string) error {
	var sections []section
	if len(r.Targets) > 0 {
		sections = append(sections, sizeSection(r, links))
	}
	if r.Bench != nil {
		sections = append(sections, benchSection(r.Bench, r.Top))
	}
	title, subtitle := reportTitle(r.Title, r.HeadRef, r.BaseRef)
	return renderSections(w, r.Marker, title, subtitle, sections)
}

// sizeSection is the report's binary size half.
func sizeSection(r *Run, links map[string]string) section {
	var sec section
	var totalRows, regionRows []Row
	var compared []*TargetRun // Targets the base also builds.
	var summaries, fresh, uploads []string
	for i := range r.Targets {
		t := &r.Targets[i]
		if link, ok := links[t.Name]; ok {
			uploads = append(uploads, link)
		}
		if t.HeadOnly {
			size := humanBytes(float64(t.Head))
			if t.Identical { // Not built, by -identical.
				size = "not built: identical to its parent"
			}
			fresh = append(fresh, literal(t.Name)+" ("+size+")")
			continue
		}
		compared = append(compared, t)
		delta := float64(t.Head - t.Base)
		if delta != 0 {
			summaries = append(summaries, literal(t.Name)+" "+signedBy(delta, humanBytes))
		}
		totalRows = append(totalRows, Row{
			Name: t.Name, Unit: "bytes", Flags: targetFlags(t),
			Base: float64(t.Base), Head: float64(t.Head),
			baseOK: t.Base != 0, headOK: t.Head != 0,
		})
		for _, g := range t.Regions {
			regionRows = append(regionRows, Row{
				Group: t.Name, Name: g.Name, Unit: "bytes", Flags: humanBytes(float64(g.Limit)),
				Base: float64(g.Base), Head: float64(g.Head),
				baseOK: g.Base != 0, headOK: g.Head != 0,
			})
		}

		rows := keep(changeRows(t, r.Kind), tolerance{})
		sortRows(rows)
		if len(rows) == 0 {
			if delta == 0 {
				sec.unchanged = append(sec.unchanged, literal(t.Name))
			}
			continue
		}
		shown, more := trim(rows, r.Top)
		sec.details = append(sec.details, table{
			// The target is named in the heading and the build line below it, so
			// the rows need only name the unit of attribution.
			heading: literal(t.Name) + " — " + signedBy(delta, humanBytes),
			note:    literal(strings.Join(strings.Fields(t.Build), " ")),
			item:    r.Kind,
			format:  humanBytes, rows: shown, omitted: more,
		})
	}

	sec.scope = quantity(len(r.Targets), "binary", "binaries")
	switch {
	case len(compared) == 0:
		// Nothing to compare; the note below says why.
	case len(summaries) == 0:
		sec.headline = "Binary size unchanged."
	case len(compared) == 1:
		sec.headline = fmt.Sprintf("Binary size %s.", signedBy(float64(compared[0].Head-compared[0].Base), humanBytes))
	default:
		sec.headline = fmt.Sprintf("Binary size: %s.", strings.Join(summaries, ", "))
	}
	if len(fresh) > 0 {
		// A target the base's build list lacks has no base build: its size is
		// not a change this PR makes to anything, so it is named, not counted.
		why := "New in " + literal(r.HeadRef) + "'s build list"
		if r.BaseRef == "" {
			why = "Measured without a base"
		}
		sec.notes = append(sec.notes, fmt.Sprintf("%s, so not compared: %s.", why, strings.Join(fresh, ", ")))
	}
	if t, ok := totalsTable(totalRows); ok {
		sec.tables = append(sec.tables, t)
	}
	if rows := keep(regionRows, tolerance{}); len(rows) > 0 {
		sec.tables = append(sec.tables, table{
			heading: "Memory regions", group: "target", item: "region", flags: "size",
			format: humanBytes, rows: rows,
		})
	}
	if len(uploads) > 0 {
		sec.notes = append(sec.notes, "✨ **MemBrowse:** "+strings.Join(uploads, " · "))
	}
	sec.detailsSummary = "Breakdown by " + r.Kind
	return sec
}

// changeRows are a target's changes as rows. An entry for the bytes of a
// section no item accounts for is named with its section, since every
// section has one.
func changeRows(t *TargetRun, kind string) []Row {
	rows := make([]Row, 0, len(t.Changes))
	for _, c := range t.Changes {
		name := c.Name
		switch {
		case c.Name == "[unattributed]" && c.Section != "":
			name += " " + c.Section
		case kind == "line":
			name += ":" + strconv.FormatUint(uint64(c.Line), 10)
		}
		rows = append(rows, Row{
			Group: t.Name, Name: name, Unit: "bytes",
			Base: float64(c.Base), Head: float64(c.Head),
			baseOK: c.Base != 0, headOK: c.Head != 0,
		})
	}
	return rows
}

// totalsTable puts every target's bottom line in one place. It earns its space
// only when there are several: with one target the headline already carries the
// number.
func totalsTable(rows []Row) (table, bool) {
	if len(rows) < 2 {
		return table{}, false
	}
	rows = keep(rows, tolerance{})
	if len(rows) == 0 {
		return table{}, false
	}
	sortRows(rows)
	tbl := table{
		heading: "Totals",
		item:    "target",
		format:  humanBytes, rows: rows,
	}
	// Putting a file's bytes next to a loadable image is fine as long as the
	// table admits that is what it is doing. The flags say which row counts
	// what, and the footer says what the flags mean.
	for _, r := range rows {
		if r.Flags != "" {
			tbl.flags = "flags"
			tbl.footer = "_`-mem`: counts only the loadable image and `.bss`, usually used for firmware images._"
			break
		}
	}
	return tbl, true
}

// targetFlags lists the memci flags a target was measured with, as shown in the
// totals table.
func targetFlags(t *TargetRun) string {
	if t.Mem {
		return "`-mem`"
	}
	return ""
}

// benchSection is the report's benchmark half.
func benchSection(b *Benchmarks, top int) section {
	byteRows, allocRows := benchRows(b.Results)
	// Allocation counts are whole numbers produced by the same code path every
	// run, so any change is real and the tolerance stays at zero. Bytes per op
	// is an average over iterations and moves a little on its own, so it gets
	// the configured slack.
	allocRows = keep(allocRows, tolerance{})
	byteRows = keep(byteRows, tolerance{abs: b.TolBytes, pct: b.TolPct})
	sortRows(allocRows)
	sortRows(byteRows)
	shorten(allocRows, b.Module)
	shorten(byteRows, b.Module)

	note := ""
	if b.TolBytes > 0 || b.TolPct > 0 {
		note = fmt.Sprintf("_Changes below %s bytes or %s%% are omitted as measurement noise._",
			trimFloat(b.TolBytes), trimFloat(b.TolPct))
	}
	measured := 0
	for _, r := range b.Results {
		if r.BytesHead != nil || r.AllocsHead != nil {
			measured++
		}
	}
	allocShown, allocMore := trim(allocRows, top)
	byteShown, byteMore := trim(byteRows, top)
	return section{
		scope:    quantity(measured, "benchmark", "benchmarks"),
		headline: allocHeadline(allocRows, byteRows),
		tables: []table{
			{heading: "allocs/op", group: "Package", item: "Benchmark",
				format: trimFloat, rows: allocShown, omitted: allocMore},
			{heading: "B/op", note: note, group: "Package", item: "Benchmark",
				format: trimFloat, rows: byteShown, omitted: byteMore},
		},
	}
}

// benchRows returns one set of rows per metric. Each metric gets its own table
// because they answer different questions: an allocs/op change is a
// structural change to the code, while a B/op change is often just a
// differently sized buffer.
func benchRows(results []BenchResult) (bytesRows, allocRows []Row) {
	row := func(r *BenchResult, unit string, base, head *float64) (Row, bool) {
		row := Row{Group: r.Package, Name: r.Name, Unit: unit, baseOK: base != nil, headOK: head != nil}
		if base != nil {
			row.Base = *base
		}
		if head != nil {
			row.Head = *head
		}
		return row, base != nil || head != nil
	}
	for i := range results {
		r := &results[i]
		if row, ok := row(r, "B/op", r.BytesBase, r.BytesHead); ok {
			bytesRows = append(bytesRows, row)
		}
		if row, ok := row(r, "allocs/op", r.AllocsBase, r.AllocsHead); ok {
			allocRows = append(allocRows, row)
		}
	}
	return bytesRows, allocRows
}

// allocHeadline states what the benchmarks did in one clause.
//
// The two figures are the net across the benchmarks that moved, which is a
// severity indicator rather than a measurement of anything -- bytes per op do
// not add up across different benchmarks -- so the sentence says how many
// benchmarks it is summing over and the table below gives them one by one.
func allocHeadline(allocRows, byteRows []Row) string {
	changed := make(map[key]bool)
	var netAllocs, netBytes float64
	for _, r := range allocRows {
		changed[key{r.Group, r.Name}] = true
		netAllocs += r.Delta()
	}
	for _, r := range byteRows {
		changed[key{r.Group, r.Name}] = true
		netBytes += r.Delta()
	}
	if len(changed) == 0 {
		return "Allocations unchanged."
	}
	var parts []string
	if netAllocs != 0 {
		parts = append(parts, signedBy(netAllocs, trimFloat)+" allocs/op")
	}
	if netBytes != 0 {
		parts = append(parts, signedBy(netBytes, trimFloat)+" B/op")
	}
	across := quantity(len(changed), "benchmark", "benchmarks")
	if len(parts) == 0 {
		// Rises and falls that cancel out. The net is zero and the code still
		// moved, so the count is the whole of what there is to say.
		return fmt.Sprintf("Allocations changed across %s.", across)
	}
	return fmt.Sprintf("Allocations %s across %s.", strings.Join(parts, ", "), across)
}

// quantity renders an amount with the right noun. A firmware repo often has a
// single command and a single benchmark, and "1 binaries" in a PR comment reads
// like a bug.
func quantity(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// shorten rewrites package paths in place to their module-relative form.
func shorten(rows []Row, module string) {
	for i := range rows {
		rows[i].Group = trimPkg(rows[i].Group, module)
	}
}

// table is one rendered section of the report: a heading, an optional note, and
// the rows that changed. A table with no rows is not rendered at all, which is
// what keeps the report to just the things that moved.
type table struct {
	heading string
	note    string
	group   string // Header for the grouping column. Empty omits the column.
	item    string // Header for the item column.
	flags   string // Header for a column of each row's Flags. Empty omits the column.
	format  func(float64) string
	rows    []Row
	omitted int    // Rows trimmed by -top, mentioned in a footer so the trim is visible.
	footer  string // Printed under the table, e.g. to explain the flags column.
}

// section holds the tables for one half of the report plus the sentence that
// stands in for them.
//
// A section has no heading of its own: the report is short enough that a
// heading per half is a level of structure it does not need, and the tables
// name themselves.
type section struct {
	// headline is this half's clause of the paragraph under the title, stated
	// even when nothing moved -- "the binary did not change size" is a result.
	headline string
	// scope is what the half measured, e.g. "2 binaries". It is used only when
	// nothing anywhere changed, where the difference between "this change is
	// free" and "the job measured nothing" is worth a few words.
	scope  string
	tables []table

	// details holds the tables folded away behind a summary. What moved and by
	// how much is the answer; which package it came from is the explanation,
	// and a comment that opens with twenty package tables buries the answer in
	// it. Everything is still there, one click down.
	details        []table
	detailsSummary string
	// unchanged names the items that were measured and did not move. They are
	// listed at the end of the breakdown so a reader scanning it for their binary
	// can tell it was measured rather than forgotten.
	unchanged []string
	// notes are paragraphs shown after the tables, unfolded: things a reader
	// would otherwise take for a missing measurement, like a target there was
	// nothing to compare against.
	notes []string
}

// reportTitle names the report and, when the name does not already say it, the
// line stating what was compared against what.
//
// The default title carries both revisions because the report is read as one
// comment among many on a busy PR, and "which branch is this about" is the
// first question it has to answer. A title someone chose with -title makes no
// such promise, so the revisions keep their own line underneath it.
func reportTitle(title, headRef, baseRef string) (string, string) {
	if baseRef == "" { // Measured without a base.
		if title != "" {
			return literal(title), literal(headRef) + " measured alone."
		}
		return "[memci](https://github.com/soypat/memci) size/alloc report of " + literal(headRef), ""
	}
	if title != "" {
		return literal(title), fmt.Sprintf("%s compared against %s.", literal(headRef), literal(baseRef))
	}
	return fmt.Sprintf("[memci](https://github.com/soypat/memci) size/alloc report %s vs. %s", literal(headRef), literal(baseRef)), ""
}

// renderSections writes the whole Markdown report. marker is an HTML comment
// that lets a PR commenter find and update its previous comment rather than
// posting a new one each push.
func renderSections(w io.Writer, marker, title, subtitle string, sections []section) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n## %s\n\n", marker, title)
	if subtitle != "" {
		fmt.Fprintf(&b, "%s\n\n", subtitle)
	}

	// The halves are rendered first so that the paragraph under the title can
	// say something different when none of them found anything.
	var body strings.Builder
	var headlines, scopes []string
	for _, s := range sections {
		s.render(&body)
		if s.headline != "" {
			headlines = append(headlines, s.headline)
		}
		if s.scope != "" {
			scopes = append(scopes, s.scope)
		}
	}
	switch {
	case body.Len() == 0 && len(scopes) > 0:
		fmt.Fprintf(&b, "No change across %s.\n", strings.Join(scopes, " and "))
	case body.Len() == 0:
		b.WriteString("No change.\n")
	default:
		if len(headlines) > 0 {
			fmt.Fprintf(&b, "%s\n\n", strings.Join(headlines, " "))
		}
		b.WriteString(body.String())
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// render writes a section's tables, folded ones included. The headline is the
// caller's business: every half contributes one clause to a single paragraph
// rather than a block of its own.
func (s section) render(b *strings.Builder) {
	var body, folded strings.Builder
	for _, t := range s.tables {
		t.render(&body)
	}
	for _, n := range s.notes {
		fmt.Fprintf(&body, "%s\n\n", n)
	}
	for _, t := range s.details {
		t.render(&folded)
	}
	if body.Len() == 0 && folded.Len() == 0 {
		return
	}
	b.WriteString(body.String())
	if folded.Len() > 0 {
		// Only alongside a breakdown: when nothing moved at all the report's
		// opening line already says so.
		if len(s.unchanged) > 0 {
			fmt.Fprintf(&folded, "**%s — no change**\n\n", strings.Join(s.unchanged, ", "))
		}
		summary := s.detailsSummary
		if summary == "" {
			summary = "Breakdown"
		}
		// The blank lines around the body are load bearing: GitHub renders the
		// Markdown inside a <details> only when it is separated from the tags,
		// and without them the tables arrive as literal pipes.
		fmt.Fprintf(b, "<details>\n<summary>%s</summary>\n\n%s</details>\n\n", summary, folded.String())
	}
}

func (t table) render(b *strings.Builder) {
	if len(t.rows) == 0 {
		return
	}
	if t.heading != "" {
		fmt.Fprintf(b, "**%s**\n\n", t.heading)
	}
	if t.note != "" {
		fmt.Fprintf(b, "%s\n\n", t.note)
	}
	// The grouping column is dropped when every row shares a group, which is the
	// case for a size table: the binary is already named in the heading.
	header := []string{t.item, "base", "head", "Δ", ""}
	align := []string{"---", "---:", "---:", "---:", "---:"}
	if t.flags != "" {
		header = append([]string{t.item, t.flags}, header[1:]...)
		align = append([]string{"---", "---"}, align[1:]...)
	}
	if t.group != "" {
		header = append([]string{t.group}, header...)
		align = append([]string{"---"}, align...)
	}
	writeRow(b, header)
	writeRow(b, align)
	for _, r := range t.rows {
		cells := []string{
			literal(r.Name),
			t.side(r.Base, r.baseOK), t.side(r.Head, r.headOK),
			signedBy(r.Delta(), t.format), percent(r),
		}
		if t.flags != "" {
			// Flags are memci's own words.
			cells = append([]string{cells[0], r.Flags}, cells[1:]...)
		}
		if t.group != "" {
			cells = append([]string{literal(r.Group)}, cells...)
		}
		writeRow(b, cells)
	}
	if t.omitted > 0 {
		fmt.Fprintf(b, "\n_%d smaller change(s) not shown._\n", t.omitted)
	}
	if t.footer != "" {
		fmt.Fprintf(b, "\n%s\n", t.footer)
	}
	b.WriteString("\n")
}

// side renders one measurement, distinguishing a quantity of zero from a
// measurement that was never taken because the item is absent on that side.
func (t table) side(v float64, ok bool) string {
	if !ok {
		return "—"
	}
	return t.format(v)
}

func writeRow(b *strings.Builder, cells []string) {
	b.WriteString("|")
	for _, c := range cells {
		b.WriteString(" ")
		b.WriteString(c)
		b.WriteString(" |")
	}
	b.WriteString("\n")
}

// literal returns s as inline code that GitHub shows as s and reads nothing
// into. Every ASCII character other than a letter, digit or space is written
// as a character reference, so no Markdown, table cell boundary, HTML tag,
// autolink, @mention or #reference can be spelled in it; control characters
// become U+FFFD. Inline code is also what GitHub looks for neither mentions
// nor references in.
//
// A code span cannot do this: a table cell ends at a pipe even inside one,
// and a backslash escaping the pipe can itself be escaped.
func literal(s string) string {
	var b strings.Builder
	b.Grow(len(s) + len("<code></code>"))
	b.WriteString("<code>")
	for _, r := range s {
		switch {
		case r < ' ' || r == 0x7f:
			b.WriteRune('�')
		case r < 0x80 && r != ' ' && !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'):
			b.WriteString("&#")
			b.WriteString(strconv.Itoa(int(r)))
			b.WriteByte(';')
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString("</code>")
	return b.String()
}

// trimPkg drops the module prefix from a package path so the column shows the
// part that varies.
func trimPkg(pkg, module string) string {
	if pkg == "" {
		return "—"
	}
	if module == "" {
		return pkg
	}
	if pkg == module {
		return "."
	}
	return strings.TrimPrefix(pkg, module+"/")
}

// humanBytes renders a byte count at a readable scale. Size tables mix
// single-byte deltas with kilobyte ones and a raw column of digits is hard to
// scan; the exact number stays in the base and head columns.
func humanBytes(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var s string
	switch {
	case v >= 1<<20:
		s = fmt.Sprintf("%.2f MiB", v/(1<<20))
	case v >= 1<<10:
		s = fmt.Sprintf("%.2f KiB", v/(1<<10))
	default:
		s = fmt.Sprintf("%s B", trimFloat(v))
	}
	s = strings.Replace(s, ".00 ", " ", 1)
	if neg {
		return "-" + s
	}
	return s
}

// Row is one line of a comparison table: a named quantity measured on the base
// revision and on the head revision.
//
// Both halves of memci reduce to this. A benchmark's B/op is a named quantity;
// so is the number of bytes a Go package contributes to a binary. Sharing the
// row means there is one place that decides what counts as a change, one
// ordering, and one renderer, rather than one of each per metric.
type Row struct {
	Group string  // Benchmark package, or binary name for sizes.
	Name  string  // Benchmark name, or entry name for sizes.
	Unit  string  // "B/op", "allocs/op" or "bytes".
	Base  float64 // Quantity on the base revision. Zero means absent.
	Head  float64 // Quantity on the head revision. Zero means absent.
	Flags string  // memci's words on how the quantity was measured, e.g. "-mem". Usually empty.

	// baseOK and headOK distinguish "measured as zero" from "not measured at
	// all", so a benchmark that only exists on one side reads as added or
	// removed rather than as a change to or from zero.
	baseOK, headOK bool
}

func (r Row) Delta() float64 { return r.Head - r.Base }

// Added reports whether the row exists only on the head revision, and Removed
// only on the base revision.
func (r Row) Added() bool   { return !r.baseOK && r.headOK }
func (r Row) Removed() bool { return r.baseOK && !r.headOK }

// tolerance describes how large a change must be before it is worth a row in
// the report. Both bounds must be exceeded, so a small absolute change on a
// large quantity and a large relative change on a tiny one are both suppressed.
//
// The zero tolerance reports every non-zero change, which is what the exactly
// reproducible metrics (allocs/op, binary bytes) want.
type tolerance struct {
	abs float64 // Minimum absolute delta.
	pct float64 // Minimum delta as a percentage of the base.
}

// significant reports whether a row's change is large enough to show.
// Appearances and disappearances always are: they are structural, not noise.
func (t tolerance) significant(r Row) bool {
	if r.Added() || r.Removed() {
		return r.Base != 0 || r.Head != 0
	}
	d := math.Abs(r.Delta())
	if d == 0 {
		return false
	}
	if d < t.abs {
		return false
	}
	if t.pct > 0 && r.Base != 0 && 100*d/math.Abs(r.Base) < t.pct {
		return false
	}
	return true
}

// keep filters rows down to the significant changes. This is the whole of the
// "only show what moved" requirement; every table in the report goes through it.
func keep(rows []Row, t tolerance) []Row {
	out := rows[:0:0]
	for _, r := range rows {
		if t.significant(r) {
			out = append(out, r)
		}
	}
	return out
}

// sortRows orders by magnitude of change, largest first, so the rows that
// explain a regression come first. Ties break by name to keep the report
// stable across runs.
func sortRows(rows []Row) {
	sort.SliceStable(rows, func(i, j int) bool {
		di, dj := math.Abs(rows[i].Delta()), math.Abs(rows[j].Delta())
		if di != dj {
			return di > dj
		}
		if rows[i].Group != rows[j].Group {
			return rows[i].Group < rows[j].Group
		}
		return rows[i].Name < rows[j].Name
	})
}

// key identifies the same measurement across the two revisions.
type key struct{ group, name string }

// signedBy renders a delta through the column's own formatter, with an explicit
// sign so growth and shrinkage are distinguishable at a glance. Formatters
// already carry the minus sign for negatives.
func signedBy(v float64, format func(float64) string) string {
	s := format(v)
	if v > 0 {
		return "+" + s
	}
	return s
}

// trim keeps the n rows with the largest changes and reports how many were
// dropped. Rows must already be sorted by magnitude. A PR comment is capped at
// 65536 characters, and a table nobody will read to the end is not more
// informative for being complete.
func trim(rows []Row, n int) ([]Row, int) {
	if n <= 0 || len(rows) <= n {
		return rows, 0
	}
	return rows[:n], len(rows) - n
}

// percent renders the relative change. An item that appeared or vanished has no
// meaningful percentage.
func percent(r Row) string {
	switch {
	case r.Added():
		return "new"
	case r.Removed():
		return "gone"
	case r.Base == 0:
		return ""
	}
	return fmt.Sprintf("%+.1f%%", 100*r.Delta()/r.Base)
}

// trimFloat formats a value without a trailing ".0"; most of these quantities
// are whole numbers that happen to be carried as floats.
func trimFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

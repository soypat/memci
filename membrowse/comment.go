package membrowse

import (
	_ "embed"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"text/template"
)

// This file renders the pull request comment the membrowse tool posts, from a
// [Summary], so a project gets the same comment whichever posts it. It ports
// the tool's membrowse/utils/github_comment.py and summary_formatter.py:
// [NewCommentContext] builds what build_summary_template_context does, and
// [RenderComment] renders it with a port of templates/default_comment.j2 and
// wraps it as _wrap_comment_body does.
//
// The template data keeps the tool's names, Go-cased: the tool's
// target.has_changes is .HasChanges, region.delta_pct_str is .DeltaPctStr,
// file_changes is .FileChanges, and so on. A region or section also has the
// fields the portal sent for it ([Change]: .Name, .UsedSize, .Old ...), as the
// tool spreads them into its dicts. A custom template is a Go text/template
// over the same data; Jinja2 templates written for the tool do not parse.

// CommentMarker is the first line of the comment, by which an earlier one is
// found and updated in place. It is the membrowse tool's, so either updates
// the comment the other posted.
const CommentMarker = "<!-- membrowse-pr-comment -->"

const (
	// AbsoluteLimit and IncreaseThreshold are the names the portal gives the
	// alerts of a target's limits. An increase threshold's usage is the
	// region's growth, not its total use.
	AbsoluteLimit     = "Absolute limit"
	IncreaseThreshold = "Increase threshold"

	membrowseURL = "https://membrowse.com"
	logo         = `<img src="` + membrowseURL + `/membrowse-logo.svg" height="24" align="top">`
)

//go:embed comment.tmpl
var defaultCommentTemplate string

// CommentContext is the data a comment template renders.
type CommentContext struct {
	Targets   []CommentTarget
	HasAlerts bool // Any target has an exceeded budget.
	// FileChanges is one row per source file changed in any target.
	FileChanges            []FileChangeRow
	TargetsWithFileChanges int
	DashboardURL           string // The project's dashboard at the commit.
}

// CommentTarget is one target of a [CommentContext].
type CommentTarget struct {
	Name          string
	ComparisonURL string // The target's dashboard; empty when the portal gave none.
	Regions       []CommentRegion
	Sections      []CommentSection
	// SectionsByRegion holds Sections by the name of their region.
	SectionsByRegion map[string][]CommentSection
	Symbols          CommentSymbols // Always empty: a summary leaves symbols out.
	Files            []FileEntry
	Alerts           []CommentAlert
	HasChanges       bool // Some region's usage changed.
	HasAlerts        bool
	HasFileChanges   bool
}

// CommentSymbols holds a target's symbol changes, which a summary does not
// carry. It is there so a template written for upload replies still runs.
type CommentSymbols struct {
	Added, Removed, Modified, Moved []Change
}

// CommentRegion is a region whose usage changed.
type CommentRegion struct {
	Change
	Delta          int64   // UsedSize less the old used size.
	DeltaStr       string  // Delta signed, with thousands separators: "+1,024".
	DeltaPctStr    string  // Delta as a percentage of the old used size: "+0.2%".
	UtilizationPct float64 // UsedSize as a percentage of LimitSize, or 0 without one.
}

// CommentSection is a section whose size changed.
type CommentSection struct {
	Change
	Delta    int64
	DeltaStr string
}

// CommentAlert is one region over one budget.
type CommentAlert struct {
	BudgetName string
	Region     string
	Usage      int64 // The region's growth when IsGrowth, its use otherwise.
	Limit      int64
	Exceeded   int64
	IsGrowth   bool // The budget is an [IncreaseThreshold].
}

// FileEntry is one source file's change in one region of a target.
type FileEntry struct {
	Name     string
	Region   string
	Kind     string // "flash", "ram" or "other", from the region.
	Size     int64
	OldSize  int64
	Delta    int64
	DeltaStr string
}

// FileChangeRow is one source file's changes across targets, per kind of
// memory.
type FileChangeRow struct {
	Name              string
	Flash, RAM, Other FileSpan
	Builds            int // Targets the file changed in at all.
}

// FileSpan is the spread of a file's change over the targets it changed in.
// With no Builds, the file did not change in this kind of memory.
type FileSpan struct {
	Min, Max           int64
	MinStr, MaxStr     string
	MinBuild, MaxBuild string
	Builds             int
}

// NewCommentContext builds the data of a comment from a summary.
func NewCommentContext(s *Summary) *CommentContext {
	ctx := &CommentContext{DashboardURL: s.DashboardURL, FileChanges: []FileChangeRow{}}
	for i := range s.Targets {
		ts := &s.Targets[i]
		ch := &ts.ChangesSummary.Changes
		t := CommentTarget{
			Name:          orUnknown(ts.TargetName),
			ComparisonURL: ts.DashboardURL,
			Regions:       commentRegions(&ch.Regions),
			Symbols:       CommentSymbols{Added: []Change{}, Removed: []Change{}, Modified: []Change{}, Moved: []Change{}},
			Files:         fileEntries(&ch.Files, ts.ChangesSummary.MemoryLayout),
			Alerts:        commentAlerts(ts.Alerts),
		}
		t.Sections, t.SectionsByRegion = commentSections(&ch.Sections)
		t.HasChanges, t.HasAlerts, t.HasFileChanges = len(t.Regions) > 0, len(t.Alerts) > 0, len(t.Files) > 0
		if t.HasAlerts {
			ctx.HasAlerts = true
		}
		if t.HasFileChanges {
			ctx.TargetsWithFileChanges++
		}
		ctx.Targets = append(ctx.Targets, t)
	}
	if ctx.Targets == nil {
		ctx.Targets = []CommentTarget{}
	}
	ctx.FileChanges = summarizeFiles(ctx.Targets)
	return ctx
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

// commentRegions keeps the modified regions whose usage changed.
func commentRegions(c *ChangeSet) []CommentRegion {
	regions := []CommentRegion{}
	for _, r := range c.Modified {
		if r.Old == nil || r.Old.UsedSize == nil || *r.Old.UsedSize == r.UsedSize {
			continue
		}
		old := *r.Old.UsedSize
		delta := r.UsedSize - old
		var pct float64
		if old > 0 {
			pct = float64(delta) / float64(old) * 100
		}
		pctStr := strconv.FormatFloat(pct, 'f', 1, 64) + "%"
		if delta >= 0 {
			pctStr = "+" + pctStr
		}
		var util float64
		if r.LimitSize > 0 {
			util = float64(r.UsedSize) / float64(r.LimitSize) * 100
		}
		regions = append(regions, CommentRegion{Change: r, Delta: delta,
			DeltaStr: Signed(delta), DeltaPctStr: pctStr, UtilizationPct: util})
	}
	return regions
}

// commentSections keeps the modified sections whose size changed, also
// grouped by region.
func commentSections(c *ChangeSet) ([]CommentSection, map[string][]CommentSection) {
	sections := []CommentSection{}
	byRegion := map[string][]CommentSection{}
	for _, s := range c.Modified {
		if s.Old == nil || s.Old.Size == nil || *s.Old.Size == s.Size {
			continue
		}
		delta := s.Size - *s.Old.Size
		cs := CommentSection{Change: s, Delta: delta, DeltaStr: Signed(delta)}
		sections = append(sections, cs)
		region := orUnknown(s.Region)
		byRegion[region] = append(byRegion[region], cs)
	}
	return sections, byRegion
}

// commentAlerts lists each region over each budget, budget by budget.
func commentAlerts(a *Alerts) []CommentAlert {
	alerts := []CommentAlert{}
	if a == nil {
		return alerts
	}
	for _, b := range a.Budgets {
		name := orUnknown(b.Name)
		for _, region := range b.ExceededRegions {
			alerts = append(alerts, CommentAlert{
				BudgetName: name,
				Region:     region,
				Usage:      b.CurrentUsage[region],
				Limit:      b.Limits[region],
				Exceeded:   b.ExceededBy[region],
				IsGrowth:   name == IncreaseThreshold,
			})
		}
	}
	return alerts
}

// fileEntries lists every per-file change of a target.
func fileEntries(c *ChangeSet, layout map[string]LayoutRegion) []FileEntry {
	files := []FileEntry{}
	entry := func(ch Change, oldSize, size int64) {
		region := orUnknown(ch.Region)
		files = append(files, FileEntry{
			Name: orUnknown(ch.Name), Region: region, Kind: RegionKind(region, layout[region].Type),
			Size: size, OldSize: oldSize, Delta: size - oldSize, DeltaStr: Signed(size - oldSize),
		})
	}
	for _, ch := range c.Added {
		entry(ch, 0, ch.Size)
	}
	for _, ch := range c.Removed {
		entry(ch, ch.Size, 0)
	}
	for _, ch := range c.Modified {
		var old int64
		if ch.Old != nil && ch.Old.Size != nil {
			old = *ch.Old.Size
		}
		entry(ch, old, ch.Size)
	}
	return files
}

var (
	flashHints = []string{"flash", "rom", "code", "text", "program"}
	ramHints   = []string{"ram", "tcm", "ddr", "data"}
)

func kindFromName(name string) string {
	lower := strings.ToLower(name)
	for _, h := range flashHints {
		if strings.Contains(lower, h) {
			return "flash"
		}
	}
	for _, h := range ramHints {
		if strings.Contains(lower, h) {
			return "ram"
		}
	}
	return "other"
}

// RegionKind returns "flash" or "ram" for a region, or "other" when neither
// its type nor its name tells. A type made of linker attributes ("rx", "xrw")
// is RAM when writable; another type, like an inferred region's "FLASH", and
// then the name, are matched against common words.
func RegionKind(name, regionType string) string {
	if regionType != "" && strings.ToUpper(regionType) != "UNKNOWN" {
		lower := strings.ToLower(regionType)
		if strings.Trim(lower, "rwxail!") == "" {
			if strings.Contains(lower, "w") {
				return "ram"
			}
			return "flash"
		}
		if kind := kindFromName(regionType); kind != "other" {
			return kind
		}
	}
	return kindFromName(name)
}

var fileKinds = [...]string{"flash", "ram", "other"}

// summarizeFiles makes one row per changed file across targets, sorted by
// the file's largest change, then name.
func summarizeFiles(targets []CommentTarget) []FileChangeRow {
	type perTarget struct {
		order  []string
		deltas map[string]int64
	}
	var names []string
	perFile := map[string]*[len(fileKinds)]perTarget{}
	for _, t := range targets {
		for _, e := range t.Files {
			kinds, ok := perFile[e.Name]
			if !ok {
				kinds = new([len(fileKinds)]perTarget)
				perFile[e.Name] = kinds
				names = append(names, e.Name)
			}
			k := &kinds[kindIndex(e.Kind)]
			if k.deltas == nil {
				k.deltas = map[string]int64{}
			}
			if _, ok := k.deltas[t.Name]; !ok {
				k.order = append(k.order, t.Name)
			}
			k.deltas[t.Name] += e.Delta
		}
	}
	rows := []FileChangeRow{}
	for _, name := range names {
		row := FileChangeRow{Name: name}
		changedIn := map[string]bool{}
		spans := [...]*FileSpan{&row.Flash, &row.RAM, &row.Other}
		for i, k := range perFile[name] {
			var builds []string
			for _, target := range k.order {
				if k.deltas[target] != 0 {
					builds = append(builds, target)
					changedIn[target] = true
				}
			}
			*spans[i] = fileSpan(builds, k.deltas)
		}
		row.Builds = len(changedIn)
		if row.Builds > 0 {
			rows = append(rows, row)
		}
	}
	largest := func(r *FileChangeRow) int64 {
		var m int64
		for _, s := range [...]FileSpan{r.Flash, r.RAM, r.Other} {
			m = max(m, abs(s.Min), abs(s.Max))
		}
		return m
	}
	sort.SliceStable(rows, func(i, j int) bool {
		li, lj := largest(&rows[i]), largest(&rows[j])
		if li != lj {
			return li > lj
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

func kindIndex(kind string) int {
	for i, k := range fileKinds {
		if k == kind {
			return i
		}
	}
	return len(fileKinds) - 1
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// fileSpan is the spread of deltas over builds, ties broken by target name.
func fileSpan(builds []string, deltas map[string]int64) FileSpan {
	if len(builds) == 0 {
		return FileSpan{MinStr: "0", MaxStr: "0"}
	}
	lo, hi := builds[0], builds[0]
	for _, b := range builds[1:] {
		d := deltas[b]
		if d < deltas[lo] || d == deltas[lo] && b < lo {
			lo = b
		}
		if d > deltas[hi] || d == deltas[hi] && b > hi {
			hi = b
		}
	}
	return FileSpan{
		Min: deltas[lo], Max: deltas[hi],
		MinStr: Signed(deltas[lo]), MaxStr: Signed(deltas[hi]),
		MinBuild: lo, MaxBuild: hi, Builds: len(builds),
	}
}

// Commas writes v with thousands separators, as Python's "{:,}" does.
func Commas(v int64) string {
	s := strconv.FormatInt(v, 10)
	neg := s[0] == '-'
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Signed writes v with thousands separators and a sign: "+1,024", "-12", "+0".
func Signed(v int64) string {
	if v >= 0 {
		return "+" + Commas(v)
	}
	return Commas(v)
}

// CommentFuncs are the functions comment templates may call, standing in for
// the Jinja2 filters the tool's templates use.
var CommentFuncs = template.FuncMap{
	// commas is "{:,}".format(v).
	"commas": Commas,
	// signed is the tool's delta_str: commas with a sign.
	"signed": Signed,
	// round is Jinja2's "v | round | int": to the nearest integer, ties to
	// even.
	"round": func(v float64) int64 { return int64(math.RoundToEven(v)) },
}

// ParseCommentTemplate parses a comment template, as text, with
// [CommentFuncs].
func ParseCommentTemplate(name, text string) (*template.Template, error) {
	return template.New(name).Funcs(CommentFuncs).Option("missingkey=zero").Parse(text)
}

// DefaultCommentTemplate returns the template the membrowse tool comments
// with.
func DefaultCommentTemplate() *template.Template {
	return template.Must(ParseCommentTemplate("default_comment", defaultCommentTemplate))
}

// RenderComment writes the comment: the marker and heading, the template's
// rendering of ctx, and with footer the tool's footer.
func RenderComment(w io.Writer, tmpl *template.Template, ctx *CommentContext, footer bool) error {
	var body strings.Builder
	if err := tmpl.Execute(&body, ctx); err != nil {
		return err
	}
	title := "MemBrowse Memory Report"
	if ctx.DashboardURL != "" {
		title += " &middot; [Explore what changed →](" + ctx.DashboardURL + ")"
	}
	text := CommentMarker + "\n## " + logo + " " + title + "\n\n" + strings.TrimRightFunc(body.String(), isPySpace) + "\n"
	if footer {
		text += "\n---\n<sub>Catch memory regressions in CI with [MemBrowse](" + membrowseURL + "). Free for open source.</sub>\n"
	}
	_, err := io.WriteString(w, text)
	return err
}

// isPySpace reports whether Python's str.rstrip strips r.
func isPySpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0,
		0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return 0x2000 <= r && r <= 0x200a
}

// ChangeThreshold is the smallest region change worth a new comment: Value
// bytes, or with Percent, Value percent of the region's old usage.
type ChangeThreshold struct {
	Value   float64
	Percent bool
}

func (t ChangeThreshold) String() string {
	v := strconv.FormatFloat(t.Value, 'g', -1, 64)
	if t.Percent {
		return v + "%"
	}
	return v + " bytes"
}

var thresholdUnits = map[string]float64{"": 1, "b": 1, "k": 1024, "kb": 1024, "kib": 1024,
	"m": 1 << 20, "mb": 1 << 20, "mib": 1 << 20}

// ParseChangeThreshold reads a minimum change as the membrowse tool's
// --min-change does: bytes ("512", "512B", "2KB", "1.5MB"; KB and MB are
// 1024-based) or a percentage of a region's old usage ("0.5%").
func ParseChangeThreshold(text string) (ChangeThreshold, error) {
	bad := fmt.Errorf("invalid minimum change %q: expected bytes (e.g. 512, 2KB, 1MB) or a percentage (e.g. 0.5%%)", text)
	s := strings.TrimSpace(text)
	i := 0
	for i < len(s) && '0' <= s[i] && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return ChangeThreshold{}, bad
	}
	if i < len(s) && s[i] == '.' {
		j := i + 1
		for j < len(s) && '0' <= s[j] && s[j] <= '9' {
			j++
		}
		if j == i+1 {
			return ChangeThreshold{}, bad
		}
		i = j
	}
	v, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return ChangeThreshold{}, bad
	}
	unit := strings.ToLower(strings.TrimLeft(s[i:], " \t\n\r\v\f"))
	if unit == "%" {
		return ChangeThreshold{Value: v, Percent: true}, nil
	}
	mult, ok := thresholdUnits[unit]
	if !ok {
		return ChangeThreshold{}, bad
	}
	return ChangeThreshold{Value: v * mult}, nil
}

// reaches reports whether region r changed by at least t.
func (t ChangeThreshold) reaches(r *CommentRegion) bool {
	delta := float64(abs(r.Delta))
	if !t.Percent {
		return delta >= t.Value
	}
	var old int64
	if r.Old != nil && r.Old.UsedSize != nil {
		old = *r.Old.UsedSize
	}
	if old <= 0 {
		return delta > 0 // Growing from nothing is an infinite relative change.
	}
	pct := delta / float64(old) * 100
	// Inclusive even when rounding lands just below: 55/10000*100 is
	// 0.5499999999999999, which must still reach 0.55%.
	return pct >= t.Value || math.Abs(pct-t.Value) <= 1e-9*max(math.Abs(pct), math.Abs(t.Value))
}

// ShouldCreate reports whether ctx is worth a new comment under threshold t:
// some target has an alert, or changed a region by at least t. Without a
// threshold every summary is. An existing comment is updated either way.
func (ctx *CommentContext) ShouldCreate(t *ChangeThreshold) bool {
	if t == nil {
		return true
	}
	for i := range ctx.Targets {
		tg := &ctx.Targets[i]
		if tg.HasAlerts {
			return true
		}
		for j := range tg.Regions {
			if t.reaches(&tg.Regions[j]) {
				return true
			}
		}
	}
	return false
}

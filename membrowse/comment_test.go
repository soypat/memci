package membrowse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The testdata/membrowse-comment files were made with the membrowse tool
// (membrowse-action at 9bb032c): each comment*.md is what its
// post_summary_comment posts for the summary*.json of the same suffix, with
// and without the footer, and each context*.json is the template context its
// build_summary_template_context builds.
const commentData = "../testdata/membrowse-comment"

func loadSummary(t *testing.T, name string) *Summary {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(commentData, name))
	if err != nil {
		t.Fatal(err)
	}
	var r Response[Summary]
	if err := DecodeResponse(b, &r); err != nil {
		t.Fatal(err)
	}
	return &r.Data
}

func TestRenderCommentMatchesTool(t *testing.T) {
	for _, suffix := range []string{"", "-empty", "-unchanged", "-noalerts"} {
		s := loadSummary(t, "summary"+suffix+".json")
		for _, footer := range []bool{true, false} {
			name := "comment" + suffix + ".md"
			if !footer {
				name = "comment" + suffix + "-nofooter.md"
			}
			want, err := os.ReadFile(filepath.Join(commentData, name))
			if err != nil {
				t.Fatal(err)
			}
			var got strings.Builder
			if err := RenderComment(&got, DefaultCommentTemplate(), NewCommentContext(s), footer); err != nil {
				t.Fatal(err)
			}
			if got.String() != string(want) {
				t.Errorf("%s differs from the tool's:\n--- got\n%s\n--- want\n%s", name, got.String(), want)
			}
		}
	}
}

// TestCommentContextMatchesTool compares the context with the tool's on the
// fields a template reads.
func TestCommentContextMatchesTool(t *testing.T) {
	for _, suffix := range []string{"", "-noalerts"} {
		b, err := os.ReadFile(filepath.Join(commentData, "context"+suffix+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var want map[string]any
		if err := json.Unmarshal(b, &want); err != nil {
			t.Fatal(err)
		}
		got := toolShape(t, NewCommentContext(loadSummary(t, "summary"+suffix+".json")))
		project(want, got)
		if !reflect.DeepEqual(got, want) {
			g, _ := json.MarshalIndent(got, "", " ")
			w, _ := json.MarshalIndent(want, "", " ")
			t.Errorf("context%s differs from the tool's:\n--- got\n%s\n--- want\n%s", suffix, g, w)
		}
	}
}

// toolShape writes ctx with the tool's key names, through JSON so numbers
// compare as the tool's do.
func toolShape(t *testing.T, ctx *CommentContext) map[string]any {
	t.Helper()
	span := func(s FileSpan) map[string]any {
		m := map[string]any{"min": s.Min, "max": s.Max, "min_str": s.MinStr, "max_str": s.MaxStr,
			"min_build": nil, "max_build": nil, "builds": s.Builds}
		if s.Builds > 0 {
			m["min_build"], m["max_build"] = s.MinBuild, s.MaxBuild
		}
		return m
	}
	section := func(s CommentSection) map[string]any {
		return map[string]any{"name": s.Name, "region": s.Region, "size": s.Size, "delta": s.Delta, "delta_str": s.DeltaStr}
	}
	var targets []any
	for _, tg := range ctx.Targets {
		var regions, sections, files, alerts []any
		for _, r := range tg.Regions {
			regions = append(regions, map[string]any{"name": r.Name, "used_size": r.UsedSize, "limit_size": r.LimitSize,
				"delta": r.Delta, "delta_str": r.DeltaStr, "delta_pct_str": r.DeltaPctStr, "utilization_pct": r.UtilizationPct})
		}
		for _, s := range tg.Sections {
			sections = append(sections, section(s))
		}
		byRegion := map[string]any{}
		for k, v := range tg.SectionsByRegion {
			var l []any
			for _, s := range v {
				l = append(l, section(s))
			}
			byRegion[k] = l
		}
		for _, f := range tg.Files {
			files = append(files, map[string]any{"name": f.Name, "region": f.Region, "kind": f.Kind, "size": f.Size,
				"old_size": f.OldSize, "delta": f.Delta, "delta_str": f.DeltaStr})
		}
		for _, a := range tg.Alerts {
			alerts = append(alerts, map[string]any{"budget_name": a.BudgetName, "region": a.Region, "usage": a.Usage,
				"limit": a.Limit, "exceeded": a.Exceeded, "is_growth": a.IsGrowth})
		}
		targets = append(targets, map[string]any{
			"name": tg.Name, "comparison_url": nilIfEmpty(tg.ComparisonURL),
			"regions": orEmpty(regions), "sections": orEmpty(sections), "sections_by_region": byRegion,
			"files": orEmpty(files), "alerts": orEmpty(alerts),
			"symbols":     map[string]any{"added": []any{}, "removed": []any{}, "modified": []any{}, "moved": []any{}},
			"has_changes": tg.HasChanges, "has_alerts": tg.HasAlerts, "has_file_changes": tg.HasFileChanges,
		})
	}
	var rows []any
	for _, r := range ctx.FileChanges {
		rows = append(rows, map[string]any{"name": r.Name, "builds": r.Builds,
			"flash": span(r.Flash), "ram": span(r.RAM), "other": span(r.Other)})
	}
	m := map[string]any{"targets": orEmpty(targets), "has_alerts": ctx.HasAlerts, "file_changes": orEmpty(rows),
		"targets_with_file_changes": ctx.TargetsWithFileChanges, "dashboard_url": nilIfEmpty(ctx.DashboardURL)}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func orEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}

// project drops from want the keys got lacks: the portal's fields the tool
// spreads into its regions and sections, which a Go template reads off
// [Change] instead.
func project(want, got any) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return
		}
		for k, v := range w {
			gv, ok := g[k]
			if !ok {
				delete(w, k)
				continue
			}
			project(v, gv)
		}
	case []any:
		g, ok := got.([]any)
		if !ok {
			return
		}
		for i := range min(len(w), len(g)) {
			project(w[i], g[i])
		}
	}
}

func TestParseChangeThreshold(t *testing.T) {
	for in, want := range map[string]ChangeThreshold{
		"512": {Value: 512}, "512B": {Value: 512}, "2KB": {Value: 2048}, " 1.5 mb ": {Value: 1.5 * (1 << 20)},
		"3kib": {Value: 3072}, "0.5%": {Value: 0.5, Percent: true}, "0": {Value: 0},
	} {
		got, err := ParseChangeThreshold(in)
		if err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "-1", "1GB", "1.", ".5", "abc", "1 %%", "5x"} {
		if _, err := ParseChangeThreshold(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestShouldCreate(t *testing.T) {
	old := func(v int64) *ChangeOld { return &ChangeOld{UsedSize: &v} }
	ctx := func(used, was int64, alerts bool) *CommentContext {
		s := &Summary{Targets: []TargetSummary{{TargetName: "t"}}}
		s.Targets[0].ChangesSummary.Changes.Regions.Modified = []Change{{Name: "FLASH", UsedSize: used, Old: old(was)}}
		if alerts {
			s.Targets[0].Alerts = &Alerts{Budgets: []Budget{{Name: "b", ExceededRegions: []string{"FLASH"}}}}
		}
		return NewCommentContext(s)
	}
	th := func(s string) *ChangeThreshold {
		v, err := ParseChangeThreshold(s)
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	for _, c := range []struct {
		ctx  *CommentContext
		t    *ChangeThreshold
		want bool
	}{
		{ctx(1000, 1000, false), nil, true},
		{ctx(1000, 1000, false), th("1"), false},
		{ctx(1000, 1000, true), th("1MB"), true},
		{ctx(1001, 1000, false), th("1"), true},
		{ctx(900, 1000, false), th("100"), true},
		{ctx(901, 1000, false), th("100"), false},
		{ctx(10055, 10000, false), th("0.55%"), true},
		{ctx(10054, 10000, false), th("0.55%"), false},
		{ctx(4, 0, false), th("50%"), true},
	} {
		if got := c.ctx.ShouldCreate(c.t); got != c.want {
			t.Errorf("%+v under %v: %v, want %v", c.ctx.Targets[0].Regions, c.t, got, c.want)
		}
	}
}

func TestCommas(t *testing.T) {
	for v, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", -1234: "-1,234",
		1048576: "1,048,576", -100000: "-100,000"} {
		if got := Commas(v); got != want {
			t.Errorf("%d: %q, want %q", v, got, want)
		}
	}
}

func TestCustomCommentTemplate(t *testing.T) {
	tmpl, err := ParseCommentTemplate("custom", `{{range .Targets}}{{.Name}}{{range .Regions}} {{.Name}} {{signed .Delta}}{{end}};{{end}}`)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	if err := RenderComment(&got, tmpl, NewCommentContext(loadSummary(t, "summary-noalerts.json")), false); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.String(), CommentMarker+"\n") ||
		!strings.Contains(got.String(), "\nstm32 FLASH +2,048 RAM +2,048 CCMRAM +512;esp32 iram0_0_seg -1,234 dram0_0_seg +1;\n") {
		t.Errorf("custom template rendered:\n%s", got.String())
	}
}

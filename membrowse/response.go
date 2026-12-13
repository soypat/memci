package membrowse

import (
	"time"

	"github.com/soypat/memci/internal/jsonx"
)

// Replies are decoded with encoding/json, by way of jsonx.Decode, into the
// types below. Unlike the requests they hold strings and maps: a reply is read
// once per upload and summarizes a few changes, where a request carries every
// symbol of a binary.

// Response is the envelope of every portal reply.
type Response[T any] struct {
	Success   bool      `json:"success"`
	Message   string    `json:"message"`
	Error     string    `json:"error"`
	Timestamp time.Time `json:"timestamp"`
	Data      T         `json:"data"`
}

// DecodeResponse decodes a reply's body into dst. Fields the portal adds later
// are ignored.
func DecodeResponse[T any](body []byte, dst *Response[T]) error {
	return jsonx.Decode(body, dst, 0)
}

// UploadResult is the data of a reply to a [Report]. A stored report (200)
// fills the first fields; a deferred one (202) fills Status and those after
// it.
type UploadResult struct {
	ProjectID     string  `json:"project_id"`
	ComparisonURL string  `json:"comparison_url"`
	Overwritten   bool    `json:"is_overwritten"` // The commit already had a report.
	Alerts        *Alerts `json:"alerts"`         // Nil when no budget is exceeded.
	Changes       Changes `json:"changes"`        // Against the parent's report.

	Status  string `json:"status"` // "deferred" when the parent has no report yet.
	Reason  string `json:"reason"`
	BaseSHA string `json:"base_sha"`
	ClaimID string `json:"claim_id"`
}

// Deferred reports whether the portal queued the report until its parent
// commit has one, so there is nothing to compare against yet.
func (u *UploadResult) Deferred() bool { return u.Status == "deferred" }

// Alerts lists the memory budgets a report exceeds.
type Alerts struct {
	Budgets []Budget `json:"budgets"`
}

// Exceeded reports whether any budget is exceeded. The membrowse tool exits
// with an error when one is. A nil Alerts exceeds none.
func (a *Alerts) Exceeded() bool { return a != nil && len(a.Budgets) > 0 }

// Budget is an exceeded budget. Its maps are keyed by region name.
type Budget struct {
	Name            string           `json:"budget_name"`
	CurrentUsage    map[string]int64 `json:"current_usage"`
	Limits          map[string]int64 `json:"limits"`
	ExceededRegions []string         `json:"exceeded_regions"`
	ExceededBy      map[string]int64 `json:"exceeded_by"`
}

// Changes compares a report with its parent's. A summary has no Symbols.
type Changes struct {
	Regions  ChangeSet `json:"regions"`
	Sections ChangeSet `json:"sections"`
	Files    ChangeSet `json:"files"`
	Symbols  ChangeSet `json:"symbols"`
}

// ChangeSet is the changes of one kind of item. Files are never Moved.
type ChangeSet struct {
	Added    []Change `json:"added"`
	Removed  []Change `json:"removed"`
	Modified []Change `json:"modified"`
	Moved    []Change `json:"moved"`
}

// Change is one item's new values. A modified or moved item also has Old.
// A region's change carries its usage in UsedSize and LimitSize rather than
// Size.
type Change struct {
	Name      string     `json:"name"`
	Region    string     `json:"region"`
	Address   uint64     `json:"address"`
	Size      int64      `json:"size"`
	UsedSize  int64      `json:"used_size"`
	LimitSize int64      `json:"limit_size"`
	Old       *ChangeOld `json:"old"`
}

// ChangeOld holds the old values of what changed; the rest are nil.
type ChangeOld struct {
	Size     *int64  `json:"size"`
	UsedSize *int64  `json:"used_size"` // A region's.
	Address  *uint64 `json:"address"`
	Region   *string `json:"region"`
}

// MetricsResult is the data of a reply to a [MetricsRequest].
type MetricsResult struct {
	Target string   `json:"target"`
	Commit string   `json:"commit"`
	Stored []string `json:"metrics_stored"`
}

// Summary is the data of a reply to a [SummaryQuery].
type Summary struct {
	CommitSHA    string          `json:"commit_sha"`
	PRNumber     string          `json:"pr_number"` // Empty when not from a pull request.
	DashboardURL string          `json:"dashboard_url"`
	Targets      []TargetSummary `json:"targets"` // One per target with a report.
}

// TargetSummary is one target's report at the summarized commit.
type TargetSummary struct {
	TargetName     string         `json:"target_name"`
	DashboardURL   string         `json:"dashboard_url"`
	Alerts         *Alerts        `json:"alerts"`
	ChangesSummary ChangesSummary `json:"changes_summary"`
}

// ChangesSummary is a target's layout and its changes, symbols left out.
type ChangesSummary struct {
	MemoryLayout map[string]LayoutRegion `json:"memory_layout"`
	Changes      Changes                 `json:"changes"`
}

// LayoutRegion is a region as the portal stored it from a report.
type LayoutRegion struct {
	Address     uint64          `json:"address"`
	LimitSize   uint64          `json:"limit_size"`
	UsedSize    uint64          `json:"used_size"`
	FreeSize    int64           `json:"free_size"`
	Utilization float64         `json:"utilization_percent"`
	Type        string          `json:"type"`
	Sections    []LayoutSection `json:"sections"`
}

// LayoutSection is a section of a [LayoutRegion].
type LayoutSection struct {
	Name    string `json:"name"`
	Address uint64 `json:"address"`
	Size    uint64 `json:"size"`
	Type    string `json:"type"`
}

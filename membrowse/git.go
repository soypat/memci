package membrowse

import (
	"strconv"
	"time"

	"github.com/soypat/memci/internal/jsonx"
)

// Hash is a git commit hash: the SHA-1 object name.
type Hash [20]byte

// ParseHash decodes a commit hash from its 40 hexadecimal digits.
func ParseHash[S string | []byte](hex S) (Hash, error) {
	var h Hash
	if len(hex) != 2*len(h) {
		return Hash{}, ErrBadHash
	}
	for i := range h {
		hi, ok1 := unhex(hex[2*i])
		lo, ok2 := unhex(hex[2*i+1])
		if !ok1 || !ok2 {
			return Hash{}, ErrBadHash
		}
		h[i] = hi<<4 | lo
	}
	return h, nil
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c|0x20 && c|0x20 <= 'f':
		return c | 0x20 - 'a' + 10, true
	}
	return 0, false
}

// IsZero reports whether h is the zero hash, which stands for no commit.
func (h Hash) IsZero() bool { return h == Hash{} }

// AppendHex appends h's 40 lowercase hexadecimal digits.
func (h Hash) AppendHex(dst []byte) []byte {
	const digits = "0123456789abcdef"
	for _, b := range h {
		dst = append(dst, digits[b>>4], digits[b&0xf])
	}
	return dst
}

func (h Hash) String() string {
	var buf [40]byte
	return string(h.AppendHex(buf[:0]))
}

// Ancestry is a commit's first-parent history, newest first, as the portal uses
// it to find a base for comparison. It holds at most [MaxAncestry] commits, the
// most the portal accepts.
type Ancestry struct {
	h [MaxAncestry]Hash
	n uint8
}

// Reset empties the history.
func (a *Ancestry) Reset() { a.n = 0 }

// Push appends the next older commit.
func (a *Ancestry) Push(h Hash) error {
	if int(a.n) >= len(a.h) {
		return ErrAncestryFull
	}
	a.h[a.n] = h
	a.n++
	return nil
}

// Hashes returns the history, newest first.
func (a *Ancestry) Hashes() []Hash { return a.h[:a.n] }

// Git describes the commit a report or metrics belong to. Commit, Message and
// Time are required by the portal; the rest is sent when known.
type Git struct {
	Commit Hash
	// Parent is the commit's first parent, the portal's base_commit_hash. The
	// zero hash stands for a root commit.
	Parent        Hash
	Message       string
	Time          time.Time
	Branch        string
	Repository    string // "owner/repo"
	DefaultBranch string
	AuthorName    string
	AuthorEmail   string
	PRNumber      int // Zero when the commit is not from a pull request.
	PRName        string
	PRAuthor      string // The login of who opened the pull request.
	// Forced marks a commit a force push reset its branch to, so the portal
	// moves the branch there even if the branch already had it.
	Forced   bool
	Tags     []string
	Ancestry Ancestry
}

// ForkPR names the pull request from a fork that a request is for, in place of
// an API key: the portal asks GitHub whether the pull request is of that fork
// and has the request's commit. It takes such requests for public projects
// only, and lets them change nothing but that pull request's reports. The zero
// value stands for none.
type ForkPR struct {
	Number     int
	Repository string // "owner/repo" the pull request is opened against.
	Fork       string // "owner/repo" it comes from.
}

// write adds p to a request's metadata, unless it is zero.
func (p *ForkPR) write(w *jsonx.Writer, commit Hash) {
	if *p == (ForkPR{}) {
		return
	}
	var buf [40]byte
	w.Key("github_context")
	w.BeginObject()
	w.Key("pr_number")
	w.Int(int64(p.Number))
	w.Key("repository")
	w.String(p.Repository)
	w.Key("fork_repository")
	w.String(p.Fork)
	w.Key("commit_sha")
	w.Bytes(commit.AppendHex(buf[:0]))
	w.EndObject()
}

// Metadata identifies what a [Report] describes. Its strings are few and set
// once per upload, so unlike an [Analysis] it holds them as Go strings.
type Metadata struct {
	Target          string // The build target, such as a board name.
	AnalysisVersion string // Version of the tool producing the report.
	// Identical marks a build whose footprint matches its parent's exactly.
	// The report then carries no memory analysis and the portal reuses the
	// parent's.
	Identical   bool
	BuildFailed bool
	Git         Git
	ForkPR      ForkPR // Set when the request has no API key.
}

// AppendJSON appends the metadata object of an upload.
func (m *Metadata) AppendJSON(dst []byte) []byte {
	var w jsonx.Writer
	w.Reset(dst)
	m.write(&w)
	return w.B
}

func (m *Metadata) write(w *jsonx.Writer) {
	var buf [40]byte
	w.BeginObject()
	w.Key("target_name")
	w.String(m.Target)
	if m.AnalysisVersion != "" {
		w.Key("analysis_version")
		w.String(m.AnalysisVersion)
	}
	w.Key("identical")
	w.Bool(m.Identical)
	w.Key("build_failed")
	w.Bool(m.BuildFailed)
	g := &m.Git
	if g.Repository != "" {
		// As the membrowse tool sends it, beside git's own copy.
		w.Key("repository")
		w.BeginObject()
		w.Key("name")
		w.String(g.Repository)
		if g.DefaultBranch != "" {
			w.Key("default_branch")
			w.String(g.DefaultBranch)
		}
		w.EndObject()
	}
	w.Key("git")
	w.BeginObject()
	w.Key("commit_hash")
	w.Bytes(g.Commit.AppendHex(buf[:0]))
	w.Key("commit_message")
	w.String(g.Message)
	w.Key("commit_timestamp")
	w.Time(g.Time)
	w.Key("base_commit_hash")
	if g.Parent.IsZero() {
		w.Null()
	} else {
		w.Bytes(g.Parent.AppendHex(buf[:0]))
	}
	optional := func(key, v string) {
		if v != "" {
			w.Key(key)
			w.String(v)
		}
	}
	optional("branch_name", g.Branch)
	optional("repository", g.Repository)
	optional("default_branch", g.DefaultBranch)
	optional("author_name", g.AuthorName)
	optional("author_email", g.AuthorEmail)
	if g.PRNumber != 0 {
		w.Key("pr_number")
		w.Bytes(strconv.AppendInt(buf[:0], int64(g.PRNumber), 10))
		optional("pr_name", g.PRName)
		optional("pr_author_name", g.PRAuthor)
	}
	if g.Forced {
		w.Key("forced")
		w.Bool(true)
	}
	if len(g.Tags) > 0 {
		w.Key("tags")
		w.BeginArray()
		for _, t := range g.Tags {
			w.String(t)
		}
		w.EndArray()
	}
	if anc := g.Ancestry.Hashes(); len(anc) > 0 {
		w.Key("ancestry")
		w.BeginArray()
		for _, h := range anc {
			w.Bytes(h.AppendHex(buf[:0]))
		}
		w.EndArray()
	}
	w.EndObject()
	m.ForkPR.write(w, g.Commit)
	w.EndObject()
}

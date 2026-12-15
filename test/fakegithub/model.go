package fakegithub

import (
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The in-memory model of GitHub. Everything is guarded by Server.mu.

// org is an organization. installationID is the app's installation on it,
// 0 when the app isn't installed.
type org struct {
	id             string
	databaseID     int64
	login          string
	name           string
	installationID int64
	issueTypes     []*issueType
	repos          map[string]*repo // by lowercased name
	// renamed maps a repository's old lowercased names to it, as GitHub
	// follows renames.
	renamed  map[string]*repo
	projects map[int32]*project
}

type issueType struct {
	id, name, description, color string
}

type repo struct {
	id         string
	databaseID int64
	org        *org
	name       string
	// visibility is PUBLIC, PRIVATE or INTERNAL.
	visibility string
	archived   bool
	createdAt  time.Time
	updatedAt  time.Time
	labels     []*label
	// issueTypes are the repository's own; nil uses the org's.
	issueTypes  []*issueType
	issues      map[int32]*issue
	pulls       map[int32]*pullRequest
	discussions map[int32]*discussion
	// moved are issues transferred away, by their old number: GitHub
	// answers for them from their new repository.
	moved         map[int32]*issue
	milestones    map[int32]*milestone
	categories    []*discussionCategory
	lastNumber    int32
	lastMilestone int32
	// files are the default branch's files, by path.
	files map[string]*repoFile
}

// repoFile is a file on a repository's default branch, as of the last
// commit to it.
type repoFile struct {
	repo *repo
	path string
	text string
	// oid is the blob's object ID, and commit the last commit's.
	oid, commit string
	committedAt time.Time
}

// gitRef is a repository's default branch.
type gitRef struct{ repo *repo }

// gitCommit is the commit a default branch points at. The fake keeps no
// history: a commit's history for a path is the file's last commit.
type gitCommit struct {
	repo        *repo
	oid         string
	committedAt time.Time
}

// defaultBranch is the name of every repository's default branch.
const defaultBranch = "main"

// head is the default branch's latest commit: the last commit to any file,
// or the repository's creation.
func (r *repo) head() *gitCommit {
	c := &gitCommit{repo: r, oid: fmt.Sprintf("%040x", r.databaseID), committedAt: r.createdAt}
	for _, f := range r.files {
		if f.committedAt.After(c.committedAt) || f.committedAt.Equal(c.committedAt) && f.commit > c.oid {
			c.oid, c.committedAt = f.commit, f.committedAt
		}
	}
	return c
}

func (r *repo) fullName() string { return r.org.login + "/" + r.name }

func (r *repo) public() bool { return r.visibility == "PUBLIC" }

func (r *repo) types() []*issueType {
	if r.issueTypes != nil {
		return r.issueTypes
	}
	return r.org.issueTypes
}

func (r *repo) label(name string) *label {
	for _, l := range r.labels {
		if strings.EqualFold(l.name, name) {
			return l
		}
	}
	return nil
}

func (r *repo) category(slugOrName string) *discussionCategory {
	for _, c := range r.categories {
		if strings.EqualFold(c.slug, slugOrName) || strings.EqualFold(c.name, slugOrName) {
			return c
		}
	}
	return nil
}

type label struct {
	id, name, color, description string
}

type reaction struct {
	// login is "" for a deleted account, which GitHub returns no user for.
	login   string
	content string
	at      time.Time
}

type issue struct {
	id          string
	databaseID  int64
	repo        *repo
	number      int32
	title, body string
	// state is OPEN or CLOSED; stateReason COMPLETED, NOT_PLANNED,
	// DUPLICATE, REOPENED or "".
	state, stateReason string
	labels             []string
	typ                *issueType
	author             string
	authorBot          bool
	createdAt          time.Time
	updatedAt          time.Time
	closedAt           *time.Time
	reactions          []reaction
	subIssues          []*issue
	parent             *issue
	closedBy           []*pullRequest
	milestone          *milestone
	comments           int
	// searchHidden keeps the issue out of search, as GitHub's lagging
	// index can.
	searchHidden bool
}

func (i *issue) url(base string) string {
	return fmt.Sprintf("%s/%s/issues/%d", base, i.repo.fullName(), i.number)
}

func (i *issue) hasLabel(name string) bool {
	return slices.ContainsFunc(i.labels, func(l string) bool { return strings.EqualFold(l, name) })
}

type pullRequest struct {
	id         string
	databaseID int64
	repo       *repo
	number     int32
	title      string
	// state is OPEN, CLOSED or MERGED.
	state     string
	author    string
	createdAt time.Time
	updatedAt time.Time
}

type project struct {
	id        string
	owner     *org
	number    int32
	title     string
	closed    bool
	fields    []*projectField
	items     []*projectItem
	createdAt time.Time
	updatedAt time.Time
}

func (p *project) field(name string) *projectField {
	for _, f := range p.fields {
		if strings.EqualFold(f.name, name) {
			return f
		}
	}
	return nil
}

func (p *project) fieldByID(id string) *projectField {
	for _, f := range p.fields {
		if f.id == id {
			return f
		}
	}
	return nil
}

func (p *project) itemFor(is *issue) *projectItem {
	for _, it := range p.items {
		if it.content == is {
			return it
		}
	}
	return nil
}

type projectField struct {
	id   string
	name string
	// dataType is TITLE, SINGLE_SELECT, NUMBER, TEXT or DATE.
	dataType string
	options  []*fieldOption
}

func (f *projectField) option(nameOrID string) *fieldOption {
	for _, o := range f.options {
		if o.id == nameOrID || strings.EqualFold(o.name, nameOrID) {
			return o
		}
	}
	return nil
}

type fieldOption struct {
	id, name string
}

type projectItem struct {
	id       string
	project  *project
	content  *issue
	archived bool
	// values are by field ID: an option ID for a single-select field, a
	// float64 for a number field, a string for a text or date field.
	values    map[string]any
	createdAt time.Time
	updatedAt time.Time
}

type milestone struct {
	id                 string
	repo               *repo
	number             int32
	title, description string
	// state is OPEN or CLOSED.
	state     string
	dueOn     *time.Time
	createdAt time.Time
	updatedAt time.Time
	closedAt  *time.Time
}

type discussion struct {
	id          string
	repo        *repo
	number      int32
	title, body string
	category    *discussionCategory
	labels      []string
	reactions   []reaction
	author      string
	createdAt   time.Time
	updatedAt   time.Time
	publishedAt *time.Time
}

type discussionCategory struct {
	id, name, slug, description string
}

// ghost is the user GitHub shows for a deleted account.
const ghost = "ghost"

// newID returns a node ID with GitHub's prefix for the kind of object.
func (s *Server) newID(prefix string) string {
	s.lastID++
	return fmt.Sprintf("%s_fake%06d", prefix, s.lastID)
}

func (s *Server) newDatabaseID() int64 {
	s.lastID++
	return int64(s.lastID)
}

// register records an object under its node ID, for node and nodes.
func (s *Server) register(id string, obj any) { s.nodeIndex[id] = obj }

func (s *Server) org(login string) *org { return s.orgs[strings.ToLower(login)] }

// repo finds a repository by owner and name, following renames.
func (s *Server) repo(owner, name string) *repo {
	o := s.org(owner)
	if o == nil {
		return nil
	}
	if r := o.repos[strings.ToLower(name)]; r != nil {
		return r
	}
	return o.renamed[strings.ToLower(name)]
}

// issueByNumber finds an issue, following transfers.
func (r *repo) issueByNumber(n int32) *issue {
	if is := r.issues[n]; is != nil {
		return is
	}
	return r.moved[n]
}

// orgByInstallation finds the org an installation is on.
func (s *Server) orgByInstallation(id int64) *org {
	if id == 0 {
		return nil
	}
	for _, o := range s.orgs {
		if o.installationID == id {
			return o
		}
	}
	return nil
}

// viewer is who a GraphQL request runs as: one installation of the app.
type viewer struct {
	installationID int64
	// org is the org the installation is on, nil if it's gone.
	org *org
}

// canSee reports whether the installation can read a repository: any
// public one, and the private and internal ones of its own org.
func (v viewer) canSee(r *repo) bool {
	return r.public() || (v.org != nil && r.org == v.org)
}

// canWrite reports whether the installation can write to a repository:
// only those of its own org.
func (v viewer) canWrite(r *repo) bool { return v.org != nil && r.org == v.org }

// canSeeProject reports whether the installation can read a project: only
// its own org's.
func (v viewer) canSeeProject(p *project) bool { return v.org != nil && p.owner == v.org }

// renderHTML renders a body as GitHub would, simply: paragraphs split on
// blank lines, escaped, with line breaks kept, and issue URLs and
// <org>/<repo>#<n> references linked to the issue, as GitHub links them.
func renderHTML(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	var b strings.Builder
	for _, p := range strings.Split(body, "\n\n") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("<p>")
		b.WriteString(autolink(strings.ReplaceAll(html.EscapeString(p), "\n", "<br>\n")))
		b.WriteString("</p>")
	}
	return b.String()
}

// issueRefText matches an issue URL, or an <org>/<repo>#<n> reference.
var issueRefText = regexp.MustCompile(`https://github\.com/([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)/issues/([0-9]+)|\b([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)#([0-9]+)`)

// autolink links the issue references in escaped text.
func autolink(text string) string {
	return issueRefText.ReplaceAllStringFunc(text, func(m string) string {
		g := issueRefText.FindStringSubmatch(m)
		org, repo, n := g[1], g[2], g[3]
		if org == "" {
			org, repo, n = g[4], g[5], g[6]
		}
		return fmt.Sprintf(`<a class="issue-link" href="https://github.com/%s/%s/issues/%s">%s/%s#%s</a>`, org, repo, n, org, repo, n)
	})
}

// slugify makes a discussion category slug from its name.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// visibleIssues are a repository's issues, not transferred away, by number.
func (r *repo) sortedIssues() []*issue {
	out := make([]*issue, 0, len(r.issues))
	for _, is := range r.issues {
		out = append(out, is)
	}
	slices.SortFunc(out, func(a, b *issue) int { return int(a.number - b.number) })
	return out
}

// milestoneIssues are the issues on a milestone, by number.
func (m *milestone) issues() []*issue {
	var out []*issue
	for _, is := range m.repo.sortedIssues() {
		if is.milestone == m {
			out = append(out, is)
		}
	}
	return out
}

func (s *Server) allIssues() []*issue {
	var out []*issue
	for _, o := range s.orgs {
		for _, r := range o.repos {
			out = append(out, r.sortedIssues()...)
		}
	}
	return out
}

// projectItemsOf are an issue's items on every project.
func (s *Server) projectItemsOf(is *issue) []*projectItem {
	var out []*projectItem
	for _, o := range s.sortedOrgs() {
		for _, p := range sortedProjects(o) {
			if it := p.itemFor(is); it != nil {
				out = append(out, it)
			}
		}
	}
	return out
}

func (s *Server) sortedOrgs() []*org {
	out := make([]*org, 0, len(s.orgs))
	for _, o := range s.orgs {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b *org) int { return strings.Compare(a.login, b.login) })
	return out
}

func sortedProjects(o *org) []*project {
	out := make([]*project, 0, len(o.projects))
	for _, p := range o.projects {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *project) int { return int(a.number - b.number) })
	return out
}

func sortedRepos(o *org) []*repo {
	out := make([]*repo, 0, len(o.repos))
	for _, r := range o.repos {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *repo) int { return strings.Compare(a.name, b.name) })
	return out
}

// removeIssue takes a deleted issue out of everything that refers to it.
func (s *Server) removeIssue(is *issue) {
	delete(is.repo.issues, is.number)
	delete(s.nodeIndex, is.id)
	for _, o := range s.orgs {
		for _, p := range o.projects {
			p.items = slices.DeleteFunc(p.items, func(it *projectItem) bool {
				if it.content == is {
					delete(s.nodeIndex, it.id)
					return true
				}
				return false
			})
		}
		for _, r := range o.repos {
			for n, m := range r.moved {
				if m == is {
					delete(r.moved, n)
				}
			}
		}
	}
	if is.parent != nil {
		is.parent.subIssues = slices.DeleteFunc(is.parent.subIssues, func(x *issue) bool { return x == is })
	}
	for _, c := range is.subIssues {
		c.parent = nil
	}
}

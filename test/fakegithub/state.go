package fakegithub

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Changes to the model, made through the control API, a seed or a
// mutation. Each sends the webhooks GitHub would, unless quiet is set, and
// bumps updatedAt where GitHub would. The caller holds s.mu.

// errNotFound is a control API 404.
var errNotFound = errors.New("not found")

func notFoundf(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errNotFound}, a...)...)
}

// OrgInput creates or updates an org.
type OrgInput struct {
	Login string `json:"login"`
	Name  string `json:"name,omitempty"`
	// ID is the node ID, set when the org is created. Generated if empty.
	ID string `json:"id,omitempty"`
	// InstallationID is the app's installation on the org; 0 uninstalls
	// it. Left as it is when omitted.
	InstallationID *int64 `json:"installationId,omitempty"`
	// IssueTypes replace the org's issue types, keeping the IDs of names
	// it already has.
	IssueTypes []string `json:"issueTypes,omitempty"`
}

// LabelInput creates or updates a repository's label.
type LabelInput struct {
	Name        string `json:"name"`
	Color       string `json:"color,omitempty"`
	Description string `json:"description,omitempty"`
	// NewName renames the label.
	NewName string `json:"newName,omitempty"`
}

// CategoryInput creates or updates a discussion category.
type CategoryInput struct {
	Org  string `json:"org,omitempty"`
	Repo string `json:"repo,omitempty"`
	// Slug defaults to one made from Name.
	Slug        string `json:"slug,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ID          string `json:"id,omitempty"`
}

// RepoInput creates or updates a repository.
type RepoInput struct {
	Org  string `json:"org"`
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	// Visibility is PUBLIC (the default for a new repository), PRIVATE or
	// INTERNAL.
	Visibility string `json:"visibility,omitempty"`
	Archived   *bool  `json:"archived,omitempty"`
	// Labels are created or updated; labels not listed are kept.
	Labels []LabelInput `json:"labels,omitempty"`
	// IssueTypes are the repository's own, replacing the org's for it.
	IssueTypes           []string        `json:"issueTypes,omitempty"`
	DiscussionCategories []CategoryInput `json:"discussionCategories,omitempty"`
}

// IssueRef names an issue or pull request.
type IssueRef struct {
	Org    string `json:"org"`
	Repo   string `json:"repo"`
	Number int32  `json:"number"`
}

func (r IssueRef) String() string { return fmt.Sprintf("%s/%s#%d", r.Org, r.Repo, r.Number) }

// ReactionInput is one reaction.
type ReactionInput struct {
	// Login is the reactor; empty is a deleted account.
	Login string `json:"login"`
	// Content defaults to THUMBS_UP.
	Content string `json:"content,omitempty"`
	// At defaults to now.
	At *time.Time `json:"at,omitempty"`
}

// IssueInput creates or updates an issue. Omitted fields are left as they
// are.
type IssueInput struct {
	Org  string `json:"org"`
	Repo string `json:"repo"`
	// Number is the next free one when creating with 0.
	Number int32   `json:"number,omitempty"`
	ID     string  `json:"id,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	// State is OPEN or CLOSED; StateReason COMPLETED (the default when
	// closing), NOT_PLANNED, DUPLICATE or REOPENED.
	State       *string `json:"state,omitempty"`
	StateReason *string `json:"stateReason,omitempty"`
	// Type is the issue type's name; "" removes it.
	Type *string `json:"type,omitempty"`
	// Labels replace the issue's labels; AddLabels and RemoveLabels change
	// them. Labels the repository lacks are created.
	Labels       *[]string `json:"labels,omitempty"`
	AddLabels    []string  `json:"addLabels,omitempty"`
	RemoveLabels []string  `json:"removeLabels,omitempty"`
	// Author defaults to "octocat" on create.
	Author    string     `json:"author,omitempty"`
	AuthorBot bool       `json:"authorBot,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	// UpdatedAt overrides the updatedAt the change would set.
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	// Milestone is the milestone's number; 0 removes it.
	Milestone *int32 `json:"milestone,omitempty"`
	// Reactions replace the issue's reactions. ThumbsUp instead replaces
	// its 👍 with that many from users "fan-1", "fan-2"...
	Reactions *[]ReactionInput `json:"reactions,omitempty"`
	ThumbsUp  *int             `json:"thumbsUp,omitempty"`
	// SubIssues replace the issue's sub-issues, and ClosingPullRequests the
	// pull requests that close it.
	SubIssues           *[]IssueRef `json:"subIssues,omitempty"`
	ClosingPullRequests *[]IssueRef `json:"closingPullRequests,omitempty"`
	// SearchHidden keeps the issue out of search results, as the search
	// index lagging would.
	SearchHidden *bool `json:"searchHidden,omitempty"`
	// Touch bumps updatedAt with no other change and no webhook.
	Touch bool `json:"touch,omitempty"`
}

// PullRequestInput creates or updates a pull request.
type PullRequestInput struct {
	Org    string `json:"org"`
	Repo   string `json:"repo"`
	Number int32  `json:"number,omitempty"`
	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	// State is OPEN (the default), CLOSED or MERGED.
	State  string `json:"state,omitempty"`
	Author string `json:"author,omitempty"`
}

// FieldInput is a project field.
type FieldInput struct {
	Name string `json:"name"`
	// DataType is SINGLE_SELECT, NUMBER, TEXT or DATE.
	DataType string `json:"dataType"`
	// Options are a single-select field's option names.
	Options []string `json:"options,omitempty"`
	ID      string   `json:"id,omitempty"`
}

// ProjectInput creates or updates an org's ProjectV2. Fields are created
// or updated by name; a project always has the built-in Title field.
type ProjectInput struct {
	Org    string       `json:"org"`
	Number int32        `json:"number"`
	ID     string       `json:"id,omitempty"`
	Title  string       `json:"title,omitempty"`
	Closed *bool        `json:"closed,omitempty"`
	Fields []FieldInput `json:"fields,omitempty"`
}

// ProjectItemInput adds an issue to a project, or updates its item.
type ProjectItemInput struct {
	Org     string   `json:"org"`
	Project int32    `json:"project"`
	Issue   IssueRef `json:"issue"`
	ID      string   `json:"id,omitempty"`
	// Values set fields by name: an option name for a single-select field,
	// a number, or a string; null clears one.
	Values   map[string]any `json:"values,omitempty"`
	Archived *bool          `json:"archived,omitempty"`
}

// FileInput writes a file on a repository's default branch, as one commit.
type FileInput struct {
	Text string `json:"text"`
}

// putFile commits text to path on the repository's default branch. Each
// commit to a file is at least a second after the last, so its commit time
// always moves.
func (s *Server) putFile(r *repo, path, text string) *repoFile {
	f := r.files[path]
	if f == nil {
		f = &repoFile{repo: r, path: path}
		r.files[path] = f
	}
	at := s.now()
	if !at.After(f.committedAt) && !f.committedAt.IsZero() {
		at = f.committedAt.Add(time.Second)
	}
	f.text, f.committedAt = text, at
	f.oid = fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(text), text))))
	f.commit = fmt.Sprintf("%x", sha1.Sum([]byte(path+"\x00"+at.String()+"\x00"+f.oid)))
	r.updatedAt = at
	return f
}

// viewFile is a file as the control API returns it.
func viewFile(f *repoFile) map[string]any {
	return map[string]any{"path": f.path, "text": f.text, "oid": f.oid, "commit": f.commit, "committedAt": f.committedAt}
}

// MilestoneInput creates or updates a milestone.
type MilestoneInput struct {
	Org         string  `json:"org"`
	Repo        string  `json:"repo"`
	Number      int32   `json:"number,omitempty"`
	ID          string  `json:"id,omitempty"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	// State is OPEN or CLOSED.
	State *string `json:"state,omitempty"`
	// DueOn is a time; a zero time removes it.
	DueOn     *time.Time `json:"dueOn,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

// DiscussionInput creates or updates a discussion.
type DiscussionInput struct {
	Org    string  `json:"org"`
	Repo   string  `json:"repo"`
	Number int32   `json:"number,omitempty"`
	ID     string  `json:"id,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	// Category is a category's slug or name. It is created if the
	// repository lacks it.
	Category  *string          `json:"category,omitempty"`
	Labels    *[]string        `json:"labels,omitempty"`
	Reactions *[]ReactionInput `json:"reactions,omitempty"`
	ThumbsUp  *int             `json:"thumbsUp,omitempty"`
	Author    string           `json:"author,omitempty"`
	CreatedAt *time.Time       `json:"createdAt,omitempty"`
	UpdatedAt *time.Time       `json:"updatedAt,omitempty"`
	// PublishedAt defaults to CreatedAt.
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
}

// Seed is a whole GitHub to load, as a seed file or POST /_fake/seed
// holds it. It is applied in field order, issues twice so they can name
// each other as sub-issues, and sends no webhooks.
type Seed struct {
	Orgs                 []OrgInput         `json:"orgs,omitempty"`
	Repos                []RepoInput        `json:"repos,omitempty"`
	DiscussionCategories []CategoryInput    `json:"discussionCategories,omitempty"`
	Milestones           []MilestoneInput   `json:"milestones,omitempty"`
	PullRequests         []PullRequestInput `json:"pullRequests,omitempty"`
	Issues               []IssueInput       `json:"issues,omitempty"`
	Projects             []ProjectInput     `json:"projects,omitempty"`
	ProjectItems         []ProjectItemInput `json:"projectItems,omitempty"`
	Discussions          []DiscussionInput  `json:"discussions,omitempty"`
}

// Apply loads a seed into the fake without sending webhooks.
func (s *Server) Apply(seed Seed) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applySeed(seed)
}

func (s *Server) applySeed(seed Seed) error {
	s.quiet = true
	defer func() { s.quiet = false }()
	for i, in := range seed.Orgs {
		if _, err := s.applyOrg(in); err != nil {
			return fmt.Errorf("orgs[%d]: %w", i, err)
		}
	}
	for i, in := range seed.Repos {
		if _, err := s.applyRepo(in); err != nil {
			return fmt.Errorf("repos[%d]: %w", i, err)
		}
	}
	for i, in := range seed.DiscussionCategories {
		if _, err := s.applyCategory(in); err != nil {
			return fmt.Errorf("discussionCategories[%d]: %w", i, err)
		}
	}
	for i, in := range seed.Milestones {
		if _, err := s.applyMilestone(in, modeUpsert); err != nil {
			return fmt.Errorf("milestones[%d]: %w", i, err)
		}
	}
	for i, in := range seed.PullRequests {
		if _, err := s.applyPullRequest(in); err != nil {
			return fmt.Errorf("pullRequests[%d]: %w", i, err)
		}
	}
	seed.Issues = slices.Clone(seed.Issues)
	for i, in := range seed.Issues {
		first := in
		first.SubIssues = nil
		is, err := s.applyIssue(first, modeUpsert)
		if err != nil {
			return fmt.Errorf("issues[%d]: %w", i, err)
		}
		seed.Issues[i].Number = is.number
	}
	for i, in := range seed.Issues {
		if in.SubIssues == nil {
			continue
		}
		upd := IssueInput{Org: in.Org, Repo: in.Repo, Number: in.Number, SubIssues: in.SubIssues, UpdatedAt: in.UpdatedAt}
		if _, err := s.applyIssue(upd, modeUpdate); err != nil {
			return fmt.Errorf("issues[%d]: %w", i, err)
		}
	}
	for i, in := range seed.Projects {
		if _, err := s.applyProject(in); err != nil {
			return fmt.Errorf("projects[%d]: %w", i, err)
		}
	}
	for i, in := range seed.ProjectItems {
		if _, err := s.applyProjectItem(in); err != nil {
			return fmt.Errorf("projectItems[%d]: %w", i, err)
		}
	}
	for i, in := range seed.Discussions {
		if _, err := s.applyDiscussion(in, modeUpsert); err != nil {
			return fmt.Errorf("discussions[%d]: %w", i, err)
		}
	}
	return nil
}

type applyMode int

const (
	modeUpsert applyMode = iota
	modeCreate
	modeUpdate
)

// at is t, or def when t is nil, to the second.
func at(t *time.Time, def time.Time) time.Time {
	if t == nil {
		return def
	}
	return t.UTC().Truncate(time.Second)
}

func (s *Server) applyOrg(in OrgInput) (*org, error) {
	if in.Login == "" {
		return nil, fmt.Errorf("login is required")
	}
	o := s.org(in.Login)
	if o == nil {
		o = &org{
			id: cmpOr(in.ID, s.newID("O")), databaseID: s.newDatabaseID(), login: in.Login,
			repos: map[string]*repo{}, renamed: map[string]*repo{}, projects: map[int32]*project{},
		}
		s.orgs[strings.ToLower(in.Login)] = o
		s.register(o.id, o)
	}
	if in.Name != "" {
		o.name = in.Name
	}
	if in.InstallationID != nil {
		if other := s.orgByInstallation(*in.InstallationID); other != nil && other != o {
			return nil, fmt.Errorf("installation %d is already on %s", *in.InstallationID, other.login)
		}
		o.installationID = *in.InstallationID
	}
	if in.IssueTypes != nil {
		o.issueTypes = s.issueTypes(o.issueTypes, in.IssueTypes)
	}
	return o, nil
}

// issueTypes makes a list of issue types from names, keeping those in old.
func (s *Server) issueTypes(old []*issueType, names []string) []*issueType {
	out := []*issueType{}
	for _, n := range names {
		i := slices.IndexFunc(old, func(t *issueType) bool { return strings.EqualFold(t.name, n) })
		if i >= 0 {
			out = append(out, old[i])
			continue
		}
		t := &issueType{id: s.newID("IT"), name: n}
		s.register(t.id, t)
		out = append(out, t)
	}
	return out
}

func normVisibility(v string) (string, error) {
	v = strings.ToUpper(v)
	if !slices.Contains([]string{"PUBLIC", "PRIVATE", "INTERNAL"}, v) {
		return "", fmt.Errorf("visibility %q isn't PUBLIC, PRIVATE or INTERNAL", v)
	}
	return v, nil
}

func (s *Server) applyRepo(in RepoInput) (*repo, error) {
	if in.Org == "" || in.Name == "" {
		return nil, fmt.Errorf("org and name are required")
	}
	o := s.org(in.Org)
	if o == nil {
		return nil, notFoundf("no org %s", in.Org)
	}
	r := o.repos[strings.ToLower(in.Name)]
	now := s.now()
	if r == nil {
		vis, err := normVisibility(cmpOr(in.Visibility, "PUBLIC"))
		if err != nil {
			return nil, err
		}
		r = &repo{
			id: cmpOr(in.ID, s.newID("R")), databaseID: s.newDatabaseID(), org: o, name: in.Name, visibility: vis,
			createdAt: now, updatedAt: now,
			issues: map[int32]*issue{}, pulls: map[int32]*pullRequest{}, discussions: map[int32]*discussion{},
			moved: map[int32]*issue{}, milestones: map[int32]*milestone{}, files: map[string]*repoFile{},
		}
		o.repos[strings.ToLower(in.Name)] = r
		delete(o.renamed, strings.ToLower(in.Name))
		s.register(r.id, r)
		s.emitRepository("created", r, nil)
	} else if in.Visibility != "" {
		vis, err := normVisibility(in.Visibility)
		if err != nil {
			return nil, err
		}
		if vis != r.visibility {
			was := r.visibility
			r.visibility, r.updatedAt = vis, now
			switch {
			case vis == "PUBLIC":
				s.emitRepository("publicized", r, nil)
			case was == "PUBLIC":
				s.emitRepository("privatized", r, nil)
			default:
				s.emitRepository("edited", r, map[string]any{"visibility": map[string]any{"from": strings.ToLower(was)}})
			}
		}
	}
	if in.Archived != nil && *in.Archived != r.archived {
		r.archived, r.updatedAt = *in.Archived, now
		if r.archived {
			s.emitRepository("archived", r, nil)
		} else {
			s.emitRepository("unarchived", r, nil)
		}
	}
	for _, l := range in.Labels {
		if _, err := s.applyLabel(r, l); err != nil {
			return nil, err
		}
	}
	if in.IssueTypes != nil {
		r.issueTypes = s.issueTypes(r.issueTypes, in.IssueTypes)
	}
	for _, c := range in.DiscussionCategories {
		c.Org, c.Repo = o.login, r.name
		if _, err := s.applyCategory(c); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// findRepo finds a repository for the control API, without following
// renames.
func (s *Server) findRepo(owner, name string) (*repo, error) {
	o := s.org(owner)
	if o == nil {
		return nil, notFoundf("no org %s", owner)
	}
	r := o.repos[strings.ToLower(name)]
	if r == nil {
		return nil, notFoundf("no repository %s/%s", owner, name)
	}
	return r, nil
}

func (s *Server) renameRepo(r *repo, name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	o := r.org
	if other := o.repos[strings.ToLower(name)]; other != nil && other != r {
		return fmt.Errorf("%s/%s already exists", o.login, name)
	}
	old := r.name
	delete(o.repos, strings.ToLower(old))
	o.renamed[strings.ToLower(old)] = r
	delete(o.renamed, strings.ToLower(name))
	r.name, r.updatedAt = name, s.now()
	o.repos[strings.ToLower(name)] = r
	s.emitRepository("renamed", r, map[string]any{"repository": map[string]any{"name": map[string]any{"from": old}}})
	return nil
}

func (s *Server) deleteRepo(r *repo) {
	s.emitRepository("deleted", r, nil)
	for _, is := range r.sortedIssues() {
		s.removeIssue(is)
	}
	o := r.org
	delete(o.repos, strings.ToLower(r.name))
	for k, x := range o.renamed {
		if x == r {
			delete(o.renamed, k)
		}
	}
	delete(s.nodeIndex, r.id)
}

func (s *Server) applyLabel(r *repo, in LabelInput) (*label, error) {
	if in.Name == "" {
		return nil, fmt.Errorf("label name is required")
	}
	l := r.label(in.Name)
	if l == nil {
		l = &label{id: s.newID("LA"), name: cmpOr(in.NewName, in.Name), color: cmpOr(in.Color, "ededed"), description: in.Description}
		r.labels = append(r.labels, l)
		s.register(l.id, l)
		s.emitLabel("created", r, l, nil)
		return l, nil
	}
	changes := map[string]any{}
	if in.Color != "" && in.Color != l.color {
		changes["color"] = map[string]any{"from": l.color}
		l.color = in.Color
	}
	if in.Description != "" && in.Description != l.description {
		changes["description"] = map[string]any{"from": l.description}
		l.description = in.Description
	}
	if in.NewName != "" && in.NewName != l.name {
		if other := r.label(in.NewName); other != nil && other != l {
			return nil, fmt.Errorf("label %q already exists", in.NewName)
		}
		changes["name"] = map[string]any{"from": l.name}
		renameIn := func(list []string) {
			for i, n := range list {
				if strings.EqualFold(n, l.name) {
					list[i] = in.NewName
				}
			}
		}
		for _, is := range r.issues {
			renameIn(is.labels)
		}
		for _, d := range r.discussions {
			renameIn(d.labels)
		}
		l.name = in.NewName
	}
	if len(changes) > 0 {
		s.emitLabel("edited", r, l, changes)
	}
	return l, nil
}

// deleteLabel removes a label from its repository and everything it's on.
// GitHub sends only the label event.
func (s *Server) deleteLabel(r *repo, name string) error {
	l := r.label(name)
	if l == nil {
		return notFoundf("no label %q in %s", name, r.fullName())
	}
	drop := func(list []string) []string {
		return slices.DeleteFunc(list, func(n string) bool { return strings.EqualFold(n, l.name) })
	}
	for _, is := range r.issues {
		is.labels = drop(is.labels)
	}
	for _, d := range r.discussions {
		d.labels = drop(d.labels)
	}
	r.labels = slices.DeleteFunc(r.labels, func(x *label) bool { return x == l })
	delete(s.nodeIndex, l.id)
	s.emitLabel("deleted", r, l, nil)
	return nil
}

// ensureLabels creates the labels a repository lacks, quietly.
func (s *Server) ensureLabels(r *repo, names []string) {
	for _, n := range names {
		if r.label(n) == nil {
			l := &label{id: s.newID("LA"), name: n, color: "ededed"}
			r.labels = append(r.labels, l)
			s.register(l.id, l)
		}
	}
}

// numberFree reports whether an issue, pull request or discussion number
// is unused in a repository: they share one sequence.
func (r *repo) numberFree(n int32) bool {
	return r.issues[n] == nil && r.pulls[n] == nil && r.discussions[n] == nil && r.moved[n] == nil
}

func (r *repo) nextNumber(n int32) int32 {
	if n <= 0 {
		n = r.lastNumber + 1
		for !r.numberFree(n) {
			n++
		}
	}
	r.lastNumber = max(r.lastNumber, n)
	return n
}

func (s *Server) applyIssue(in IssueInput, mode applyMode) (*issue, error) {
	r, err := s.findRepo(in.Org, in.Repo)
	if err != nil {
		return nil, err
	}
	now := s.now()
	is := r.issues[in.Number]
	if in.Number == 0 {
		is = nil
	}
	// Resolve everything the input names before changing anything, so a
	// mistake changes nothing.
	var typ *issueType
	if in.Type != nil && *in.Type != "" {
		i := slices.IndexFunc(r.types(), func(t *issueType) bool { return strings.EqualFold(t.name, *in.Type) })
		if i < 0 {
			return nil, fmt.Errorf("no issue type %q for %s", *in.Type, r.fullName())
		}
		typ = r.types()[i]
	}
	var ms *milestone
	if in.Milestone != nil && *in.Milestone != 0 {
		if ms = r.milestones[*in.Milestone]; ms == nil {
			return nil, notFoundf("no milestone %d in %s", *in.Milestone, r.fullName())
		}
	}
	var state string
	if in.State != nil {
		if state = strings.ToUpper(*in.State); state != "OPEN" && state != "CLOSED" {
			return nil, fmt.Errorf("state %q isn't OPEN or CLOSED", *in.State)
		}
	}
	var prs []*pullRequest
	if in.ClosingPullRequests != nil {
		for _, ref := range *in.ClosingPullRequests {
			pr, err := s.findPull(ref)
			if err != nil {
				return nil, err
			}
			prs = append(prs, pr)
		}
	}
	var subs []*issue
	if in.SubIssues != nil {
		for _, ref := range *in.SubIssues {
			c, err := s.findIssue(ref)
			if err != nil {
				return nil, err
			}
			if c == is {
				return nil, fmt.Errorf("an issue can't be its own sub-issue")
			}
			subs = append(subs, c)
		}
	}

	created := false
	switch {
	case is == nil && mode == modeUpdate:
		return nil, notFoundf("no issue %s/%s#%d", in.Org, in.Repo, in.Number)
	case is != nil && mode == modeCreate:
		return nil, fmt.Errorf("issue %s/%s#%d already exists", in.Org, in.Repo, in.Number)
	case is == nil:
		if in.Number > 0 && !r.numberFree(in.Number) {
			return nil, fmt.Errorf("number %d is taken in %s", in.Number, r.fullName())
		}
		createdAt := at(in.CreatedAt, now)
		is = &issue{
			id: cmpOr(in.ID, s.newID("I")), databaseID: s.newDatabaseID(), repo: r, number: r.nextNumber(in.Number),
			state: "OPEN", author: cmpOr(in.Author, "octocat"), authorBot: in.AuthorBot,
			createdAt: createdAt, updatedAt: createdAt,
		}
		r.issues[is.number] = is
		s.register(is.id, is)
		created = true
	}
	old := *is
	oldLabels := slices.Clone(is.labels)
	changed := false

	if in.Title != nil && *in.Title != is.title {
		is.title, changed = *in.Title, true
	}
	if in.Body != nil && *in.Body != is.body {
		is.body, changed = *in.Body, true
	}
	if in.Type != nil && typ != is.typ {
		is.typ, changed = typ, true
	}
	labels := slices.Clone(is.labels)
	if in.Labels != nil {
		labels = slices.Clone(*in.Labels)
	}
	for _, l := range in.AddLabels {
		if !slices.ContainsFunc(labels, func(x string) bool { return strings.EqualFold(x, l) }) {
			labels = append(labels, l)
		}
	}
	labels = slices.DeleteFunc(labels, func(x string) bool {
		return slices.ContainsFunc(in.RemoveLabels, func(l string) bool { return strings.EqualFold(x, l) })
	})
	if !slices.Equal(labels, is.labels) {
		s.ensureLabels(r, labels)
		is.labels, changed = labels, true
	}
	if in.Milestone != nil && ms != is.milestone {
		is.milestone, changed = ms, true
	}
	if in.State != nil {
		if state != is.state {
			is.state, changed = state, true
			if state == "CLOSED" {
				is.closedAt, is.stateReason = &now, "COMPLETED"
			} else {
				is.closedAt, is.stateReason = nil, "REOPENED"
			}
		}
	}
	if in.StateReason != nil && strings.ToUpper(*in.StateReason) != is.stateReason {
		is.stateReason, changed = strings.ToUpper(*in.StateReason), true
	}
	if in.Reactions != nil {
		is.reactions = s.reactions(*in.Reactions)
	}
	if in.ThumbsUp != nil {
		is.reactions = withThumbsUp(is.reactions, *in.ThumbsUp, now)
	}
	if in.SearchHidden != nil {
		is.searchHidden = *in.SearchHidden
	}
	if in.ClosingPullRequests != nil {
		is.closedBy = prs
	}
	var subAdded, subRemoved []*issue
	if in.SubIssues != nil {
		for _, c := range is.subIssues {
			if !slices.Contains(subs, c) {
				c.parent = nil
				subRemoved = append(subRemoved, c)
			}
		}
		for _, c := range subs {
			if !slices.Contains(is.subIssues, c) {
				if c.parent != nil && c.parent != is {
					p := c.parent
					p.subIssues = slices.DeleteFunc(p.subIssues, func(x *issue) bool { return x == c })
					s.emitSubIssue(false, p, c)
				}
				c.parent = is
				subAdded = append(subAdded, c)
			}
		}
		is.subIssues = subs
		changed = changed || len(subAdded) > 0 || len(subRemoved) > 0
	}
	if (changed || in.Touch) && !created {
		is.updatedAt = now
	}
	if in.UpdatedAt != nil {
		is.updatedAt = at(in.UpdatedAt, now)
	}

	if created {
		s.emitIssue("opened", is, nil)
		for _, l := range is.labels {
			s.emitIssue("labeled", is, map[string]any{"label": s.labelPayload(r, l)})
		}
		if is.typ != nil {
			s.emitIssue("typed", is, nil)
		}
		if is.milestone != nil {
			s.emitIssue("milestoned", is, map[string]any{"milestone": s.milestonePayload(is.milestone)})
		}
		if is.state == "CLOSED" {
			s.emitIssue("closed", is, nil)
		}
	} else {
		edits := map[string]any{}
		if old.title != is.title {
			edits["title"] = map[string]any{"from": old.title}
		}
		if old.body != is.body {
			edits["body"] = map[string]any{"from": old.body}
		}
		if len(edits) > 0 {
			s.emitIssue("edited", is, map[string]any{"changes": edits})
		}
		for _, l := range is.labels {
			if !slices.Contains(oldLabels, l) {
				s.emitIssue("labeled", is, map[string]any{"label": s.labelPayload(r, l)})
			}
		}
		for _, l := range oldLabels {
			if !slices.Contains(is.labels, l) {
				s.emitIssue("unlabeled", is, map[string]any{"label": s.labelPayload(r, l)})
			}
		}
		if old.typ != is.typ {
			if is.typ == nil {
				s.emitIssue("untyped", is, map[string]any{"type": map[string]any{"node_id": old.typ.id, "name": old.typ.name}})
			} else {
				s.emitIssue("typed", is, nil)
			}
		}
		if old.milestone != is.milestone {
			if old.milestone != nil {
				s.emitIssue("demilestoned", is, map[string]any{"milestone": s.milestonePayload(old.milestone)})
			}
			if is.milestone != nil {
				s.emitIssue("milestoned", is, map[string]any{"milestone": s.milestonePayload(is.milestone)})
			}
		}
		if old.state != is.state {
			if is.state == "CLOSED" {
				s.emitIssue("closed", is, nil)
			} else {
				s.emitIssue("reopened", is, nil)
			}
		}
	}
	for _, c := range subAdded {
		s.emitSubIssue(true, is, c)
	}
	for _, c := range subRemoved {
		s.emitSubIssue(false, is, c)
	}
	return is, nil
}

func (s *Server) reactions(in []ReactionInput) []reaction {
	out := make([]reaction, 0, len(in))
	for _, r := range in {
		out = append(out, reaction{login: r.Login, content: strings.ToUpper(cmpOr(r.Content, "THUMBS_UP")), at: at(r.At, s.now())})
	}
	return out
}

// withThumbsUp replaces the 👍 in rs with n from fan-1, fan-2...
func withThumbsUp(rs []reaction, n int, now time.Time) []reaction {
	out := slices.DeleteFunc(slices.Clone(rs), func(r reaction) bool { return r.content == "THUMBS_UP" })
	for i := range n {
		out = append(out, reaction{login: fmt.Sprintf("fan-%d", i+1), content: "THUMBS_UP", at: now.Add(time.Duration(i-n) * time.Second)})
	}
	return out
}

func (s *Server) findIssue(ref IssueRef) (*issue, error) {
	r, err := s.findRepo(ref.Org, ref.Repo)
	if err != nil {
		return nil, err
	}
	is := r.issueByNumber(ref.Number)
	if is == nil {
		return nil, notFoundf("no issue %s", ref)
	}
	return is, nil
}

func (s *Server) findPull(ref IssueRef) (*pullRequest, error) {
	r, err := s.findRepo(ref.Org, ref.Repo)
	if err != nil {
		return nil, err
	}
	pr := r.pulls[ref.Number]
	if pr == nil {
		return nil, notFoundf("no pull request %s", ref)
	}
	return pr, nil
}

// transferIssue moves an issue to another repository, as GitHub's transfer
// does: it gets the next number there, keeps its node ID, and its old
// number answers from the new place. Labels the target lacks and its
// milestone are dropped.
func (s *Server) transferIssue(is *issue, to *repo) error {
	if to == is.repo {
		return fmt.Errorf("the issue is already in %s", to.fullName())
	}
	from := is.repo
	oldPayload := s.issuePayload(is)
	oldNumber := is.number
	delete(from.issues, oldNumber)
	from.moved[oldNumber] = is
	is.repo = to
	is.number = to.nextNumber(0)
	to.issues[is.number] = is
	is.labels = slices.DeleteFunc(is.labels, func(l string) bool { return to.label(l) == nil })
	is.milestone = nil
	if is.typ != nil && !containsType(to.types(), is.typ) {
		is.typ = nil
	}
	is.updatedAt = s.now()
	s.emit("issues", "transferred", from.org, from, oldNumber, map[string]any{
		"issue":   oldPayload,
		"changes": map[string]any{"new_issue": s.issuePayload(is), "new_repository": s.repoPayload(to)},
	})
	s.emitIssue("opened", is, nil)
	return nil
}

func (s *Server) deleteIssue(is *issue) {
	s.emitIssue("deleted", is, nil)
	s.removeIssue(is)
}

func (s *Server) commentOnIssue(is *issue, author, body string) {
	is.comments++
	is.updatedAt = s.now()
	s.emitIssueComment(is, cmpOr(author, "octocat"), body)
}

func (s *Server) applyPullRequest(in PullRequestInput) (*pullRequest, error) {
	r, err := s.findRepo(in.Org, in.Repo)
	if err != nil {
		return nil, err
	}
	now := s.now()
	pr := r.pulls[in.Number]
	if pr == nil || in.Number == 0 {
		if in.Number > 0 && !r.numberFree(in.Number) {
			return nil, fmt.Errorf("number %d is taken in %s", in.Number, r.fullName())
		}
		pr = &pullRequest{
			id: cmpOr(in.ID, s.newID("PR")), databaseID: s.newDatabaseID(), repo: r, number: r.nextNumber(in.Number),
			state: "OPEN", author: cmpOr(in.Author, "octocat"), createdAt: now, updatedAt: now,
		}
		r.pulls[pr.number] = pr
		s.register(pr.id, pr)
	}
	if in.Title != "" {
		pr.title = in.Title
	}
	if in.State != "" {
		st := strings.ToUpper(in.State)
		if !slices.Contains([]string{"OPEN", "CLOSED", "MERGED"}, st) {
			return nil, fmt.Errorf("state %q isn't OPEN, CLOSED or MERGED", in.State)
		}
		pr.state = st
	}
	pr.updatedAt = now
	return pr, nil
}

func (s *Server) applyProject(in ProjectInput) (*project, error) {
	o := s.org(in.Org)
	if o == nil {
		return nil, notFoundf("no org %s", in.Org)
	}
	if in.Number <= 0 {
		return nil, fmt.Errorf("number is required")
	}
	now := s.now()
	p := o.projects[in.Number]
	if p == nil {
		p = &project{id: cmpOr(in.ID, s.newID("PVT")), owner: o, number: in.Number, title: fmt.Sprintf("Project %d", in.Number), createdAt: now, updatedAt: now}
		title := &projectField{id: s.newID("PVTF"), name: "Title", dataType: "TITLE"}
		p.fields = append(p.fields, title)
		s.register(title.id, title)
		o.projects[in.Number] = p
		s.register(p.id, p)
	}
	if in.Title != "" {
		p.title = in.Title
	}
	if in.Closed != nil {
		p.closed = *in.Closed
	}
	for _, fi := range in.Fields {
		dt := strings.ToUpper(fi.DataType)
		if !slices.Contains([]string{"SINGLE_SELECT", "NUMBER", "TEXT", "DATE"}, dt) {
			return nil, fmt.Errorf("field %q: dataType %q isn't SINGLE_SELECT, NUMBER, TEXT or DATE", fi.Name, fi.DataType)
		}
		f := p.field(fi.Name)
		if f == nil {
			prefix := "PVTF"
			if dt == "SINGLE_SELECT" {
				prefix = "PVTSSF"
			}
			f = &projectField{id: cmpOr(fi.ID, s.newID(prefix)), name: fi.Name}
			p.fields = append(p.fields, f)
			s.register(f.id, f)
		}
		if f.dataType == "TITLE" {
			return nil, fmt.Errorf("the Title field is built in")
		}
		f.dataType = dt
		for _, name := range fi.Options {
			if f.option(name) == nil {
				f.options = append(f.options, &fieldOption{id: fmt.Sprintf("%08x", s.newDatabaseID()), name: name})
			}
		}
	}
	p.updatedAt = now
	return p, nil
}

// addItem adds an issue to a project.
func (s *Server) addItem(p *project, is *issue, id string) *projectItem {
	now := s.now()
	it := &projectItem{id: cmpOr(id, s.newID("PVTI")), project: p, content: is, values: map[string]any{}, createdAt: now, updatedAt: now}
	p.items = append(p.items, it)
	s.register(it.id, it)
	s.emitProjectItem("created", it, nil)
	return it
}

// setItemValue sets (or, with nil, clears) a field's value on an item.
func (s *Server) setItemValue(it *projectItem, f *projectField, v any) {
	if v == nil {
		delete(it.values, f.id)
	} else {
		it.values[f.id] = v
	}
	it.updatedAt = s.now()
	s.emitProjectItem("edited", it, fieldChange(f))
}

func (s *Server) findProject(owner string, number int32) (*project, error) {
	o := s.org(owner)
	if o == nil {
		return nil, notFoundf("no org %s", owner)
	}
	p := o.projects[number]
	if p == nil {
		return nil, notFoundf("no project %s/%d", owner, number)
	}
	return p, nil
}

func (s *Server) applyProjectItem(in ProjectItemInput) (*projectItem, error) {
	p, err := s.findProject(in.Org, in.Project)
	if err != nil {
		return nil, err
	}
	is, err := s.findIssue(in.Issue)
	if err != nil {
		return nil, err
	}
	it := p.itemFor(is)
	if it == nil {
		it = s.addItem(p, is, in.ID)
	}
	for name, raw := range in.Values {
		f := p.field(name)
		if f == nil {
			return nil, fmt.Errorf("project %s/%d has no field %q", in.Org, in.Project, name)
		}
		var v any
		if raw != nil {
			switch f.dataType {
			case "SINGLE_SELECT":
				o := f.option(fmt.Sprint(raw))
				if o == nil {
					return nil, fmt.Errorf("field %q has no option %q", name, raw)
				}
				v = o.id
			case "NUMBER":
				n, ok := toFloat(raw)
				if !ok {
					return nil, fmt.Errorf("field %q needs a number, not %v", name, raw)
				}
				v = n
			case "TEXT", "DATE":
				v = fmt.Sprint(raw)
			default:
				return nil, fmt.Errorf("field %q can't be set", name)
			}
		}
		if cur, ok := it.values[f.id]; (ok || v != nil) && cur != v {
			s.setItemValue(it, f, v)
		}
	}
	if in.Archived != nil && *in.Archived != it.archived {
		it.archived, it.updatedAt = *in.Archived, s.now()
		if it.archived {
			s.emitProjectItem("archived", it, nil)
		} else {
			s.emitProjectItem("restored", it, nil)
		}
	}
	return it, nil
}

func (s *Server) deleteProjectItem(p *project, id string) error {
	i := slices.IndexFunc(p.items, func(it *projectItem) bool { return it.id == id })
	if i < 0 {
		return notFoundf("no item %s on project %s/%d", id, p.owner.login, p.number)
	}
	it := p.items[i]
	p.items = slices.Delete(p.items, i, i+1)
	delete(s.nodeIndex, it.id)
	s.emitProjectItem("deleted", it, nil)
	return nil
}

func (s *Server) applyMilestone(in MilestoneInput, mode applyMode) (*milestone, error) {
	r, err := s.findRepo(in.Org, in.Repo)
	if err != nil {
		return nil, err
	}
	now := s.now()
	m := r.milestones[in.Number]
	if in.Number == 0 {
		m = nil
	}
	created := false
	if m == nil {
		if mode == modeUpdate {
			return nil, notFoundf("no milestone %d in %s", in.Number, r.fullName())
		}
		n := in.Number
		if n <= 0 {
			n = r.lastMilestone + 1
		}
		r.lastMilestone = max(r.lastMilestone, n)
		createdAt := at(in.CreatedAt, now)
		m = &milestone{id: cmpOr(in.ID, s.newID("MI")), repo: r, number: n, state: "OPEN", title: fmt.Sprintf("Milestone %d", n), createdAt: createdAt, updatedAt: createdAt}
		r.milestones[n] = m
		s.register(m.id, m)
		created = true
	}
	old := *m
	changes := map[string]any{}
	if in.Title != nil && *in.Title != m.title {
		changes["title"] = map[string]any{"from": m.title}
		m.title = *in.Title
	}
	if in.Description != nil && *in.Description != m.description {
		changes["description"] = map[string]any{"from": m.description}
		m.description = *in.Description
	}
	if in.DueOn != nil {
		var due *time.Time
		if !in.DueOn.IsZero() {
			d := in.DueOn.UTC()
			due = &d
		}
		if (due == nil) != (m.dueOn == nil) || (due != nil && !due.Equal(*m.dueOn)) {
			changes["due_on"] = map[string]any{"from": m.dueOn}
			m.dueOn = due
		}
	}
	stateChanged := false
	if in.State != nil {
		st := strings.ToUpper(*in.State)
		if st != "OPEN" && st != "CLOSED" {
			return nil, fmt.Errorf("state %q isn't OPEN or CLOSED", *in.State)
		}
		if st != m.state {
			m.state, stateChanged = st, true
			if st == "CLOSED" {
				m.closedAt = &now
			} else {
				m.closedAt = nil
			}
		}
	}
	if !created && (len(changes) > 0 || stateChanged) {
		m.updatedAt = now
	}
	if in.UpdatedAt != nil {
		m.updatedAt = at(in.UpdatedAt, now)
	}
	switch {
	case created:
		s.emitMilestone("created", m, nil)
		if m.state == "CLOSED" {
			s.emitMilestone("closed", m, nil)
		}
	default:
		if len(changes) > 0 {
			s.emitMilestone("edited", m, changes)
		}
		if old.state != m.state {
			if m.state == "CLOSED" {
				s.emitMilestone("closed", m, nil)
			} else {
				s.emitMilestone("opened", m, nil)
			}
		}
	}
	return m, nil
}

func (s *Server) deleteMilestone(m *milestone) {
	for _, is := range m.issues() {
		is.milestone = nil
	}
	delete(m.repo.milestones, m.number)
	delete(s.nodeIndex, m.id)
	s.emitMilestone("deleted", m, nil)
}

func (s *Server) applyCategory(in CategoryInput) (*discussionCategory, error) {
	r, err := s.findRepo(in.Org, in.Repo)
	if err != nil {
		return nil, err
	}
	slug := cmpOr(in.Slug, slugify(in.Name))
	if slug == "" {
		return nil, fmt.Errorf("a category needs a name or slug")
	}
	c := r.category(slug)
	if c == nil {
		c = &discussionCategory{id: cmpOr(in.ID, s.newID("DIC")), slug: slug, name: cmpOr(in.Name, slug)}
		r.categories = append(r.categories, c)
		s.register(c.id, c)
	}
	if in.Name != "" {
		c.name = in.Name
	}
	if in.Description != "" {
		c.description = in.Description
	}
	return c, nil
}

func (s *Server) applyDiscussion(in DiscussionInput, mode applyMode) (*discussion, error) {
	r, err := s.findRepo(in.Org, in.Repo)
	if err != nil {
		return nil, err
	}
	now := s.now()
	d := r.discussions[in.Number]
	if in.Number == 0 {
		d = nil
	}
	created := false
	if d == nil {
		if mode == modeUpdate {
			return nil, notFoundf("no discussion %d in %s", in.Number, r.fullName())
		}
		if in.Number > 0 && !r.numberFree(in.Number) {
			return nil, fmt.Errorf("number %d is taken in %s", in.Number, r.fullName())
		}
		createdAt := at(in.CreatedAt, now)
		d = &discussion{id: cmpOr(in.ID, s.newID("D")), repo: r, number: r.nextNumber(in.Number), author: cmpOr(in.Author, "octocat"), createdAt: createdAt, updatedAt: createdAt}
		pub := at(in.PublishedAt, createdAt)
		d.publishedAt = &pub
		r.discussions[d.number] = d
		s.register(d.id, d)
		created = true
	}
	old := *d
	oldLabels := slices.Clone(d.labels)
	changes := map[string]any{}
	if in.Title != nil && *in.Title != d.title {
		changes["title"] = map[string]any{"from": d.title}
		d.title = *in.Title
	}
	if in.Body != nil && *in.Body != d.body {
		changes["body"] = map[string]any{"from": d.body}
		d.body = *in.Body
	}
	if in.Category != nil {
		c := r.category(*in.Category)
		if c == nil {
			if c, err = s.applyCategory(CategoryInput{Org: r.org.login, Repo: r.name, Name: *in.Category}); err != nil {
				return nil, err
			}
		}
		d.category = c
	}
	if in.Labels != nil {
		s.ensureLabels(r, *in.Labels)
		d.labels = slices.Clone(*in.Labels)
	}
	if in.Reactions != nil {
		d.reactions = s.reactions(*in.Reactions)
	}
	if in.ThumbsUp != nil {
		d.reactions = withThumbsUp(d.reactions, *in.ThumbsUp, now)
	}
	if in.PublishedAt != nil {
		pub := at(in.PublishedAt, now)
		d.publishedAt = &pub
	}
	labelsChanged := !slices.Equal(oldLabels, d.labels)
	if !created && (len(changes) > 0 || old.category != d.category || labelsChanged) {
		d.updatedAt = now
	}
	if in.UpdatedAt != nil {
		d.updatedAt = at(in.UpdatedAt, now)
	}
	if created {
		s.emitDiscussion("created", d, nil)
		return d, nil
	}
	if len(changes) > 0 {
		s.emitDiscussion("edited", d, map[string]any{"changes": changes})
	}
	if old.category != d.category {
		var from any
		if old.category != nil {
			from = map[string]any{"node_id": old.category.id, "name": old.category.name, "slug": old.category.slug}
		}
		s.emitDiscussion("category_changed", d, map[string]any{"changes": map[string]any{"category": map[string]any{"from": from}}})
	}
	for _, l := range d.labels {
		if !slices.Contains(oldLabels, l) {
			s.emitDiscussion("labeled", d, map[string]any{"label": s.labelPayload(r, l)})
		}
	}
	for _, l := range oldLabels {
		if !slices.Contains(d.labels, l) {
			s.emitDiscussion("unlabeled", d, map[string]any{"label": s.labelPayload(r, l)})
		}
	}
	return d, nil
}

func (s *Server) deleteDiscussion(d *discussion) {
	delete(d.repo.discussions, d.number)
	delete(s.nodeIndex, d.id)
	s.emitDiscussion("deleted", d, nil)
}

// ParseSeed reads a seed from JSON or YAML, failing on fields a seed
// doesn't have.
func ParseSeed(data []byte) (Seed, error) {
	var seed Seed
	raw, err := yaml.YAMLToJSON(data)
	if err != nil {
		return seed, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&seed); err != nil && err != io.EOF {
		return seed, err
	}
	return seed, nil
}

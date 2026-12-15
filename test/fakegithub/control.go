package fakegithub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The control API, under /_fake/: JSON in, JSON out, for tests to set up
// GitHub and look at what was done to it. Changes send the webhooks GitHub
// would, unless the request has ?webhooks=false. See doc.go for the list.

func (s *Server) routeControl() {
	h := func(pattern string, fn func(r *http.Request) (any, error)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(r)
			switch {
			case errors.Is(err, errNotFound):
				writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			case err != nil:
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			case v == nil:
				w.WriteHeader(http.StatusNoContent)
			default:
				writeJSON(w, http.StatusOK, v)
			}
		})
	}

	h("POST /_fake/reset", func(*http.Request) (any, error) { s.Reset(); return nil, nil })
	h("POST /_fake/seed", func(r *http.Request) (any, error) {
		var seed Seed
		if err := decode(r, &seed); err != nil {
			return nil, err
		}
		return nil, s.Apply(seed)
	})
	h("GET /_fake/state", func(*http.Request) (any, error) { return s.State(), nil })

	h("PUT /_fake/orgs/{org}", s.change(func(r *http.Request) (any, error) {
		in := OrgInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Login = r.PathValue("org")
		o, err := s.applyOrg(in)
		if err != nil {
			return nil, err
		}
		return s.viewOrg(o, false), nil
	}))

	h("PUT /_fake/repos/{org}/{repo}", s.change(func(r *http.Request) (any, error) {
		in := RepoInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org, in.Name = r.PathValue("org"), r.PathValue("repo")
		rp, err := s.applyRepo(in)
		if err != nil {
			return nil, err
		}
		return s.viewRepo(rp, false), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}", s.change(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		s.deleteRepo(rp)
		return nil, nil
	}))
	h("POST /_fake/repos/{org}/{repo}/rename", s.change(func(r *http.Request) (any, error) {
		var in struct {
			Name string `json:"name"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		if err := s.renameRepo(rp, in.Name); err != nil {
			return nil, err
		}
		return s.viewRepo(rp, false), nil
	}))
	h("PUT /_fake/repos/{org}/{repo}/labels/{label}", s.change(func(r *http.Request) (any, error) {
		in := LabelInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Name = r.PathValue("label")
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		l, err := s.applyLabel(rp, in)
		if err != nil {
			return nil, err
		}
		return viewLabel(l), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/labels/{label}", s.change(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		return nil, s.deleteLabel(rp, r.PathValue("label"))
	}))
	h("PUT /_fake/repos/{org}/{repo}/discussion-categories/{slug}", s.change(func(r *http.Request) (any, error) {
		in := CategoryInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org, in.Repo, in.Slug = r.PathValue("org"), r.PathValue("repo"), r.PathValue("slug")
		c, err := s.applyCategory(in)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": c.id, "slug": c.slug, "name": c.name}, nil
	}))

	// Issues.
	issueIn := func(r *http.Request) (IssueInput, error) {
		in := IssueInput{}
		if err := decode(r, &in); err != nil {
			return in, err
		}
		in.Org, in.Repo = r.PathValue("org"), r.PathValue("repo")
		if n := r.PathValue("number"); n != "" {
			num, err := strconv.ParseInt(n, 10, 32)
			if err != nil {
				return in, fmt.Errorf("issue number %q: %w", n, err)
			}
			in.Number = int32(num)
		}
		return in, nil
	}
	applyIssue := func(mode applyMode) func(r *http.Request) (any, error) {
		return s.change(func(r *http.Request) (any, error) {
			in, err := issueIn(r)
			if err != nil {
				return nil, err
			}
			if mode == modeCreate && in.Title == nil {
				return nil, fmt.Errorf("title is required")
			}
			is, err := s.applyIssue(in, mode)
			if err != nil {
				return nil, err
			}
			return s.viewIssue(is), nil
		})
	}
	h("POST /_fake/repos/{org}/{repo}/issues", applyIssue(modeCreate))
	h("PUT /_fake/repos/{org}/{repo}/issues/{number}", applyIssue(modeUpsert))
	h("PATCH /_fake/repos/{org}/{repo}/issues/{number}", applyIssue(modeUpdate))
	h("GET /_fake/repos/{org}/{repo}/issues/{number}", s.read(func(r *http.Request) (any, error) {
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		return s.viewIssue(is), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/issues/{number}", s.change(func(r *http.Request) (any, error) {
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		s.deleteIssue(is)
		return nil, nil
	}))
	h("POST /_fake/repos/{org}/{repo}/issues/{number}/transfer", s.change(func(r *http.Request) (any, error) {
		var in struct {
			Org  string `json:"org"`
			Repo string `json:"repo"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		to, err := s.findRepo(cmpOr(in.Org, is.repo.org.login), in.Repo)
		if err != nil {
			return nil, err
		}
		if err := s.transferIssue(is, to); err != nil {
			return nil, err
		}
		return s.viewIssue(is), nil
	}))
	h("POST /_fake/repos/{org}/{repo}/issues/{number}/comments", s.change(func(r *http.Request) (any, error) {
		var in struct {
			Author string `json:"author"`
			Body   string `json:"body"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		s.commentOnIssue(is, in.Author, in.Body)
		return s.viewIssue(is), nil
	}))
	h("POST /_fake/repos/{org}/{repo}/issues/{number}/reactions", s.change(func(r *http.Request) (any, error) {
		var in struct {
			ReactionInput
			// Count adds that many reactions from Login-1, Login-2...
			Count int `json:"count,omitempty"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		add := []ReactionInput{in.ReactionInput}
		if in.Count > 0 {
			add = nil
			for i := range in.Count {
				add = append(add, ReactionInput{Login: fmt.Sprintf("%s-%d", cmpOr(in.Login, "fan"), i+1), Content: in.Content, At: in.At})
			}
		}
		is.reactions = append(is.reactions, s.reactions(add)...)
		return s.viewIssue(is), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/issues/{number}/reactions/{login}", s.change(func(r *http.Request) (any, error) {
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		content := strings.ToUpper(cmpOr(r.URL.Query().Get("content"), "THUMBS_UP"))
		n := len(is.reactions)
		is.reactions = slices.DeleteFunc(is.reactions, func(x reaction) bool { return x.login == r.PathValue("login") && x.content == content })
		if len(is.reactions) == n {
			return nil, notFoundf("%s has no %s reaction from %s", is.repo.fullName(), content, r.PathValue("login"))
		}
		return s.viewIssue(is), nil
	}))
	h("POST /_fake/repos/{org}/{repo}/issues/{number}/sub-issues", s.change(func(r *http.Request) (any, error) {
		var ref IssueRef
		if err := decode(r, &ref); err != nil {
			return nil, err
		}
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		ref.Org, ref.Repo = cmpOr(ref.Org, is.repo.org.login), cmpOr(ref.Repo, is.repo.name)
		subs := s.refs(is.subIssues)
		subs = append(subs, ref)
		if _, err := s.applyIssue(IssueInput{Org: is.repo.org.login, Repo: is.repo.name, Number: is.number, SubIssues: &subs}, modeUpdate); err != nil {
			return nil, err
		}
		return s.viewIssue(is), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/issues/{number}/sub-issues/{subOrg}/{subRepo}/{subNumber}", s.change(func(r *http.Request) (any, error) {
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		n, _ := strconv.Atoi(r.PathValue("subNumber"))
		gone := IssueRef{Org: r.PathValue("subOrg"), Repo: r.PathValue("subRepo"), Number: int32(n)}
		subs := slices.DeleteFunc(s.refs(is.subIssues), func(x IssueRef) bool {
			return strings.EqualFold(x.Org, gone.Org) && strings.EqualFold(x.Repo, gone.Repo) && x.Number == gone.Number
		})
		if _, err := s.applyIssue(IssueInput{Org: is.repo.org.login, Repo: is.repo.name, Number: is.number, SubIssues: &subs}, modeUpdate); err != nil {
			return nil, err
		}
		return s.viewIssue(is), nil
	}))
	h("POST /_fake/repos/{org}/{repo}/issues/{number}/closing-pull-requests", s.change(func(r *http.Request) (any, error) {
		var ref IssueRef
		if err := decode(r, &ref); err != nil {
			return nil, err
		}
		is, err := s.issueAt(r)
		if err != nil {
			return nil, err
		}
		ref.Org, ref.Repo = cmpOr(ref.Org, is.repo.org.login), cmpOr(ref.Repo, is.repo.name)
		pr, err := s.findPull(ref)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(is.closedBy, pr) {
			is.closedBy = append(is.closedBy, pr)
		}
		return s.viewIssue(is), nil
	}))

	h("PUT /_fake/repos/{org}/{repo}/pulls/{number}", s.change(func(r *http.Request) (any, error) {
		in := PullRequestInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org, in.Repo = r.PathValue("org"), r.PathValue("repo")
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			return nil, err
		}
		in.Number = int32(n)
		pr, err := s.applyPullRequest(in)
		if err != nil {
			return nil, err
		}
		return s.viewPull(pr), nil
	}))

	// Milestones.
	h("PUT /_fake/repos/{org}/{repo}/milestones/{number}", s.change(func(r *http.Request) (any, error) {
		in := MilestoneInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org, in.Repo = r.PathValue("org"), r.PathValue("repo")
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			return nil, err
		}
		in.Number = int32(n)
		m, err := s.applyMilestone(in, modeUpsert)
		if err != nil {
			return nil, err
		}
		return s.viewMilestone(m), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/milestones/{number}", s.change(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		n, _ := strconv.Atoi(r.PathValue("number"))
		m := rp.milestones[int32(n)]
		if m == nil {
			return nil, notFoundf("no milestone %d in %s", n, rp.fullName())
		}
		s.deleteMilestone(m)
		return nil, nil
	}))

	// Files on the default branch.
	h("PUT /_fake/repos/{org}/{repo}/files/{path...}", s.change(func(r *http.Request) (any, error) {
		in := FileInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		return viewFile(s.putFile(rp, r.PathValue("path"), in.Text)), nil
	}))
	h("GET /_fake/repos/{org}/{repo}/files/{path...}", s.read(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		f := rp.files[r.PathValue("path")]
		if f == nil {
			return nil, notFoundf("no file %s in %s", r.PathValue("path"), rp.fullName())
		}
		return viewFile(f), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/files/{path...}", s.change(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		delete(rp.files, r.PathValue("path"))
		return nil, nil
	}))

	// Discussions.
	h("PUT /_fake/repos/{org}/{repo}/discussions/{number}", s.change(func(r *http.Request) (any, error) {
		in := DiscussionInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org, in.Repo = r.PathValue("org"), r.PathValue("repo")
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			return nil, err
		}
		in.Number = int32(n)
		d, err := s.applyDiscussion(in, modeUpsert)
		if err != nil {
			return nil, err
		}
		return s.viewDiscussion(d), nil
	}))
	h("DELETE /_fake/repos/{org}/{repo}/discussions/{number}", s.change(func(r *http.Request) (any, error) {
		rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
		if err != nil {
			return nil, err
		}
		n, _ := strconv.Atoi(r.PathValue("number"))
		d := rp.discussions[int32(n)]
		if d == nil {
			return nil, notFoundf("no discussion %d in %s", n, rp.fullName())
		}
		s.deleteDiscussion(d)
		return nil, nil
	}))

	// Projects.
	h("PUT /_fake/orgs/{org}/projects/{number}", s.change(func(r *http.Request) (any, error) {
		in := ProjectInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org = r.PathValue("org")
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			return nil, err
		}
		in.Number = int32(n)
		p, err := s.applyProject(in)
		if err != nil {
			return nil, err
		}
		return s.viewProject(p), nil
	}))
	h("POST /_fake/orgs/{org}/projects/{number}/items", s.change(func(r *http.Request) (any, error) {
		in := ProjectItemInput{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Org = r.PathValue("org")
		n, err := strconv.Atoi(r.PathValue("number"))
		if err != nil {
			return nil, err
		}
		in.Project = int32(n)
		it, err := s.applyProjectItem(in)
		if err != nil {
			return nil, err
		}
		return s.viewItem(it), nil
	}))
	h("DELETE /_fake/orgs/{org}/projects/{number}/items/{item}", s.change(func(r *http.Request) (any, error) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		p, err := s.findProject(r.PathValue("org"), int32(n))
		if err != nil {
			return nil, err
		}
		return nil, s.deleteProjectItem(p, r.PathValue("item"))
	}))

	// Logs.
	h("GET /_fake/writes", s.read(func(r *http.Request) (any, error) {
		op := r.URL.Query().Get("op")
		out := []Write{}
		for _, w := range s.writes {
			if op == "" || w.Op == op {
				out = append(out, w)
			}
		}
		return out, nil
	}))
	h("DELETE /_fake/writes", s.read(func(*http.Request) (any, error) { s.writes = nil; return nil, nil }))
	h("GET /_fake/requests", s.read(func(*http.Request) (any, error) { return append([]Request{}, s.requests...), nil }))
	h("DELETE /_fake/requests", s.read(func(*http.Request) (any, error) { s.requests = nil; return nil, nil }))

	// Webhooks.
	h("GET /_fake/webhooks", s.read(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		out := []*Delivery{}
		for _, d := range s.deliveries {
			if match(q.Get("event"), d.Event) && match(q.Get("action"), d.Action) && match(q.Get("status"), d.Status) &&
				match(q.Get("repo"), d.Repo) && match(q.Get("org"), d.Org) {
				c := *d
				out = append(out, &c)
			}
		}
		return out, nil
	}))
	h("DELETE /_fake/webhooks", s.read(func(*http.Request) (any, error) { s.deliveries = nil; return nil, nil }))
	h("POST /_fake/webhooks/flush", func(r *http.Request) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		return nil, s.Flush(ctx)
	})
	h("GET /_fake/webhooks/config", s.read(func(*http.Request) (any, error) { return s.webhookConfig(), nil }))
	h("PUT /_fake/webhooks/config", s.read(func(r *http.Request) (any, error) {
		var in struct {
			URL     *string `json:"url"`
			Secret  *string `json:"secret"`
			Enabled *bool   `json:"enabled"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.URL != nil {
			s.webhookURL = *in.URL
		}
		if in.Secret != nil {
			s.webhookSecret = *in.Secret
		}
		if in.Enabled != nil {
			s.webhooksEnabled = *in.Enabled
		}
		return s.webhookConfig(), nil
	}))
	h("POST /_fake/webhooks/{id}/redeliver", s.read(func(r *http.Request) (any, error) {
		for _, d := range s.deliveries {
			if d.ID == r.PathValue("id") {
				if err := s.redeliver(d); err != nil {
					return nil, err
				}
				c := *d
				return &c, nil
			}
		}
		return nil, notFoundf("no delivery %s", r.PathValue("id"))
	}))
	h("POST /_fake/webhooks/send", s.read(func(r *http.Request) (any, error) {
		var in SendInput
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		d, err := s.send(in)
		if err != nil {
			return nil, err
		}
		c := *d
		return &c, nil
	}))

	// Failures and tokens.
	h("GET /_fake/failures", s.read(func(*http.Request) (any, error) {
		out := []Failure{}
		for _, f := range s.failures {
			out = append(out, *f)
		}
		return out, nil
	}))
	h("POST /_fake/failures", func(r *http.Request) (any, error) {
		var f Failure
		if err := decode(r, &f); err != nil {
			return nil, err
		}
		return s.AddFailure(f)
	})
	h("DELETE /_fake/failures", s.read(func(*http.Request) (any, error) { s.failures = nil; return nil, nil }))
	h("DELETE /_fake/failures/{id}", s.read(func(r *http.Request) (any, error) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		n := len(s.failures)
		s.failures = slices.DeleteFunc(s.failures, func(f *Failure) bool { return f.ID == id })
		if len(s.failures) == n {
			return nil, notFoundf("no failure %d", id)
		}
		return nil, nil
	}))
	h("POST /_fake/tokens/revoke", func(*http.Request) (any, error) { s.RevokeTokens(); return nil, nil })
}

func match(want, got string) bool { return want == "" || strings.EqualFold(want, got) }

// change runs fn holding the lock, quietly when the request has
// ?webhooks=false.
func (s *Server) change(fn func(r *http.Request) (any, error)) func(r *http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if q := r.URL.Query().Get("webhooks"); q == "false" || q == "0" {
			s.quiet = true
			defer func() { s.quiet = false }()
		}
		return fn(r)
	}
}

// read runs fn holding the lock.
func (s *Server) read(fn func(r *http.Request) (any, error)) func(r *http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return fn(r)
	}
}

// decode reads a JSON body, failing on fields the input doesn't have. An
// empty body is an empty object.
func decode(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decoding the body: %w", err)
	}
	return nil
}

func (s *Server) issueAt(r *http.Request) (*issue, error) {
	n, err := strconv.ParseInt(r.PathValue("number"), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("issue number %q: %w", r.PathValue("number"), err)
	}
	rp, err := s.findRepo(r.PathValue("org"), r.PathValue("repo"))
	if err != nil {
		return nil, err
	}
	is := rp.issues[int32(n)]
	if is == nil {
		return nil, notFoundf("no issue %s#%d", rp.fullName(), n)
	}
	return is, nil
}

func (s *Server) refs(list []*issue) []IssueRef {
	out := make([]IssueRef, 0, len(list))
	for _, is := range list {
		out = append(out, IssueRef{Org: is.repo.org.login, Repo: is.repo.name, Number: is.number})
	}
	return out
}

func (s *Server) webhookConfig() map[string]any {
	return map[string]any{"url": s.webhookURL, "enabled": s.webhooksEnabled, "secretSet": s.webhookSecret != ""}
}

// SendInput sends a webhook on demand: either one the fake builds for an
// item (Event, Action and the item's Org, Repo and Number), or Payload as
// it is, with Installation filled in if it has none.
type SendInput struct {
	Event  string `json:"event"`
	Action string `json:"action,omitempty"`
	Org    string `json:"org,omitempty"`
	Repo   string `json:"repo,omitempty"`
	Number int32  `json:"number,omitempty"`
	// Payload is sent as it is, except that "action" and "installation"
	// are added when missing.
	Payload map[string]any `json:"payload,omitempty"`
	// Installation overrides the payload's installation ID.
	Installation int64 `json:"installation,omitempty"`
}

// send builds and queues a webhook. Webhooks being disabled doesn't stop
// it, but it needs a URL.
func (s *Server) send(in SendInput) (*Delivery, error) {
	if in.Event == "" {
		return nil, fmt.Errorf("event is required")
	}
	o := s.org(in.Org)
	if in.Payload != nil {
		p := maps.Clone(in.Payload)
		if _, ok := p["action"]; !ok && in.Action != "" {
			p["action"] = in.Action
		}
		inst := in.Installation
		if inst == 0 && o != nil {
			inst = o.installationID
		}
		if _, ok := p["installation"]; !ok && inst != 0 {
			p["installation"] = map[string]any{"id": inst}
		}
		body, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		d := &Delivery{ID: newUUID(), Event: in.Event, Action: in.Action, InstallationID: inst, Org: in.Org, Repo: in.Repo, Number: in.Number, Payload: body, CreatedAt: s.now()}
		s.lastSeq++
		d.Seq = s.lastSeq
		s.deliveries = appendCapped(s.deliveries, d, 5000)
		return d, s.redeliver(d)
	}
	if o == nil {
		return nil, notFoundf("no org %q", in.Org)
	}
	var r *repo
	if in.Repo != "" {
		var err error
		if r, err = s.findRepo(in.Org, in.Repo); err != nil {
			return nil, err
		}
	}
	var fields map[string]any
	switch in.Event {
	case "issues", "issue_comment":
		if r == nil || r.issues[in.Number] == nil {
			return nil, notFoundf("no issue %s/%s#%d", in.Org, in.Repo, in.Number)
		}
		is := r.issues[in.Number]
		fields = map[string]any{"issue": s.issuePayload(is)}
		if is.milestone != nil && in.Event == "issues" {
			fields["milestone"] = s.milestonePayload(is.milestone)
		}
		if in.Event == "issue_comment" {
			fields["comment"] = map[string]any{"body": "", "user": s.userPayload("octocat", false)}
		}
	case "milestone":
		if r == nil || r.milestones[in.Number] == nil {
			return nil, notFoundf("no milestone %s/%s %d", in.Org, in.Repo, in.Number)
		}
		fields = map[string]any{"milestone": s.milestonePayload(r.milestones[in.Number])}
	case "discussion":
		if r == nil || r.discussions[in.Number] == nil {
			return nil, notFoundf("no discussion %s/%s#%d", in.Org, in.Repo, in.Number)
		}
		fields = map[string]any{"discussion": s.discussionPayload(r.discussions[in.Number])}
	case "sub_issues":
		if r == nil || r.issues[in.Number] == nil {
			return nil, notFoundf("no issue %s/%s#%d", in.Org, in.Repo, in.Number)
		}
		is := r.issues[in.Number]
		fields = map[string]any{"parent_issue": s.issuePayload(is), "parent_issue_repo": s.repoPayload(r)}
	case "repository", "label":
		if r == nil {
			return nil, fmt.Errorf("repo is required")
		}
	default:
		return nil, fmt.Errorf("the fake can't build a %q payload; send one in payload", in.Event)
	}
	saved := s.webhooksEnabled
	s.webhooksEnabled = true
	d := s.emit(in.Event, in.Action, o, r, in.Number, fields)
	s.webhooksEnabled = saved
	if d.Status == DeliverySkipped {
		return d, fmt.Errorf("the app isn't installed on %s", o.login)
	}
	if d.Status == DeliveryDisabled {
		return d, fmt.Errorf("no webhook URL is set")
	}
	return d, nil
}

// --- views: what the control API returns ---

// State returns everything in the fake, as GET /_fake/state does.
func (s *Server) State() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	orgs := []any{}
	for _, o := range s.sortedOrgs() {
		orgs = append(orgs, s.viewOrg(o, true))
	}
	return map[string]any{"orgs": orgs}
}

func (s *Server) viewOrg(o *org, deep bool) map[string]any {
	types := []any{}
	for _, t := range o.issueTypes {
		types = append(types, map[string]any{"id": t.id, "name": t.name})
	}
	v := map[string]any{"id": o.id, "login": o.login, "installationId": o.installationID, "issueTypes": types}
	if deep {
		repos, projects := []any{}, []any{}
		for _, r := range sortedRepos(o) {
			repos = append(repos, s.viewRepo(r, true))
		}
		for _, p := range sortedProjects(o) {
			projects = append(projects, s.viewProject(p))
		}
		v["repos"], v["projects"] = repos, projects
	}
	return v
}

func viewLabel(l *label) map[string]any {
	return map[string]any{"id": l.id, "name": l.name, "color": l.color, "description": l.description}
}

func (s *Server) viewRepo(r *repo, deep bool) map[string]any {
	labels, cats := []any{}, []any{}
	for _, l := range r.labels {
		labels = append(labels, viewLabel(l))
	}
	for _, c := range r.categories {
		cats = append(cats, map[string]any{"id": c.id, "slug": c.slug, "name": c.name})
	}
	types := []any{}
	for _, t := range r.types() {
		types = append(types, map[string]any{"id": t.id, "name": t.name})
	}
	v := map[string]any{
		"id": r.id, "org": r.org.login, "name": r.name, "visibility": r.visibility, "archived": r.archived,
		"labels": labels, "issueTypes": types, "discussionCategories": cats,
	}
	if deep {
		issues, pulls, ms, ds := []any{}, []any{}, []any{}, []any{}
		for _, is := range r.sortedIssues() {
			issues = append(issues, s.viewIssue(is))
		}
		for _, n := range slices.Sorted(maps.Keys(r.pulls)) {
			pulls = append(pulls, s.viewPull(r.pulls[n]))
		}
		for _, n := range slices.Sorted(maps.Keys(r.milestones)) {
			ms = append(ms, s.viewMilestone(r.milestones[n]))
		}
		for _, n := range slices.Sorted(maps.Keys(r.discussions)) {
			ds = append(ds, s.viewDiscussion(r.discussions[n]))
		}
		v["issues"], v["pullRequests"], v["milestones"], v["discussions"] = issues, pulls, ms, ds
	}
	return v
}

func viewReactions(rs []reaction) []any {
	out := []any{}
	for _, r := range rs {
		out = append(out, map[string]any{"login": r.login, "content": r.content, "at": r.at})
	}
	return out
}

func thumbsUp(rs []reaction) int {
	n := 0
	for _, r := range rs {
		if r.content == "THUMBS_UP" {
			n++
		}
	}
	return n
}

func (s *Server) viewIssue(is *issue) map[string]any {
	ref := func(x *issue) string { return fmt.Sprintf("%s#%d", x.repo.fullName(), x.number) }
	subs, prs := []any{}, []any{}
	for _, c := range is.subIssues {
		subs = append(subs, ref(c))
	}
	for _, pr := range is.closedBy {
		prs = append(prs, fmt.Sprintf("%s#%d", pr.repo.fullName(), pr.number))
	}
	v := map[string]any{
		"id": is.id, "org": is.repo.org.login, "repo": is.repo.name, "number": is.number, "url": is.url(s.opts.HTMLBaseURL),
		"title": is.title, "body": is.body, "state": is.state, "stateReason": is.stateReason, "labels": append([]string{}, is.labels...),
		"author": is.author, "authorBot": is.authorBot, "createdAt": is.createdAt, "updatedAt": is.updatedAt, "closedAt": is.closedAt,
		"reactions": viewReactions(is.reactions), "thumbsUp": thumbsUp(is.reactions), "subIssues": subs, "closingPullRequests": prs,
		"comments": is.comments, "searchHidden": is.searchHidden, "type": nil, "milestone": nil, "parent": nil,
	}
	if is.typ != nil {
		v["type"] = is.typ.name
	}
	if is.milestone != nil {
		v["milestone"] = is.milestone.number
	}
	if is.parent != nil {
		v["parent"] = ref(is.parent)
	}
	items := []any{}
	for _, it := range s.projectItemsOf(is) {
		items = append(items, s.viewItem(it))
	}
	v["projectItems"] = items
	return v
}

func (s *Server) viewPull(pr *pullRequest) map[string]any {
	return map[string]any{"id": pr.id, "org": pr.repo.org.login, "repo": pr.repo.name, "number": pr.number, "title": pr.title, "state": pr.state}
}

func (s *Server) viewMilestone(m *milestone) map[string]any {
	issues := []int32{}
	for _, is := range m.issues() {
		issues = append(issues, is.number)
	}
	return map[string]any{
		"id": m.id, "org": m.repo.org.login, "repo": m.repo.name, "number": m.number, "title": m.title, "description": m.description,
		"state": m.state, "dueOn": m.dueOn, "createdAt": m.createdAt, "updatedAt": m.updatedAt, "issues": issues,
	}
}

func (s *Server) viewDiscussion(d *discussion) map[string]any {
	v := map[string]any{
		"id": d.id, "org": d.repo.org.login, "repo": d.repo.name, "number": d.number, "title": d.title, "body": d.body,
		"labels": append([]string{}, d.labels...), "reactions": viewReactions(d.reactions), "thumbsUp": thumbsUp(d.reactions),
		"createdAt": d.createdAt, "updatedAt": d.updatedAt, "publishedAt": d.publishedAt, "category": nil,
	}
	if d.category != nil {
		v["category"] = d.category.slug
	}
	return v
}

func (s *Server) viewProject(p *project) map[string]any {
	fields, items := []any{}, []any{}
	for _, f := range p.fields {
		opts := []any{}
		for _, o := range f.options {
			opts = append(opts, map[string]any{"id": o.id, "name": o.name})
		}
		fields = append(fields, map[string]any{"id": f.id, "name": f.name, "dataType": f.dataType, "options": opts})
	}
	for _, it := range p.items {
		items = append(items, s.viewItem(it))
	}
	return map[string]any{"id": p.id, "org": p.owner.login, "number": p.number, "title": p.title, "closed": p.closed, "fields": fields, "items": items}
}

func (s *Server) viewItem(it *projectItem) map[string]any {
	vals := map[string]any{}
	for _, f := range it.project.fields {
		fv := it.value(f)
		if fv == nil || f.dataType == "TITLE" {
			continue
		}
		if o, ok := fv.value.(*fieldOption); ok {
			vals[f.name] = o.name
		} else {
			vals[f.name] = fv.value
		}
	}
	return map[string]any{
		"id": it.id, "project": fmt.Sprintf("%s/%d", it.project.owner.login, it.project.number), "projectId": it.project.id,
		"issue": fmt.Sprintf("%s#%d", it.content.repo.fullName(), it.content.number), "issueId": it.content.id,
		"archived": it.archived, "values": vals, "updatedAt": it.updatedAt,
	}
}

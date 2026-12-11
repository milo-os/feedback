package fakegithub

import (
	"fmt"
	"strings"
	"time"
)

// The GraphQL mutations feedback-sync's write-back makes. Each is logged as
// a Write.

// Write is one write made through GraphQL, as GET /_fake/writes lists them.
type Write struct {
	At time.Time `json:"at"`
	// Op is the mutation: createIssue, addProjectV2ItemById or
	// updateProjectV2ItemFieldValue.
	Op             string `json:"op"`
	InstallationID int64  `json:"installationID"`
	// Repo is "org/repo", and Number and IssueID the issue's.
	Repo      string   `json:"repo,omitempty"`
	Number    int32    `json:"number,omitempty"`
	IssueID   string   `json:"issueID,omitempty"`
	Title     string   `json:"title,omitempty"`
	Body      string   `json:"body,omitempty"`
	IssueType string   `json:"issueType,omitempty"`
	Labels    []string `json:"labels,omitempty"`
	// Project is "org/number".
	Project   string `json:"project,omitempty"`
	ProjectID string `json:"projectID,omitempty"`
	ItemID    string `json:"itemID,omitempty"`
	// Field is the field's name, and Value what it was set to.
	Field   string `json:"field,omitempty"`
	FieldID string `json:"fieldID,omitempty"`
	Value   any    `json:"value,omitempty"`
	// Existing is set when addProjectV2ItemById returned an item that was
	// already there.
	Existing bool `json:"existing,omitempty"`
}

func (s *Server) logWrite(w Write) {
	w.At = s.now()
	s.writes = appendCapped(s.writes, w, 5000)
}

func mutationFields() map[string]fieldDef {
	return map[string]fieldDef{
		"createIssue": fn(func(ex *executor, _ mutationRoot, a args) (any, error) {
			return ex.createIssue(a.obj("input"))
		}, "input"),
		"addProjectV2ItemById": fn(func(ex *executor, _ mutationRoot, a args) (any, error) {
			return ex.addProjectItem(a.obj("input"))
		}, "input"),
		"updateProjectV2ItemFieldValue": fn(func(ex *executor, _ mutationRoot, a args) (any, error) {
			return ex.updateProjectItem(a.obj("input"))
		}, "input"),
	}
}

// checkInput fails on input fields the fake doesn't model.
func checkInput(name string, in args, known ...string) error {
	for k := range in {
		found := false
		for _, n := range known {
			if n == k {
				found = true
			}
		}
		if !found {
			return invalid(nil, "%s input field '%s' isn't supported by the fake GitHub", name, k)
		}
	}
	return nil
}

func unprocessable(format string, a ...any) *fieldError {
	return &fieldError{typ: "UNPROCESSABLE", msg: fmt.Sprintf(format, a...)}
}

func (ex *executor) createIssue(in args) (any, error) {
	if err := checkInput("CreateIssueInput", in, "repositoryId", "title", "body", "issueTypeId", "labelIds", "milestoneId", "clientMutationId"); err != nil {
		return nil, err
	}
	s := ex.s
	r, ok := s.nodeIndex[in.str("repositoryId")].(*repo)
	if !ok || !ex.viewer.canSee(r) {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", in.str("repositoryId"))
	}
	if !ex.viewer.canWrite(r) {
		return nil, forbidden()
	}
	if strings.TrimSpace(in.str("title")) == "" {
		return nil, unprocessable("Title can't be blank")
	}
	spec := IssueInput{Org: r.org.login, Repo: r.name, Title: ptr(in.str("title")), Body: ptr(in.str("body")), Author: s.botLogin(), AuthorBot: true}
	if id := in.str("issueTypeId"); id != "" {
		t, ok := s.nodeIndex[id].(*issueType)
		if !ok || !containsType(r.types(), t) {
			return nil, notFound("Could not resolve to an IssueType with the global id of '%s'", id)
		}
		spec.Type = ptr(t.name)
	}
	var labels []string
	for _, id := range in.strs("labelIds") {
		l, ok := s.nodeIndex[id].(*label)
		if !ok || r.label(l.name) != l {
			return nil, notFound("Could not resolve to a Label with the global id of '%s'", id)
		}
		labels = append(labels, l.name)
	}
	if labels != nil {
		spec.Labels = &labels
	}
	if id := in.str("milestoneId"); id != "" {
		m, ok := s.nodeIndex[id].(*milestone)
		if !ok || m.repo != r {
			return nil, notFound("Could not resolve to a Milestone with the global id of '%s'", id)
		}
		spec.Milestone = ptr(m.number)
	}
	is, err := s.applyIssue(spec, modeCreate)
	if err != nil {
		return nil, unprocessable("%v", err)
	}
	w := Write{Op: "createIssue", InstallationID: ex.viewer.installationID, Repo: r.fullName(), Number: is.number, IssueID: is.id, Title: is.title, Body: is.body, Labels: is.labels}
	if is.typ != nil {
		w.IssueType = is.typ.name
	}
	s.logWrite(w)
	return &mutationPayload{typ: "CreateIssuePayload", issue: is, clientMutationID: in.str("clientMutationId")}, nil
}

func containsType(list []*issueType, t *issueType) bool {
	for _, x := range list {
		if x == t {
			return true
		}
	}
	return false
}

// project finds a project by node ID for a mutation.
func (ex *executor) project(id string) (*project, error) {
	p, ok := ex.s.nodeIndex[id].(*project)
	if !ok {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", id)
	}
	if !ex.viewer.canSeeProject(p) {
		return nil, forbidden()
	}
	return p, nil
}

func (ex *executor) addProjectItem(in args) (any, error) {
	if err := checkInput("AddProjectV2ItemByIdInput", in, "projectId", "contentId", "clientMutationId"); err != nil {
		return nil, err
	}
	s := ex.s
	p, err := ex.project(in.str("projectId"))
	if err != nil {
		return nil, err
	}
	is, ok := s.nodeIndex[in.str("contentId")].(*issue)
	if !ok || !ex.viewer.canSee(is.repo) {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", in.str("contentId"))
	}
	it := p.itemFor(is)
	existing := it != nil
	if !existing {
		it = s.addItem(p, is, "")
	}
	s.logWrite(Write{
		Op: "addProjectV2ItemById", InstallationID: ex.viewer.installationID, Repo: is.repo.fullName(), Number: is.number, IssueID: is.id,
		Project: fmt.Sprintf("%s/%d", p.owner.login, p.number), ProjectID: p.id, ItemID: it.id, Existing: existing,
	})
	return &mutationPayload{typ: "AddProjectV2ItemByIdPayload", item: it, clientMutationID: in.str("clientMutationId")}, nil
}

func (ex *executor) updateProjectItem(in args) (any, error) {
	if err := checkInput("UpdateProjectV2ItemFieldValueInput", in, "projectId", "itemId", "fieldId", "value", "clientMutationId"); err != nil {
		return nil, err
	}
	s := ex.s
	p, err := ex.project(in.str("projectId"))
	if err != nil {
		return nil, err
	}
	it, ok := s.nodeIndex[in.str("itemId")].(*projectItem)
	if !ok || it.project != p {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", in.str("itemId"))
	}
	f := p.fieldByID(in.str("fieldId"))
	if f == nil {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", in.str("fieldId"))
	}
	v := in.obj("value")
	if err := checkInput("ProjectV2FieldValue", v, "number", "text", "singleSelectOptionId", "date", "iterationId"); err != nil {
		return nil, err
	}
	var value any
	switch f.dataType {
	case "NUMBER":
		n, ok := toFloat(v["number"])
		if !ok {
			return nil, unprocessable("The field %s needs a number value", f.name)
		}
		value = n
	case "SINGLE_SELECT":
		o := f.option(v.str("singleSelectOptionId"))
		if o == nil || o.id != v.str("singleSelectOptionId") {
			return nil, unprocessable("The single select option Id does not belong to the field")
		}
		value = o.id
	case "TEXT":
		value = v.str("text")
	case "DATE":
		value = v.str("date")
	default:
		return nil, unprocessable("The field %s can't be updated", f.name)
	}
	s.setItemValue(it, f, value)
	s.logWrite(Write{
		Op: "updateProjectV2ItemFieldValue", InstallationID: ex.viewer.installationID, Repo: it.content.repo.fullName(), Number: it.content.number,
		IssueID: it.content.id, Project: fmt.Sprintf("%s/%d", p.owner.login, p.number), ProjectID: p.id, ItemID: it.id,
		Field: f.name, FieldID: f.id, Value: value,
	})
	return &mutationPayload{typ: "UpdateProjectV2ItemFieldValuePayload", item: it, clientMutationID: in.str("clientMutationId")}, nil
}

func ptr[T any](v T) *T { return &v }

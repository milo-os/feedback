package fakegithub

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
)

// The fields the fake answers, by GraphQL type. Each names the arguments
// it takes; anything else fails the request.

type fieldDef struct {
	args []string
	// nonNull fields null the object holding them when they fail, as
	// GitHub's non-null fields do.
	nonNull bool
	resolve func(ex *executor, obj any, a args) (any, error)
}

// fn is a field resolved by a function of the object, the executor and
// the arguments.
func fn[T any](resolve func(ex *executor, o T, a args) (any, error), argNames ...string) fieldDef {
	return fieldDef{args: argNames, resolve: func(ex *executor, obj any, a args) (any, error) { return resolve(ex, obj.(T), a) }}
}

// val is a field that is a plain function of the object.
func val[T any](get func(o T) any) fieldDef {
	return fieldDef{resolve: func(_ *executor, obj any, _ args) (any, error) { return get(obj.(T)), nil }}
}

func nonNull(f fieldDef) fieldDef { f.nonNull = true; return f }

// Objects that aren't model types.
type (
	actor struct {
		login string
		bot   bool
	}
	fieldValue struct {
		typ   string
		item  *projectItem
		field *projectField
		value any
	}
	subIssuesSummary struct{ total, completed int }
	reactionNode     struct {
		r     reaction
		owner string
		i     int
	}
	rateLimitInfo struct {
		limit, remaining, used int
		resetAt                time.Time
	}
	searchResult struct {
		*connection
	}
	mutationPayload struct {
		typ              string
		issue            *issue
		item             *projectItem
		clientMutationID string
	}
)

// typeOf is the GraphQL type of a resolved object, or "" for a scalar.
func typeOf(v any) string {
	switch x := v.(type) {
	case queryRoot:
		return "Query"
	case mutationRoot:
		return "Mutation"
	case *org:
		return "Organization"
	case *actor:
		if x.bot {
			return "Bot"
		}
		return "User"
	case *repo:
		return "Repository"
	case *issue:
		return "Issue"
	case *pullRequest:
		return "PullRequest"
	case *label:
		return "Label"
	case *issueType:
		return "IssueType"
	case *project:
		return "ProjectV2"
	case *projectItem:
		return "ProjectV2Item"
	case *projectField:
		if x.dataType == "SINGLE_SELECT" {
			return "ProjectV2SingleSelectField"
		}
		return "ProjectV2Field"
	case *fieldOption:
		return "ProjectV2SingleSelectFieldOption"
	case *fieldValue:
		return x.typ
	case *milestone:
		return "Milestone"
	case *discussion:
		return "Discussion"
	case *discussionCategory:
		return "DiscussionCategory"
	case *repoFile:
		return "Blob"
	case *gitRef:
		return "Ref"
	case *gitCommit:
		return "Commit"
	case *reactionNode:
		return "Reaction"
	case *subIssuesSummary:
		return "SubIssuesSummary"
	case *rateLimitInfo:
		return "RateLimit"
	case *searchResult:
		return "SearchResultItemConnection"
	case *connection:
		return x.typ
	case *edge:
		return x.typ
	case *pageInfo:
		return "PageInfo"
	case *mutationPayload:
		return x.typ
	}
	return ""
}

// abstract are GitHub's interfaces and unions, with the types the fake has
// that belong to them.
var abstract = map[string][]string{
	"Node": {"Organization", "User", "Bot", "Repository", "Issue", "PullRequest", "Label", "IssueType", "ProjectV2", "ProjectV2Item",
		"ProjectV2Field", "ProjectV2SingleSelectField", "Milestone", "Discussion", "DiscussionCategory", "Reaction"},
	"Actor":                         {"User", "Bot", "Organization"},
	"RepositoryOwner":               {"User", "Organization"},
	"ProjectV2Owner":                {"User", "Organization"},
	"ProjectOwner":                  {"User", "Organization"},
	"SearchResultItem":              {"Issue", "PullRequest", "Repository", "Discussion", "User", "Organization"},
	"ProjectV2ItemContent":          {"Issue", "PullRequest"},
	"ProjectV2ItemFieldValue":       {"ProjectV2ItemFieldSingleSelectValue", "ProjectV2ItemFieldNumberValue", "ProjectV2ItemFieldTextValue", "ProjectV2ItemFieldDateValue"},
	"ProjectV2ItemFieldValueCommon": {"ProjectV2ItemFieldSingleSelectValue", "ProjectV2ItemFieldNumberValue", "ProjectV2ItemFieldTextValue", "ProjectV2ItemFieldDateValue"},
	"ProjectV2FieldConfiguration":   {"ProjectV2Field", "ProjectV2SingleSelectField"},
	"ProjectV2FieldCommon":          {"ProjectV2Field", "ProjectV2SingleSelectField"},
	"Closable":                      {"Issue", "PullRequest", "Milestone", "ProjectV2", "Discussion"},
	"Labelable":                     {"Issue", "PullRequest", "Discussion"},
	"Reactable":                     {"Issue", "PullRequest", "Discussion"},
	"Comment":                       {"Issue", "PullRequest", "Discussion"},
	"Assignable":                    {"Issue", "PullRequest"},
	"Lockable":                      {"Issue", "PullRequest", "Discussion"},
	"Updatable":                     {"Issue", "PullRequest", "Discussion", "ProjectV2"},
	"RepositoryNode":                {"Issue", "PullRequest", "Discussion", "Milestone"},
	"UniformResourceLocatable":      {"Issue", "PullRequest", "Repository", "Milestone", "Organization", "User", "Bot", "Discussion"},
	"IssueOrPullRequest":            {"Issue", "PullRequest"},
	"GitObject":                     {"Blob", "Commit"},
}

// typeMatches reports whether an object of type typ meets a fragment's type
// condition.
func typeMatches(typ, cond string, pos *ast.Position) (bool, error) {
	if typ == cond {
		return true, nil
	}
	if members, ok := abstract[cond]; ok {
		return slices.Contains(members, typ), nil
	}
	if _, ok := schema[cond]; ok {
		return false, nil
	}
	return false, invalid(pos, "No such type %s, so it can't be a fragment condition (the fake GitHub doesn't model it)", cond)
}

var schema map[string]map[string]fieldDef

func init() {
	conn := func() map[string]fieldDef {
		return map[string]fieldDef{
			"totalCount": val(func(c *connection) any { return c.total }),
			"nodes":      fn(func(_ *executor, c *connection, _ args) (any, error) { return c.nodes() }),
			"edges":      fn(func(_ *executor, c *connection, _ args) (any, error) { return c.edges() }),
			"pageInfo":   val(func(c *connection) any { return c.pageInfo() }),
		}
	}
	edgeFields := map[string]fieldDef{
		"node":   val(func(e *edge) any { return e.node }),
		"cursor": val(func(e *edge) any { return e.cursor }),
	}
	schema = map[string]map[string]fieldDef{
		"Query":                      queryFields(),
		"Mutation":                   mutationFields(),
		"Repository":                 repositoryFields(),
		"Organization":               orgFields(),
		"User":                       actorFields(),
		"Bot":                        actorFields(),
		"Issue":                      issueFields(),
		"PullRequest":                pullRequestFields(),
		"ProjectV2":                  projectFields(),
		"ProjectV2Item":              projectItemFields(),
		"ProjectV2Field":             projectFieldFields(false),
		"ProjectV2SingleSelectField": projectFieldFields(true),
		"ProjectV2SingleSelectFieldOption": {
			"id":   val(func(o *fieldOption) any { return o.id }),
			"name": val(func(o *fieldOption) any { return o.name }),
		},
		"ProjectV2ItemFieldSingleSelectValue": fieldValueFields("name", "optionId"),
		"ProjectV2ItemFieldNumberValue":       fieldValueFields("number"),
		"ProjectV2ItemFieldTextValue":         fieldValueFields("text"),
		"ProjectV2ItemFieldDateValue":         fieldValueFields("date"),
		"Milestone":                           milestoneFields(),
		"Discussion":                          discussionFields(),
		"Blob": {
			"oid":         val(func(f *repoFile) any { return f.oid }),
			"text":        val(func(f *repoFile) any { return f.text }),
			"byteSize":    val(func(f *repoFile) any { return len(f.text) }),
			"isBinary":    val(func(f *repoFile) any { return strings.ContainsRune(f.text, 0) }),
			"isTruncated": val(func(*repoFile) any { return false }),
		},
		"Ref": {
			"name":   val(func(*gitRef) any { return defaultBranch }),
			"prefix": val(func(*gitRef) any { return "refs/heads/" }),
			"target": val(func(g *gitRef) any { return g.repo.head() }),
		},
		"Commit": {
			"oid":           val(func(c *gitCommit) any { return c.oid }),
			"committedDate": val(func(c *gitCommit) any { return c.committedAt }),
			"history": fn(func(_ *executor, c *gitCommit, a args) (any, error) {
				var list []any
				if path := a.str("path"); path == "" {
					list = append(list, c)
				} else if f := c.repo.files[path]; f != nil {
					list = append(list, &gitCommit{repo: c.repo, oid: f.commit, committedAt: f.committedAt})
				}
				return paginate("CommitHistoryConnection", "history", list, a)
			}, "first", "after", "last", "before", "path", "since", "until", "author"),
		},
		"DiscussionCategory": {
			"id":          val(func(c *discussionCategory) any { return c.id }),
			"name":        val(func(c *discussionCategory) any { return c.name }),
			"slug":        val(func(c *discussionCategory) any { return c.slug }),
			"description": val(func(c *discussionCategory) any { return c.description }),
		},
		"Label": {
			"id":          val(func(l *label) any { return l.id }),
			"name":        val(func(l *label) any { return l.name }),
			"color":       val(func(l *label) any { return l.color }),
			"description": val(func(l *label) any { return nilIfEmpty(l.description) }),
		},
		"IssueType": {
			"id":          val(func(t *issueType) any { return t.id }),
			"name":        val(func(t *issueType) any { return t.name }),
			"description": val(func(t *issueType) any { return nilIfEmpty(t.description) }),
			"color":       val(func(t *issueType) any { return cmpOr(t.color, "GRAY") }),
			"isEnabled":   val(func(*issueType) any { return true }),
		},
		"Reaction": {
			"id":        val(func(r *reactionNode) any { return fmt.Sprintf("REA_fake%s_%d", r.owner, r.i) }),
			"content":   val(func(r *reactionNode) any { return r.r.content }),
			"createdAt": val(func(r *reactionNode) any { return r.r.at }),
			"user": val(func(r *reactionNode) any {
				if r.r.login == "" {
					return nil
				}
				return &actor{login: r.r.login, bot: strings.HasSuffix(r.r.login, "[bot]")}
			}),
		},
		"SubIssuesSummary": {
			"total":     val(func(s *subIssuesSummary) any { return s.total }),
			"completed": val(func(s *subIssuesSummary) any { return s.completed }),
			"percentCompleted": val(func(s *subIssuesSummary) any {
				if s.total == 0 {
					return 0
				}
				return s.completed * 100 / s.total
			}),
		},
		"RateLimit": {
			"limit":     val(func(r *rateLimitInfo) any { return r.limit }),
			"cost":      val(func(*rateLimitInfo) any { return 1 }),
			"remaining": val(func(r *rateLimitInfo) any { return r.remaining }),
			"used":      val(func(r *rateLimitInfo) any { return r.used }),
			"resetAt":   val(func(r *rateLimitInfo) any { return r.resetAt }),
			"nodeCount": val(func(*rateLimitInfo) any { return 1 }),
		},
		"PageInfo": {
			"hasNextPage":     val(func(p *pageInfo) any { return p.hasNext }),
			"hasPreviousPage": val(func(p *pageInfo) any { return p.hasPrev }),
			"startCursor":     val(func(p *pageInfo) any { return p.startCursor }),
			"endCursor":       val(func(p *pageInfo) any { return p.endCursor }),
		},
		"SearchResultItemConnection": {
			"issueCount":      val(func(c *searchResult) any { return c.total }),
			"discussionCount": val(func(*searchResult) any { return 0 }),
			"repositoryCount": val(func(*searchResult) any { return 0 }),
			"userCount":       val(func(*searchResult) any { return 0 }),
			"nodes":           fn(func(_ *executor, c *searchResult, _ args) (any, error) { return c.nodes() }),
			"edges":           fn(func(_ *executor, c *searchResult, _ args) (any, error) { return c.edges() }),
			"pageInfo":        val(func(c *searchResult) any { return c.pageInfo() }),
		},
		"CreateIssuePayload": {
			"issue":            val(func(p *mutationPayload) any { return p.issue }),
			"clientMutationId": val(func(p *mutationPayload) any { return nilIfEmpty(p.clientMutationID) }),
		},
		"AddProjectV2ItemByIdPayload": {
			"item":             val(func(p *mutationPayload) any { return p.item }),
			"clientMutationId": val(func(p *mutationPayload) any { return nilIfEmpty(p.clientMutationID) }),
		},
		"UpdateProjectV2ItemFieldValuePayload": {
			"projectV2Item":    val(func(p *mutationPayload) any { return p.item }),
			"clientMutationId": val(func(p *mutationPayload) any { return nilIfEmpty(p.clientMutationID) }),
		},
	}
	for _, t := range []string{"Issue", "Label", "ProjectV2Item", "PullRequest", "Reaction", "Milestone", "Discussion",
		"DiscussionCategory", "IssueType", "ProjectV2FieldConfiguration", "Repository"} {
		schema[t+"Connection"] = conn()
		schema[t+"Edge"] = edgeFields
	}
	schema["SearchResultItemEdge"] = edgeFields
	schema["CommitHistoryConnection"] = conn()
	schema["CommitHistoryEdge"] = edgeFields
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func queryFields() map[string]fieldDef {
	return map[string]fieldDef{
		"repository": fn(func(ex *executor, _ queryRoot, a args) (any, error) {
			owner, name := a.str("owner"), a.str("name")
			r := ex.s.repo(owner, name)
			if r == nil || !ex.viewer.canSee(r) || (!a.bool("followRenames", true) && !strings.EqualFold(r.name, name)) {
				return nil, notFound("Could not resolve to a Repository with the name '%s/%s'.", owner, name)
			}
			return r, nil
		}, "owner", "name", "followRenames"),
		"organization": fn(func(ex *executor, _ queryRoot, a args) (any, error) {
			o := ex.s.org(a.str("login"))
			if o == nil {
				return nil, notFound("Could not resolve to an Organization with the login of '%s'.", a.str("login"))
			}
			return o, nil
		}, "login"),
		"node": fn(func(ex *executor, _ queryRoot, a args) (any, error) {
			return ex.node(a.str("id"))
		}, "id"),
		"nodes": fn(func(ex *executor, _ queryRoot, a args) (any, error) {
			ids := a.strs("ids")
			if len(ids) > maxPage {
				return nil, invalid(nil, "You may not request more than %d nodes at once", maxPage)
			}
			out := make([]any, len(ids))
			for i, id := range ids {
				n, err := ex.node(id)
				if err != nil {
					out[i] = err
				} else {
					out[i] = n
				}
			}
			return out, nil
		}, "ids"),
		"search": fn(func(ex *executor, _ queryRoot, a args) (any, error) {
			return ex.search(a)
		}, "query", "type", "first", "after", "last", "before"),
		"rateLimit": fn(func(ex *executor, _ queryRoot, _ args) (any, error) {
			rw := ex.s.rate(ex.viewer.installationID)
			return &rateLimitInfo{limit: ex.s.opts.RateLimit, remaining: max(ex.s.opts.RateLimit-rw.used, 0), used: rw.used, resetAt: rw.resetAt}, nil
		}, "dryRun"),
	}
}

// node finds an object by node ID, if the installation can see it.
func (ex *executor) node(id string) (any, error) {
	obj, ok := ex.s.nodeIndex[id]
	if !ok || !ex.visible(obj) {
		return nil, notFound("Could not resolve to a node with the global id of '%s'", id)
	}
	return obj, nil
}

// visible reports whether the installation can read obj.
func (ex *executor) visible(obj any) bool {
	switch x := obj.(type) {
	case *repo:
		return ex.viewer.canSee(x)
	case *issue:
		return ex.viewer.canSee(x.repo)
	case *pullRequest:
		return ex.viewer.canSee(x.repo)
	case *milestone:
		return ex.viewer.canSee(x.repo)
	case *discussion:
		return ex.viewer.canSee(x.repo)
	case *project:
		return ex.viewer.canSeeProject(x)
	case *projectItem:
		return ex.viewer.canSeeProject(x.project)
	case *projectField:
		return true
	}
	return true
}

// seeIssue is an issue referenced from another object: refused when the
// installation can't see its repository.
func (ex *executor) seeIssue(is *issue) any {
	if !ex.viewer.canSee(is.repo) {
		return forbidden()
	}
	return is
}

func (ex *executor) url(path string, a ...any) string {
	return ex.s.opts.HTMLBaseURL + fmt.Sprintf(path, a...)
}

func repositoryFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":                    val(func(r *repo) any { return r.id }),
		"databaseId":            val(func(r *repo) any { return r.databaseID }),
		"name":                  val(func(r *repo) any { return r.name }),
		"nameWithOwner":         val(func(r *repo) any { return r.fullName() }),
		"url":                   fn(func(ex *executor, r *repo, _ args) (any, error) { return ex.url("/%s", r.fullName()), nil }),
		"visibility":            val(func(r *repo) any { return r.visibility }),
		"isPrivate":             val(func(r *repo) any { return !r.public() }),
		"isArchived":            val(func(r *repo) any { return r.archived }),
		"createdAt":             val(func(r *repo) any { return r.createdAt }),
		"updatedAt":             val(func(r *repo) any { return r.updatedAt }),
		"owner":                 val(func(r *repo) any { return r.org }),
		"hasIssuesEnabled":      val(func(*repo) any { return true }),
		"hasDiscussionsEnabled": val(func(r *repo) any { return len(r.categories) > 0 }),
		"defaultBranchRef":      val(func(r *repo) any { return &gitRef{repo: r} }),
		"object": fn(func(_ *executor, r *repo, a args) (any, error) {
			rev, path, ok := strings.Cut(a.str("expression"), ":")
			if !ok || (rev != "HEAD" && rev != defaultBranch) {
				// Only the default branch's files are modelled.
				return nil, nil
			}
			if f := r.files[path]; f != nil {
				return f, nil
			}
			return nil, nil
		}, "expression", "oid"),
		"issue": fn(func(_ *executor, r *repo, a args) (any, error) {
			n, _ := a.int("number")
			if is := r.issueByNumber(int32(n)); is != nil {
				return is, nil
			}
			return nil, notFound("Could not resolve to an Issue with the number of %d.", n)
		}, "number"),
		"pullRequest": fn(func(_ *executor, r *repo, a args) (any, error) {
			n, _ := a.int("number")
			if pr := r.pulls[int32(n)]; pr != nil {
				return pr, nil
			}
			return nil, notFound("Could not resolve to a PullRequest with the number of %d.", n)
		}, "number"),
		"issues": fn(func(_ *executor, r *repo, a args) (any, error) {
			list := r.sortedIssues()
			if states := a.strs("states"); len(states) > 0 {
				list = slices.DeleteFunc(list, func(is *issue) bool { return !slices.Contains(states, is.state) })
			}
			if labels := a.strs("labels"); len(labels) > 0 {
				list = slices.DeleteFunc(list, func(is *issue) bool {
					return !slices.ContainsFunc(labels, is.hasLabel)
				})
			}
			if err := orderIssues(list, a.obj("orderBy")); err != nil {
				return nil, err
			}
			return paginate("IssueConnection", "issues", toAny(list), a)
		}, "first", "after", "last", "before", "orderBy", "states", "labels"),
		"milestone": fn(func(_ *executor, r *repo, a args) (any, error) {
			n, _ := a.int("number")
			if m := r.milestones[int32(n)]; m != nil {
				return m, nil
			}
			return nil, notFound("Could not resolve to a Milestone with the number of %d.", n)
		}, "number"),
		"milestones": fn(func(_ *executor, r *repo, a args) (any, error) {
			var list []*milestone
			for _, m := range r.milestones {
				list = append(list, m)
			}
			if states := a.strs("states"); len(states) > 0 {
				list = slices.DeleteFunc(list, func(m *milestone) bool { return !slices.Contains(states, m.state) })
			}
			ob := a.obj("orderBy")
			key := func(m *milestone) int64 { return int64(m.number) }
			switch ob.str("field") {
			case "", "NUMBER":
			case "CREATED_AT":
				key = func(m *milestone) int64 { return m.createdAt.Unix() }
			case "UPDATED_AT":
				key = func(m *milestone) int64 { return m.updatedAt.Unix() }
			case "DUE_DATE":
				key = func(m *milestone) int64 {
					if m.dueOn == nil {
						return 1 << 62
					}
					return m.dueOn.Unix()
				}
			default:
				return nil, invalid(nil, "milestones orderBy field %q isn't supported", ob.str("field"))
			}
			sortBy(list, key, ob.str("direction") == "DESC", func(m *milestone) int64 { return int64(m.number) })
			return paginate("MilestoneConnection", "milestones", toAny(list), a)
		}, "first", "after", "last", "before", "states", "orderBy"),
		"discussion": fn(func(_ *executor, r *repo, a args) (any, error) {
			n, _ := a.int("number")
			if d := r.discussions[int32(n)]; d != nil {
				return d, nil
			}
			return nil, notFound("Could not resolve to a Discussion with the number of %d.", n)
		}, "number"),
		"discussions": fn(func(_ *executor, r *repo, a args) (any, error) {
			var list []*discussion
			cat := a.str("categoryId")
			for _, d := range r.discussions {
				if cat == "" || (d.category != nil && d.category.id == cat) {
					list = append(list, d)
				}
			}
			ob := a.obj("orderBy")
			key := func(d *discussion) int64 { return d.updatedAt.Unix() }
			desc := true
			switch ob.str("field") {
			case "", "UPDATED_AT":
			case "CREATED_AT":
				key = func(d *discussion) int64 { return d.createdAt.Unix() }
			default:
				return nil, invalid(nil, "discussions orderBy field %q isn't supported", ob.str("field"))
			}
			if ob.str("direction") == "ASC" {
				desc = false
			}
			sortBy(list, key, desc, func(d *discussion) int64 { return int64(d.number) })
			return paginate("DiscussionConnection", "discussions", toAny(list), a)
		}, "first", "after", "last", "before", "categoryId", "orderBy"),
		"discussionCategories": fn(func(_ *executor, r *repo, a args) (any, error) {
			return paginate("DiscussionCategoryConnection", "discussionCategories", toAny(r.categories), a)
		}, "first", "after", "last", "before", "filterByAssignable"),
		"issueTypes": fn(func(_ *executor, r *repo, a args) (any, error) {
			return paginate("IssueTypeConnection", "issueTypes", toAny(r.types()), a)
		}, "first", "after", "last", "before"),
		"labels": fn(func(_ *executor, r *repo, a args) (any, error) {
			list := slices.Clone(r.labels)
			if q := strings.ToLower(a.str("query")); q != "" {
				list = slices.DeleteFunc(list, func(l *label) bool { return !strings.Contains(strings.ToLower(l.name), q) })
			}
			return paginate("LabelConnection", "labels", toAny(list), a)
		}, "first", "after", "last", "before", "orderBy", "query"),
	}
}

// orderIssues sorts issues by an IssueOrder.
func orderIssues(list []*issue, ob args) error {
	if len(ob) == 0 {
		return nil
	}
	var key func(is *issue) int64
	switch ob.str("field") {
	case "CREATED_AT":
		key = func(is *issue) int64 { return is.createdAt.Unix() }
	case "UPDATED_AT":
		key = func(is *issue) int64 { return is.updatedAt.Unix() }
	case "COMMENTS":
		key = func(is *issue) int64 { return int64(is.comments) }
	default:
		return invalid(nil, "issues orderBy field %q isn't supported", ob.str("field"))
	}
	sortBy(list, key, ob.str("direction") == "DESC", func(is *issue) int64 { return int64(is.number) })
	return nil
}

// sortBy sorts by key, then tie, both descending when desc.
func sortBy[T any](list []T, key func(T) int64, desc bool, tie func(T) int64) {
	slices.SortStableFunc(list, func(a, b T) int {
		c := cmp.Or(cmp.Compare(key(a), key(b)), cmp.Compare(tie(a), tie(b)))
		if desc {
			return -c
		}
		return c
	})
}

func orgFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":         val(func(o *org) any { return o.id }),
		"databaseId": val(func(o *org) any { return o.databaseID }),
		"login":      val(func(o *org) any { return o.login }),
		"name":       val(func(o *org) any { return cmpOr(o.name, o.login) }),
		"url":        fn(func(ex *executor, o *org, _ args) (any, error) { return ex.url("/%s", o.login), nil }),
		"projectV2": fn(func(ex *executor, o *org, a args) (any, error) {
			n, _ := a.int("number")
			p := o.projects[int32(n)]
			if p == nil {
				return nil, notFound("Could not resolve to a ProjectV2 with the number %d.", n)
			}
			if !ex.viewer.canSeeProject(p) {
				return nil, forbidden()
			}
			return p, nil
		}, "number"),
		"repository": fn(func(ex *executor, o *org, a args) (any, error) {
			r := ex.s.repo(o.login, a.str("name"))
			if r == nil || !ex.viewer.canSee(r) {
				return nil, notFound("Could not resolve to a Repository with the name '%s/%s'.", o.login, a.str("name"))
			}
			return r, nil
		}, "name", "followRenames"),
		"repositories": fn(func(ex *executor, o *org, a args) (any, error) {
			var list []*repo
			for _, r := range o.repos {
				if !ex.viewer.canSee(r) || a.str("privacy") == "PUBLIC" && !r.public() || a.str("privacy") == "PRIVATE" && r.public() {
					continue
				}
				if want, ok := a["isArchived"].(bool); ok && r.archived != want {
					continue
				}
				list = append(list, r)
			}
			slices.SortFunc(list, func(a, b *repo) int { return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)) })
			return paginate("RepositoryConnection", "repositories", toAny(list), a)
		}, "first", "after", "last", "before", "privacy", "isArchived", "orderBy"),
		"issueTypes": fn(func(_ *executor, o *org, a args) (any, error) {
			return paginate("IssueTypeConnection", "issueTypes", toAny(o.issueTypes), a)
		}, "first", "after", "last", "before"),
	}
}

func actorFields() map[string]fieldDef {
	return map[string]fieldDef{
		"login": val(func(a *actor) any { return a.login }),
		"url":   fn(func(ex *executor, a *actor, _ args) (any, error) { return ex.url("/%s", a.login), nil }),
	}
}

func (s *Server) actor(login string, bot bool) *actor {
	if login == "" {
		return &actor{login: ghost}
	}
	return &actor{login: login, bot: bot}
}

func issueFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":           val(func(is *issue) any { return is.id }),
		"databaseId":   val(func(is *issue) any { return is.databaseID }),
		"number":       val(func(is *issue) any { return is.number }),
		"url":          fn(func(ex *executor, is *issue, _ args) (any, error) { return is.url(ex.s.opts.HTMLBaseURL), nil }),
		"resourcePath": val(func(is *issue) any { return fmt.Sprintf("/%s/issues/%d", is.repo.fullName(), is.number) }),
		"title":        val(func(is *issue) any { return is.title }),
		"body":         val(func(is *issue) any { return is.body }),
		"bodyHTML":     val(func(is *issue) any { return renderHTML(is.body) }),
		"bodyText":     val(func(is *issue) any { return is.body }),
		"state":        val(func(is *issue) any { return is.state }),
		"stateReason":  val(func(is *issue) any { return nilIfEmpty(is.stateReason) }),
		"closed":       val(func(is *issue) any { return is.state == "CLOSED" }),
		"closedAt":     val(func(is *issue) any { return is.closedAt }),
		"createdAt":    val(func(is *issue) any { return is.createdAt }),
		"updatedAt":    val(func(is *issue) any { return is.updatedAt }),
		"author":       fn(func(ex *executor, is *issue, _ args) (any, error) { return ex.s.actor(is.author, is.authorBot), nil }),
		"repository":   val(func(is *issue) any { return is.repo }),
		"issueType":    val(func(is *issue) any { return is.typ }),
		"milestone":    val(func(is *issue) any { return is.milestone }),
		"labels": fn(func(_ *executor, is *issue, a args) (any, error) {
			list := make([]*label, 0, len(is.labels))
			for _, n := range is.labels {
				l := is.repo.label(n)
				if l == nil {
					l = &label{name: n}
				}
				list = append(list, l)
			}
			return paginate("LabelConnection", "labels", toAny(list), a)
		}, "first", "after", "last", "before", "orderBy"),
		"projectItems": nonNull(fn(func(ex *executor, is *issue, a args) (any, error) {
			items := ex.s.projectItemsOf(is)
			if !a.bool("includeArchived", true) {
				items = slices.DeleteFunc(items, func(it *projectItem) bool { return it.archived })
			}
			return paginate("ProjectV2ItemConnection", "projectItems", toAny(items), a)
		}, "first", "after", "last", "before", "includeArchived")),
		"subIssuesSummary": val(func(is *issue) any {
			s := &subIssuesSummary{total: len(is.subIssues)}
			for _, c := range is.subIssues {
				if c.state == "CLOSED" {
					s.completed++
				}
			}
			return s
		}),
		"subIssues": fn(func(ex *executor, is *issue, a args) (any, error) {
			list := make([]any, len(is.subIssues))
			for i, c := range is.subIssues {
				list[i] = ex.seeIssue(c)
			}
			return paginate("IssueConnection", "subIssues", list, a)
		}, "first", "after", "last", "before"),
		"parent": fn(func(ex *executor, is *issue, _ args) (any, error) {
			if is.parent == nil {
				return nil, nil
			}
			return ex.seeIssue(is.parent), nil
		}),
		"closedByPullRequestsReferences": fn(func(ex *executor, is *issue, a args) (any, error) {
			var list []any
			for _, pr := range is.closedBy {
				if pr.state != "OPEN" && !a.bool("includeClosedPrs", false) {
					continue
				}
				if !ex.viewer.canSee(pr.repo) {
					list = append(list, forbidden())
				} else {
					list = append(list, pr)
				}
			}
			return paginate("PullRequestConnection", "closedByPullRequestsReferences", list, a)
		}, "first", "after", "last", "before", "includeClosedPrs", "orderByState", "userLinkedOnly"),
		"reactions": fn(func(_ *executor, is *issue, a args) (any, error) {
			return reactions(is.id, is.reactions, a)
		}, "content", "first", "after", "last", "before", "orderBy"),
	}
}

// reactions pages reactions of one content, oldest first unless ordered
// otherwise.
func reactions(owner string, all []reaction, a args) (any, error) {
	var list []*reactionNode
	content := a.str("content")
	for i, r := range all {
		if content == "" || r.content == content {
			list = append(list, &reactionNode{r: r, owner: owner, i: i})
		}
	}
	ob := a.obj("orderBy")
	if f := ob.str("field"); f != "" && f != "CREATED_AT" {
		return nil, invalid(nil, "reactions orderBy field %q isn't supported", f)
	}
	sortBy(list, func(r *reactionNode) int64 { return r.r.at.UnixNano() }, ob.str("direction") == "DESC", func(r *reactionNode) int64 { return int64(r.i) })
	return paginate("ReactionConnection", "reactions", toAny(list), a)
}

func pullRequestFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":         val(func(pr *pullRequest) any { return pr.id }),
		"databaseId": val(func(pr *pullRequest) any { return pr.databaseID }),
		"number":     val(func(pr *pullRequest) any { return pr.number }),
		"url": fn(func(ex *executor, pr *pullRequest, _ args) (any, error) {
			return ex.url("/%s/pull/%d", pr.repo.fullName(), pr.number), nil
		}),
		"title":      val(func(pr *pullRequest) any { return pr.title }),
		"state":      val(func(pr *pullRequest) any { return pr.state }),
		"merged":     val(func(pr *pullRequest) any { return pr.state == "MERGED" }),
		"closed":     val(func(pr *pullRequest) any { return pr.state != "OPEN" }),
		"createdAt":  val(func(pr *pullRequest) any { return pr.createdAt }),
		"updatedAt":  val(func(pr *pullRequest) any { return pr.updatedAt }),
		"repository": val(func(pr *pullRequest) any { return pr.repo }),
		"author":     fn(func(ex *executor, pr *pullRequest, _ args) (any, error) { return ex.s.actor(pr.author, false), nil }),
		"closingIssuesReferences": fn(func(ex *executor, pr *pullRequest, a args) (any, error) {
			var list []*issue
			for _, o := range ex.s.orgs {
				for _, r := range o.repos {
					for _, is := range r.issues {
						if slices.Contains(is.closedBy, pr) {
							list = append(list, is)
						}
					}
				}
			}
			slices.SortFunc(list, func(a, b *issue) int {
				return cmp.Or(strings.Compare(a.repo.fullName(), b.repo.fullName()), cmp.Compare(a.number, b.number))
			})
			var out []any
			for _, is := range list {
				if !ex.viewer.canSee(is.repo) {
					out = append(out, forbidden())
				} else {
					out = append(out, ex.seeIssue(is))
				}
			}
			return paginate("IssueConnection", "closingIssuesReferences", out, a)
		}, "first", "after", "last", "before", "userLinkedOnly", "orderBy"),
	}
}

func projectFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":        val(func(p *project) any { return p.id }),
		"number":    val(func(p *project) any { return p.number }),
		"title":     val(func(p *project) any { return p.title }),
		"closed":    val(func(p *project) any { return p.closed }),
		"createdAt": val(func(p *project) any { return p.createdAt }),
		"updatedAt": val(func(p *project) any { return p.updatedAt }),
		"owner":     val(func(p *project) any { return p.owner }),
		"url": fn(func(ex *executor, p *project, _ args) (any, error) {
			return ex.url("/orgs/%s/projects/%d", p.owner.login, p.number), nil
		}),
		"field": fn(func(_ *executor, p *project, a args) (any, error) {
			return p.field(a.str("name")), nil
		}, "name"),
		"fields": fn(func(_ *executor, p *project, a args) (any, error) {
			return paginate("ProjectV2FieldConfigurationConnection", "fields", toAny(p.fields), a)
		}, "first", "after", "last", "before", "orderBy"),
		"items": fn(func(_ *executor, p *project, a args) (any, error) {
			return paginate("ProjectV2ItemConnection", "items", toAny(p.items), a)
		}, "first", "after", "last", "before", "orderBy"),
	}
}

func projectItemFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":         val(func(it *projectItem) any { return it.id }),
		"type":       val(func(*projectItem) any { return "ISSUE" }),
		"isArchived": val(func(it *projectItem) any { return it.archived }),
		"createdAt":  val(func(it *projectItem) any { return it.createdAt }),
		"updatedAt":  val(func(it *projectItem) any { return it.updatedAt }),
		"project": fn(func(ex *executor, it *projectItem, _ args) (any, error) {
			if !ex.viewer.canSeeProject(it.project) {
				return nil, forbidden()
			}
			return it.project, nil
		}),
		"content": fn(func(ex *executor, it *projectItem, _ args) (any, error) {
			return ex.seeIssue(it.content), nil
		}),
		"fieldValueByName": fn(func(ex *executor, it *projectItem, a args) (any, error) {
			if !ex.viewer.canSeeProject(it.project) {
				return nil, nil
			}
			f := it.project.field(a.str("name"))
			if f == nil {
				return nil, nil
			}
			return it.value(f), nil
		}, "name"),
	}
}

// value is an item's value for a field, nil when it has none.
func (it *projectItem) value(f *projectField) *fieldValue {
	fv := &fieldValue{item: it, field: f}
	switch f.dataType {
	case "TITLE":
		fv.typ, fv.value = "ProjectV2ItemFieldTextValue", it.content.title
		return fv
	case "SINGLE_SELECT":
		id, _ := it.values[f.id].(string)
		o := f.option(id)
		if o == nil {
			return nil
		}
		fv.typ, fv.value = "ProjectV2ItemFieldSingleSelectValue", o
		return fv
	case "NUMBER":
		n, ok := it.values[f.id].(float64)
		if !ok {
			return nil
		}
		fv.typ, fv.value = "ProjectV2ItemFieldNumberValue", n
		return fv
	case "TEXT", "DATE":
		t, ok := it.values[f.id].(string)
		if !ok {
			return nil
		}
		fv.typ, fv.value = "ProjectV2ItemFieldTextValue", t
		if f.dataType == "DATE" {
			fv.typ = "ProjectV2ItemFieldDateValue"
		}
		return fv
	}
	return nil
}

func fieldValueFields(names ...string) map[string]fieldDef {
	all := map[string]fieldDef{
		"field":    val(func(v *fieldValue) any { return v.field }),
		"item":     val(func(v *fieldValue) any { return v.item }),
		"name":     val(func(v *fieldValue) any { return v.value.(*fieldOption).name }),
		"optionId": val(func(v *fieldValue) any { return v.value.(*fieldOption).id }),
		"number":   val(func(v *fieldValue) any { return v.value }),
		"text":     val(func(v *fieldValue) any { return v.value }),
		"date":     val(func(v *fieldValue) any { return v.value }),
	}
	out := map[string]fieldDef{"field": all["field"], "item": all["item"]}
	for _, n := range names {
		out[n] = all[n]
	}
	return out
}

func projectFieldFields(singleSelect bool) map[string]fieldDef {
	out := map[string]fieldDef{
		"id":       val(func(f *projectField) any { return f.id }),
		"name":     val(func(f *projectField) any { return f.name }),
		"dataType": val(func(f *projectField) any { return f.dataType }),
	}
	if singleSelect {
		out["options"] = fn(func(_ *executor, f *projectField, a args) (any, error) {
			names := a.strs("names")
			var list []any
			for _, o := range f.options {
				if len(names) == 0 || slices.Contains(names, o.name) {
					list = append(list, o)
				}
			}
			return list, nil
		}, "names")
	}
	return out
}

func milestoneFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":     val(func(m *milestone) any { return m.id }),
		"number": val(func(m *milestone) any { return m.number }),
		"url": fn(func(ex *executor, m *milestone, _ args) (any, error) {
			return ex.url("/%s/milestone/%d", m.repo.fullName(), m.number), nil
		}),
		"title":       val(func(m *milestone) any { return m.title }),
		"description": val(func(m *milestone) any { return nilIfEmpty(m.description) }),
		"state":       val(func(m *milestone) any { return m.state }),
		"closed":      val(func(m *milestone) any { return m.state == "CLOSED" }),
		"dueOn":       val(func(m *milestone) any { return m.dueOn }),
		"createdAt":   val(func(m *milestone) any { return m.createdAt }),
		"updatedAt":   val(func(m *milestone) any { return m.updatedAt }),
		"closedAt":    val(func(m *milestone) any { return m.closedAt }),
		"repository":  val(func(m *milestone) any { return m.repo }),
		"issues": fn(func(_ *executor, m *milestone, a args) (any, error) {
			list := m.issues()
			if states := a.strs("states"); len(states) > 0 {
				list = slices.DeleteFunc(list, func(is *issue) bool { return !slices.Contains(states, is.state) })
			}
			if err := orderIssues(list, a.obj("orderBy")); err != nil {
				return nil, err
			}
			return paginate("IssueConnection", "issues", toAny(list), a)
		}, "first", "after", "last", "before", "states", "orderBy", "labels"),
	}
}

func discussionFields() map[string]fieldDef {
	return map[string]fieldDef{
		"id":     val(func(d *discussion) any { return d.id }),
		"number": val(func(d *discussion) any { return d.number }),
		"url": fn(func(ex *executor, d *discussion, _ args) (any, error) {
			return ex.url("/%s/discussions/%d", d.repo.fullName(), d.number), nil
		}),
		"title":       val(func(d *discussion) any { return d.title }),
		"body":        val(func(d *discussion) any { return d.body }),
		"bodyHTML":    val(func(d *discussion) any { return renderHTML(d.body) }),
		"bodyText":    val(func(d *discussion) any { return d.body }),
		"createdAt":   val(func(d *discussion) any { return d.createdAt }),
		"updatedAt":   val(func(d *discussion) any { return d.updatedAt }),
		"publishedAt": val(func(d *discussion) any { return d.publishedAt }),
		"category":    val(func(d *discussion) any { return d.category }),
		"repository":  val(func(d *discussion) any { return d.repo }),
		"author":      fn(func(ex *executor, d *discussion, _ args) (any, error) { return ex.s.actor(d.author, false), nil }),
		"labels": fn(func(_ *executor, d *discussion, a args) (any, error) {
			list := make([]*label, 0, len(d.labels))
			for _, n := range d.labels {
				l := d.repo.label(n)
				if l == nil {
					l = &label{name: n}
				}
				list = append(list, l)
			}
			return paginate("LabelConnection", "labels", toAny(list), a)
		}, "first", "after", "last", "before", "orderBy"),
		"reactions": fn(func(_ *executor, d *discussion, a args) (any, error) {
			return reactions(d.id, d.reactions, a)
		}, "content", "first", "after", "last", "before", "orderBy"),
	}
}

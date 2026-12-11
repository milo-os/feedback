package fakegithub

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Issue search: the qualifiers feedback-sync's queries use, and a few
// more. An unsupported qualifier fails the search, so a query the fake
// can't answer faithfully is obvious.

// searchQuery is a parsed issue search.
type searchQuery struct {
	terms []func(is *issue) bool
	// sort is "created", "updated" or "comments", and desc its direction.
	sort string
	desc bool
}

func (q *searchQuery) add(neg bool, f func(is *issue) bool) {
	if neg {
		q.terms = append(q.terms, func(is *issue) bool { return !f(is) })
		return
	}
	q.terms = append(q.terms, f)
}

func (q *searchQuery) match(is *issue) bool {
	for _, t := range q.terms {
		if !t(is) {
			return false
		}
	}
	return true
}

// tokens splits a search on spaces outside double quotes.
func tokens(s string) []string {
	var out []string
	var b strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			b.WriteRune(r)
		case (r == ' ' || r == '\t' || r == '\n') && !quoted:
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

// values splits a qualifier's value on commas outside quotes, unquoting
// each: "Bug","Feature request" is two values.
func values(v string) []string {
	var out []string
	var b strings.Builder
	quoted := false
	for _, r := range v {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ',' && !quoted:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	return append(out, b.String())
}

func anyFold(have []string, want []string) bool {
	for _, h := range have {
		for _, w := range want {
			if strings.EqualFold(h, w) {
				return true
			}
		}
	}
	return false
}

// parseSearch parses an issue search.
func parseSearch(s string) (*searchQuery, error) {
	q := &searchQuery{sort: "created", desc: true}
	var text []string
	inTitle, inBody := true, true
	for _, tok := range tokens(s) {
		neg := false
		if strings.HasPrefix(tok, "-") && strings.Contains(tok, ":") {
			neg, tok = true, tok[1:]
		}
		key, v, ok := strings.Cut(tok, ":")
		if !ok || strings.HasPrefix(tok, `"`) {
			text = append(text, strings.Trim(tok, `"`))
			continue
		}
		vals := values(v)
		switch strings.ToLower(key) {
		case "org", "user":
			q.add(neg, func(is *issue) bool { return anyFold([]string{is.repo.org.login}, vals) })
		case "repo":
			q.add(neg, func(is *issue) bool { return anyFold([]string{is.repo.fullName()}, vals) })
		case "is", "state", "type":
			if key == "type" && !slices.ContainsFunc(vals, func(x string) bool { return x == "issue" || x == "pr" }) {
				q.add(neg, func(is *issue) bool { return is.typ != nil && anyFold([]string{is.typ.name}, vals) })
				continue
			}
			for _, x := range vals {
				f, err := isQualifier(key, strings.ToLower(x))
				if err != nil {
					return nil, err
				}
				q.add(neg, f)
			}
		case "label":
			q.add(neg, func(is *issue) bool { return anyFold(is.labels, vals) })
		case "milestone":
			q.add(neg, func(is *issue) bool { return is.milestone != nil && anyFold([]string{is.milestone.title}, vals) })
		case "author":
			q.add(neg, func(is *issue) bool { return anyFold([]string{is.author}, vals) })
		case "no":
			for _, x := range vals {
				switch strings.ToLower(x) {
				case "label":
					q.add(neg, func(is *issue) bool { return len(is.labels) == 0 })
				case "milestone":
					q.add(neg, func(is *issue) bool { return is.milestone == nil })
				case "type":
					q.add(neg, func(is *issue) bool { return is.typ == nil })
				default:
					return nil, fmt.Errorf("the fake GitHub's search doesn't support no:%s", x)
				}
			}
		case "created", "updated", "closed":
			f, err := dateQualifier(v)
			if err != nil {
				return nil, fmt.Errorf("%s:%s: %w", key, v, err)
			}
			get := map[string]func(is *issue) *time.Time{
				"created": func(is *issue) *time.Time { return &is.createdAt },
				"updated": func(is *issue) *time.Time { return &is.updatedAt },
				"closed":  func(is *issue) *time.Time { return is.closedAt },
			}[strings.ToLower(key)]
			q.add(neg, func(is *issue) bool { t := get(is); return t != nil && f(*t) })
		case "sort":
			field, dir, _ := strings.Cut(strings.ToLower(v), "-")
			if !slices.Contains([]string{"created", "updated", "comments"}, field) || !slices.Contains([]string{"", "asc", "desc"}, dir) {
				return nil, fmt.Errorf("the fake GitHub's search doesn't support sort:%s", v)
			}
			q.sort, q.desc = field, dir != "asc"
		case "in":
			inTitle, inBody = false, false
			for _, x := range vals {
				switch strings.ToLower(x) {
				case "title":
					inTitle = true
				case "body":
					inBody = true
				default:
					return nil, fmt.Errorf("the fake GitHub's search doesn't support in:%s", x)
				}
			}
		default:
			return nil, fmt.Errorf("the fake GitHub's search doesn't support the %q qualifier", key)
		}
	}
	for _, t := range text {
		t = strings.ToLower(t)
		q.add(false, func(is *issue) bool {
			return (inTitle && strings.Contains(strings.ToLower(is.title), t)) || (inBody && strings.Contains(strings.ToLower(is.body), t))
		})
	}
	return q, nil
}

func isQualifier(key, v string) (func(is *issue) bool, error) {
	switch v {
	case "issue":
		return func(*issue) bool { return true }, nil
	case "pr":
		// Search finds issues only; pull requests aren't in its index.
		return func(*issue) bool { return false }, nil
	case "open":
		return func(is *issue) bool { return is.state == "OPEN" }, nil
	case "closed":
		return func(is *issue) bool { return is.state == "CLOSED" }, nil
	case "public":
		return func(is *issue) bool { return is.repo.visibility == "PUBLIC" }, nil
	case "private":
		return func(is *issue) bool { return is.repo.visibility != "PUBLIC" }, nil
	case "internal":
		return func(is *issue) bool { return is.repo.visibility == "INTERNAL" }, nil
	}
	return nil, fmt.Errorf("the fake GitHub's search doesn't support %s:%s", key, v)
}

// searchTime parses a search date or time. A date alone is a whole day:
// end gives its last second.
func searchTime(s string, end bool) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q isn't a date the fake GitHub's search understands", s)
	}
	if end {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t, nil
}

// dateQualifier parses >=T, >T, <=T, <T, A..B (either side may be *) or a
// date alone.
func dateQualifier(v string) (func(time.Time) bool, error) {
	if from, to, ok := strings.Cut(v, ".."); ok {
		lo, hi := time.Time{}, time.Unix(1<<40, 0)
		var err error
		if from != "*" {
			if lo, err = searchTime(from, false); err != nil {
				return nil, err
			}
		}
		if to != "*" {
			if hi, err = searchTime(to, true); err != nil {
				return nil, err
			}
		}
		return func(t time.Time) bool { return !t.Before(lo) && !t.After(hi) }, nil
	}
	for _, op := range []string{">=", "<=", ">", "<"} {
		rest, ok := strings.CutPrefix(v, op)
		if !ok {
			continue
		}
		at, err := searchTime(rest, op == "<=" || op == ">")
		if err != nil {
			return nil, err
		}
		switch op {
		case ">=":
			return func(t time.Time) bool { return !t.Before(at) }, nil
		case "<=":
			return func(t time.Time) bool { return !t.After(at) }, nil
		case ">":
			return func(t time.Time) bool { return t.After(at) }, nil
		default:
			return func(t time.Time) bool { return t.Before(at) }, nil
		}
	}
	lo, err := searchTime(v, false)
	if err != nil {
		return nil, err
	}
	hi, _ := searchTime(v, true)
	return func(t time.Time) bool { return !t.Before(lo) && !t.After(hi) }, nil
}

// searchLimit is the most results GitHub's search returns for one query.
const searchLimit = 1000

// search answers Query.search: issues the installation can see that match,
// at most searchLimit of them however many match.
func (ex *executor) search(a args) (any, error) {
	if t := a.str("type"); t != "ISSUE" {
		return nil, invalid(nil, "the fake GitHub only searches type: ISSUE, not %q", t)
	}
	q, err := parseSearch(a.str("query"))
	if err != nil {
		return nil, &queryError{msg: err.Error(), code: "INVALID_SEARCH"}
	}
	var found []*issue
	for _, is := range ex.s.allIssues() {
		if !is.searchHidden && ex.viewer.canSee(is.repo) && q.match(is) {
			found = append(found, is)
		}
	}
	key := map[string]func(is *issue) int64{
		"created":  func(is *issue) int64 { return is.createdAt.Unix() },
		"updated":  func(is *issue) int64 { return is.updatedAt.Unix() },
		"comments": func(is *issue) int64 { return int64(is.comments) },
	}[q.sort]
	sortBy(found, key, q.desc, func(is *issue) int64 { return is.databaseID })
	total := len(found)
	c, err := paginate("SearchResultItemConnection", "search", toAny(found[:min(total, searchLimit)]), a)
	if err != nil {
		return nil, err
	}
	c.total = total
	return &searchResult{connection: c}, nil
}

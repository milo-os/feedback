package fakegithub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
)

// A small GraphQL executor with no schema document: the field table in
// schema.go says which fields each type has, which arguments they take and
// how they resolve. A query that names anything else fails as a whole, so
// gaps in the fake show up as errors rather than as missing data.

// gqlError is one entry of a response's errors, as GitHub writes them.
type gqlError struct {
	Type       string         `json:"type,omitempty"`
	Path       []any          `json:"path,omitempty"`
	Locations  []location     `json:"locations,omitempty"`
	Message    string         `json:"message"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

type location struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

// fieldError is a field's error: the field is null and the error is
// reported at its path. A resolver returns one as its error, or as a value
// (or list item) standing in for something the installation can't see.
type fieldError struct {
	typ, msg string
}

func (e *fieldError) Error() string { return e.typ + ": " + e.msg }

func notFound(format string, a ...any) *fieldError {
	return &fieldError{typ: "NOT_FOUND", msg: fmt.Sprintf(format, a...)}
}

// forbidden is GitHub's refusal of something the installation can't read
// or write.
func forbidden() *fieldError {
	return &fieldError{typ: "FORBIDDEN", msg: "Resource not accessible by integration"}
}

// queryError fails the whole request, as a GitHub validation error does.
type queryError struct {
	msg  string
	code string
	pos  *ast.Position
}

func (e *queryError) Error() string { return e.msg }

func invalid(pos *ast.Position, format string, a ...any) *queryError {
	return &queryError{msg: fmt.Sprintf(format, a...), pos: pos}
}

type executor struct {
	s             *Server
	viewer        viewer
	doc           *ast.QueryDocument
	vars          map[string]any
	errors        []gqlError
	fieldFailures []*Failure
}

// queryRoot and mutationRoot are the root objects.
type (
	queryRoot    struct{}
	mutationRoot struct{}
)

// run executes the operation named name, or the only one.
func (ex *executor) run(name string) map[string]any {
	op, err := ex.operation(name)
	if err == nil {
		err = ex.prepareVars(op)
	}
	var data any
	if err == nil {
		var root any = queryRoot{}
		if op.Operation == ast.Mutation {
			root = mutationRoot{}
		} else if op.Operation != ast.Query {
			err = invalid(op.Position, "%s operations aren't supported", op.Operation)
		}
		if err == nil {
			data, _, err = ex.selectionSet(root, op.SelectionSet, nil, nil)
		}
	}
	if qe, ok := err.(*queryError); ok {
		e := gqlError{Message: qe.msg}
		if qe.pos != nil {
			e.Locations = []location{{Line: qe.pos.Line, Column: qe.pos.Column}}
		}
		if qe.code != "" {
			e.Type = qe.code
		}
		e.Extensions = map[string]any{"code": "fakeGitHubUnsupported"}
		return map[string]any{"errors": []gqlError{e}}
	} else if err != nil {
		return map[string]any{"errors": []gqlError{{Message: err.Error()}}}
	}
	resp := map[string]any{"data": data}
	if len(ex.errors) > 0 {
		resp["errors"] = ex.errors
	}
	return resp
}

func (ex *executor) operation(name string) (*ast.OperationDefinition, error) {
	ops := ex.doc.Operations
	if name != "" {
		if op := ops.ForName(name); op != nil {
			return op, nil
		}
		return nil, invalid(nil, "No operation named %q", name)
	}
	if len(ops) != 1 {
		return nil, invalid(nil, "An operation name is required when a document has %d operations", len(ops))
	}
	return ops[0], nil
}

// prepareVars applies variables' defaults and checks required ones.
func (ex *executor) prepareVars(op *ast.OperationDefinition) error {
	if ex.vars == nil {
		ex.vars = map[string]any{}
	}
	for _, v := range op.VariableDefinitions {
		val, ok := ex.vars[v.Variable]
		if !ok && v.DefaultValue != nil {
			d, err := v.DefaultValue.Value(ex.vars)
			if err != nil {
				return invalid(v.Position, "default of $%s: %v", v.Variable, err)
			}
			ex.vars[v.Variable], val, ok = d, d, true
		}
		if v.Type.NonNull && (!ok || val == nil) {
			return invalid(v.Position, "Variable $%s of type %s was provided invalid value", v.Variable, v.Type.String())
		}
	}
	return nil
}

func (ex *executor) addError(e *fieldError, path []any) {
	ex.errors = append(ex.errors, gqlError{Type: e.typ, Path: slices.Clone(path), Message: e.msg})
}

// object is a JSON object that keeps its keys in selection order.
type object struct {
	keys []string
	vals map[string]any
}

func (o *object) set(k string, v any) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(o.vals[k])
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// collected is the fields sharing one response key.
type collected struct {
	key    string
	fields []*ast.Field
}

// collect gathers the fields of a selection set for an object of type typ,
// expanding fragments whose type condition it meets.
func (ex *executor) collect(typ string, ss ast.SelectionSet, out *[]*collected, seen map[string]bool) error {
	for _, sel := range ss {
		switch x := sel.(type) {
		case *ast.Field:
			ok, err := ex.included(x.Directives)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			key := x.Alias
			if key == "" {
				key = x.Name
			}
			i := slices.IndexFunc(*out, func(c *collected) bool { return c.key == key })
			if i >= 0 {
				(*out)[i].fields = append((*out)[i].fields, x)
			} else {
				*out = append(*out, &collected{key: key, fields: []*ast.Field{x}})
			}
		case *ast.InlineFragment:
			ok, err := ex.included(x.Directives)
			if err != nil {
				return err
			}
			if x.TypeCondition != "" {
				m, err := typeMatches(typ, x.TypeCondition, x.Position)
				if err != nil {
					return err
				}
				ok = ok && m
			}
			if ok {
				if err := ex.collect(typ, x.SelectionSet, out, seen); err != nil {
					return err
				}
			}
		case *ast.FragmentSpread:
			ok, err := ex.included(x.Directives)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			def := ex.doc.Fragments.ForName(x.Name)
			if def == nil {
				return invalid(x.Position, "Fragment %s was used, but not defined", x.Name)
			}
			if seen[x.Name] {
				return invalid(x.Position, "Fragment %s contains an infinite loop", x.Name)
			}
			m, err := typeMatches(typ, def.TypeCondition, def.Position)
			if err != nil {
				return err
			}
			if m {
				seen[x.Name] = true
				err := ex.collect(typ, def.SelectionSet, out, seen)
				delete(seen, x.Name)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// included applies @include and @skip.
func (ex *executor) included(ds ast.DirectiveList) (bool, error) {
	for _, d := range ds {
		if d.Name != "include" && d.Name != "skip" {
			return false, invalid(d.Position, "Directive '%s' is not supported", d.Name)
		}
		arg := d.Arguments.ForName("if")
		if arg == nil {
			return false, invalid(d.Position, "Directive '%s' is missing required arguments: if", d.Name)
		}
		v, err := arg.Value.Value(ex.vars)
		if err != nil {
			return false, invalid(d.Position, "@%s(if:): %v", d.Name, err)
		}
		b, ok := v.(bool)
		if !ok {
			return false, invalid(d.Position, "@%s(if:) must be a Boolean", d.Name)
		}
		if (d.Name == "include") != b {
			return false, nil
		}
	}
	return true, nil
}

// selectionSet resolves a selection set on obj. nulled is set when a
// non-null field failed, so obj itself must be null.
func (ex *executor) selectionSet(obj any, ss ast.SelectionSet, path []any, names []string) (out any, nulled bool, err error) {
	typ := typeOf(obj)
	if typ == "" {
		return nil, false, fmt.Errorf("fake GitHub: no GraphQL type for %T", obj)
	}
	var fields []*collected
	if err := ex.collect(typ, ss, &fields, map[string]bool{}); err != nil {
		return nil, false, err
	}
	o := &object{vals: map[string]any{}}
	for _, c := range fields {
		f := c.fields[0]
		p := append(slices.Clone(path), c.key)
		if f.Name == "__typename" {
			o.set(c.key, typ)
			continue
		}
		def, ok := schema[typ][f.Name]
		if !ok {
			return nil, false, &queryError{
				msg: fmt.Sprintf("Field '%s' doesn't exist on type '%s' (the fake GitHub doesn't model it)", f.Name, typ),
				pos: f.Position, code: "undefinedField",
			}
		}
		a, err := ex.arguments(typ, f, def)
		if err != nil {
			return nil, false, err
		}
		sub := f.SelectionSet
		for _, other := range c.fields[1:] {
			sub = append(slices.Clone(sub), other.SelectionSet...)
		}
		n := append(slices.Clone(names), f.Name)
		nonNull := def.nonNull
		var v any
		var rerr error
		if ff := ex.injected(n); ff != nil {
			rerr = &fieldError{typ: ff.Type, msg: cmpOr(ff.Message, "Resource not accessible by integration")}
			nonNull = nonNull || ff.NullParent
		} else {
			v, rerr = def.resolve(ex, obj, a)
		}
		var val any
		var failed bool
		if rerr != nil {
			fe, ok := rerr.(*fieldError)
			if !ok {
				return nil, false, rerr
			}
			ex.addError(fe, p)
			failed = true
		} else {
			val, failed, err = ex.complete(v, f, sub, p, n)
			if err != nil {
				return nil, false, err
			}
		}
		if failed && nonNull {
			return nil, true, nil
		}
		o.set(c.key, val)
	}
	return o, false, nil
}

// injected returns the "field" failure matching the field at names.
func (ex *executor) injected(names []string) *Failure {
	for _, f := range ex.fieldFailures {
		want := strings.Split(f.Match, ".")
		if len(want) <= len(names) && slices.Equal(want, names[len(names)-len(want):]) {
			return f
		}
	}
	return nil
}

// complete turns a resolved value into its response value. failed means
// it's null because of an error.
func (ex *executor) complete(v any, f *ast.Field, ss ast.SelectionSet, path []any, names []string) (any, bool, error) {
	if isNil(v) {
		return nil, false, nil
	}
	switch x := v.(type) {
	case *fieldError:
		ex.addError(x, path)
		return nil, true, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			val, _, err := ex.complete(e, f, ss, append(slices.Clone(path), i), names)
			if err != nil {
				return nil, false, err
			}
			out[i] = val
		}
		return out, false, nil
	case time.Time:
		return ex.scalar(x.UTC().Format(time.RFC3339), f, ss)
	case *time.Time:
		return ex.scalar(x.UTC().Format(time.RFC3339), f, ss)
	case *string:
		return ex.scalar(*x, f, ss)
	case string, bool, int, int32, int64, float64:
		return ex.scalar(x, f, ss)
	}
	typ := typeOf(v)
	if typ == "" {
		return nil, false, fmt.Errorf("fake GitHub: no GraphQL type for %T", v)
	}
	if len(ss) == 0 {
		return nil, false, invalid(f.Position, "Field must have selections (field '%s' returns %s but has no selections)", f.Name, typ)
	}
	out, nulled, err := ex.selectionSet(v, ss, path, names)
	if err != nil || nulled {
		return nil, nulled, err
	}
	return out, false, nil
}

func (ex *executor) scalar(v any, f *ast.Field, ss ast.SelectionSet) (any, bool, error) {
	if len(ss) > 0 {
		return nil, false, invalid(f.Position, "Selections can't be made on scalars (field '%s')", f.Name)
	}
	return v, false, nil
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
		return rv.IsNil()
	}
	return false
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// args are a field's arguments, with variables substituted.
type args map[string]any

func (ex *executor) arguments(typ string, f *ast.Field, def fieldDef) (args, error) {
	a := args{}
	for _, arg := range f.Arguments {
		if !slices.Contains(def.args, arg.Name) {
			return nil, invalid(arg.Position, "Field '%s' on type '%s' doesn't accept argument '%s' (the fake GitHub doesn't model it)", f.Name, typ, arg.Name)
		}
		v, err := arg.Value.Value(ex.vars)
		if err != nil {
			return nil, invalid(arg.Position, "Argument '%s' on Field '%s': %v", arg.Name, f.Name, err)
		}
		if v != nil {
			a[arg.Name] = v
		}
	}
	return a, nil
}

func (a args) has(name string) bool { _, ok := a[name]; return ok }

func (a args) str(name string) string {
	switch v := a[name].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func (a args) int(name string) (int, bool) { return toInt(a[name]) }

func (a args) bool(name string, def bool) bool {
	if b, ok := a[name].(bool); ok {
		return b
	}
	return def
}

func (a args) obj(name string) args {
	if m, ok := a[name].(map[string]any); ok {
		return args(m)
	}
	return args{}
}

func (a args) strs(name string) []string {
	var out []string
	switch v := a[name].(type) {
	case []any:
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
	case string:
		out = []string{v}
	}
	return out
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// --- connections ---

// maxPage is the most nodes GitHub returns per page.
const maxPage = 100

// connection is one page of a list. typ is its GraphQL type, such as
// IssueConnection; its edges are typ without "Connection", plus "Edge".
type connection struct {
	typ string
	// field names the connection in errors.
	field string
	page  []any
	// start is the page's offset in the whole list, of total.
	start, total     int
	hasNext, hasPrev bool
	// bounded is set when first or last was given, as reading nodes
	// requires.
	bounded bool
}

type edge struct {
	typ    string
	node   any
	cursor string
}

type pageInfo struct {
	hasNext, hasPrev       bool
	startCursor, endCursor *string
}

func cursor(i int) string {
	return base64.StdEncoding.EncodeToString([]byte("cursor:v2:" + strconv.Itoa(i)))
}

func parseCursor(c string) (int, bool) {
	b, err := base64.StdEncoding.DecodeString(c)
	if err != nil {
		return 0, false
	}
	n, ok := strings.CutPrefix(string(b), "cursor:v2:")
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n)
	return i, err == nil
}

// paginate pages all with a field's first, after, last and before.
func paginate(typ, field string, all []any, a args) (*connection, error) {
	lo, hi := 0, len(all)
	if c := a.str("after"); c != "" {
		i, ok := parseCursor(c)
		if !ok {
			return nil, invalid(nil, "`%s` does not appear to be a valid cursor.", c)
		}
		lo = min(i+1, len(all))
	}
	if c := a.str("before"); c != "" {
		i, ok := parseCursor(c)
		if !ok {
			return nil, invalid(nil, "`%s` does not appear to be a valid cursor.", c)
		}
		hi = max(min(i, len(all)), lo)
	}
	first, hasFirst := a.int("first")
	last, hasLast := a.int("last")
	for _, n := range []struct {
		name string
		v    int
		set  bool
	}{{"first", first, hasFirst}, {"last", last, hasLast}} {
		if n.set && (n.v < 0 || n.v > maxPage) {
			return nil, &queryError{code: "EXCESSIVE_PAGINATION", msg: fmt.Sprintf("Requesting %d records on the `%s` connection exceeds the `%s` limit of %d records.", n.v, field, n.name, maxPage)}
		}
	}
	c := &connection{typ: typ, field: field, total: len(all), bounded: hasFirst || hasLast}
	start, end := lo, hi
	if hasFirst && end-start > first {
		end = start + first
	}
	if hasLast && end-start > last {
		start = end - last
	}
	c.page = all[start:end]
	c.start = start
	c.hasNext = end < hi || (hi < len(all) && a.has("before"))
	c.hasPrev = start > lo || (lo > 0 && a.has("after"))
	return c, nil
}

func (c *connection) nodes() ([]any, error) {
	if !c.bounded {
		return nil, &queryError{code: "MISSING_PAGINATION_BOUNDARIES", msg: fmt.Sprintf("You must provide a `first` or `last` value to properly paginate the `%s` connection.", c.field)}
	}
	return c.page, nil
}

func (c *connection) edges() ([]any, error) {
	nodes, err := c.nodes()
	if err != nil {
		return nil, err
	}
	out := make([]any, len(nodes))
	for i, n := range nodes {
		out[i] = &edge{typ: strings.TrimSuffix(c.typ, "Connection") + "Edge", node: n, cursor: cursor(c.start + i)}
	}
	return out, nil
}

func (c *connection) pageInfo() *pageInfo {
	p := &pageInfo{hasNext: c.hasNext, hasPrev: c.hasPrev}
	if len(c.page) > 0 {
		s, e := cursor(c.start), cursor(c.start+len(c.page)-1)
		p.startCursor, p.endCursor = &s, &e
	}
	return p
}

// toAny makes a []any of a typed slice.
func toAny[T any](s []T) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

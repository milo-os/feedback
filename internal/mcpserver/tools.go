package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/html"
	"golang.org/x/sync/errgroup"

	similarposts "go.miloapis.com/feedback/internal/similar"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// Tool names. Patch offers the feedback ones as "feedback__<name>" and the
// security ones as "security__<name>".
const (
	ToolSearch = "search"
	ToolGet    = "get"
	ToolVote   = "vote"
	ToolUnvote = "unvote"
	ToolSubmit = "submit"
	ToolMine   = "mine"

	ToolSecurityReport = "report"
	ToolSecurityMine   = "mine"
)

var (
	// FeedbackTools is every tool MCPPath offers.
	FeedbackTools = []string{ToolSearch, ToolGet, ToolVote, ToolUnvote, ToolSubmit, ToolMine}
	// SecurityTools is every tool SecurityMCPPath offers.
	SecurityTools = []string{ToolSecurityReport, ToolSecurityMine}
	// AllTools names every tool as its metrics do: the security tools have a
	// prefix, because both servers have a "mine".
	AllTools = []string{ToolSearch, ToolGet, ToolVote, ToolUnvote, ToolSubmit, ToolMine, "security_" + ToolSecurityReport, "security_" + ToolSecurityMine}
)

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 25
	maxQueryRunes      = 500
	// Similar posts shown with a draft, from the best few search results.
	similarLimit  = 3
	similarSearch = 10
	// maxFollowed is how many followed posts mine reads.
	maxFollowed = 50
	// maxBodyRunes caps a post's body in get.
	maxBodyRunes = 6000
	maxWorkItems = 20
	summaryRunes = 300
	// fetchWorkers is how many posts are read from Milo at once.
	fetchWorkers = 6

	maxTitleRunes = 200
	maxBodyInput  = 20000
)

type tools struct {
	resolve func() (*caller, error)
	now     func() time.Time
	version string
	metrics *Metrics
}

// answer is what a tool returns: a value for the model, or a message saying
// why there isn't one.
type answer struct {
	value  any
	text   string
	result string
}

func done(v any) answer    { return answer{value: v, result: resultOK} }
func drafted(v any) answer { return answer{value: v, result: resultDraft} }

// refused is an answer about the caller's input or state.
func refused(format string, args ...any) answer {
	return answer{text: fmt.Sprintf(format, args...), result: resultRefused}
}

// admissionDenial is how Kubernetes prefixes a webhook's reason.
const admissionDenial = " denied the request: "

// failed words a Milo failure for the assistant to pass on.
func failed(err error) answer {
	if errors.Is(err, context.DeadlineExceeded) {
		return answer{text: "Datum Cloud took too long to answer. Try again shortly.", result: resultError}
	}
	apiErr, ok := errors.AsType[*apiError](err)
	if !ok {
		// A transport error carries the request's URL, which has the
		// person's ID in it; the log keeps it and the model doesn't get it.
		log.Error(err, "Request to Milo failed")
		return answer{text: "Couldn't reach the feedback service. Try again shortly.", result: resultError}
	}
	msg := apiErr.Message
	if _, reason, ok := strings.Cut(msg, admissionDenial); ok {
		msg = reason
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		return answer{text: "Datum Cloud didn't accept the person's session. Ask them to sign in again.", result: resultError}
	case http.StatusForbidden:
		if msg == "" {
			msg = "This account can't use feedback."
		}
		return refused("%s", msg)
	case http.StatusTooManyRequests:
		if msg == "" {
			msg = "Too many requests."
		}
		if apiErr.RetryAfter != "" {
			msg += fmt.Sprintf(" Try again in %s seconds.", apiErr.RetryAfter)
		}
		return refused("%s", msg)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if msg != "" {
			return refused("%s", msg)
		}
	}
	if apiErr.Status >= 500 {
		return answer{text: "The feedback service isn't available right now. Try again shortly.", result: resultError}
	}
	return answer{text: "Datum Cloud refused the request: " + apiErr.Error(), result: resultError}
}

func errorResult(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}
}

func jsonResult(output any) (*mcp.CallToolResult, any, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	// Titles and bodies are text for a model, not for a web page: "&" stays
	// "&" instead of becoming "\u0026".
	enc.SetEscapeHTML(false)
	if err := enc.Encode(output); err != nil {
		return errorResult(fmt.Sprintf("Failed to format results: %v", err)), nil, nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.TrimSpace(b.String())}}}, nil, nil
}

// addTool registers a tool that runs as the caller, bounded by
// ToolCallTimeout and counted under label.
func addTool[In any](s *mcp.Server, t *tools, label string, tool *mcp.Tool, handler func(context.Context, *caller, In) answer) {
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, ToolCallTimeout)
		defer cancel()
		var a answer
		if c, err := t.resolve(); err != nil {
			a = answer{text: err.Error(), result: resultError}
		} else {
			a = handler(ctx, c, args)
		}
		t.metrics.observe(label, a.result, time.Since(start))
		if a.result == resultRefused || a.result == resultError {
			return errorResult(a.text), nil, nil
		}
		return jsonResult(a.value)
	})
}

func readOnly() *mcp.ToolAnnotations { return &mcp.ToolAnnotations{ReadOnlyHint: true} }

// writes marks a tool that changes something. Voting twice is one vote;
// sending twice is two submissions.
func writes(idempotent bool) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{DestructiveHint: &no, IdempotentHint: idempotent}
}

// SearchArgs are search's arguments.
type SearchArgs struct {
	Query string `json:"query" jsonschema:"What to look for, in a few words, e.g. wildcard hostnames on load balancers."`
	Limit int    `json:"limit,omitempty" jsonschema:"How many posts to return, 1 to 25. Defaults to 10."`
}

// PostArgs name one post.
type PostArgs struct {
	Post string `json:"post" jsonschema:"The post's name, e.g. datum-cloud.enhancements.913, as search returns it. The GitHub issue as org/repo#number works too."`
}

// SubmitArgs are submit's arguments.
type SubmitArgs struct {
	Kind         string `json:"kind,omitempty" jsonschema:"What it is: idea (the default), bug or other."`
	Title        string `json:"title" jsonschema:"A one-line summary, up to 200 characters."`
	Body         string `json:"body" jsonschema:"The details, in the person's own words: what they want or what went wrong, and why it matters to them."`
	ConfirmToken string `json:"confirmToken,omitempty" jsonschema:"Leave out on the first call. On the second, the confirmToken the first call returned, once the person has confirmed the draft in a message of their own."`
}

// MineArgs are mine's arguments; it takes none.
type MineArgs struct{}

func registerFeedbackTools(s *mcp.Server, t *tools) {
	addTool(s, t, ToolSearch, &mcp.Tool{
		Name: ToolSearch,
		Description: "Search Datum Cloud's public feedback posts by keyword, best match first: the feature requests, " +
			"ideas and bugs people have asked for, with each one's status, where it is in delivery, its votes and " +
			"whether the person has voted for it. Use it to answer whether something has been asked for or is " +
			"planned, and to find a post to vote for.",
		Annotations: readOnly(),
	}, t.search)

	addTool(s, t, ToolGet, &mcp.Tool{
		Name: ToolGet,
		Description: "One feedback post in full: what it asks for, its status and votes, whether the person voted " +
			"for it or follows it, and its delivery history with the work behind it.",
		Annotations: readOnly(),
	}, t.get)

	addTool(s, t, ToolVote, &mcp.Tool{
		Name: ToolVote,
		Description: "Vote for a feedback post as the person. They also follow the post from then on, so they hear " +
			"when it moves. Only when they ask to vote for a specific post.",
		Annotations: writes(true),
	}, t.vote)

	addTool(s, t, ToolUnvote, &mcp.Tool{
		Name: ToolUnvote,
		Description: "Take the person's vote off a feedback post. Only when they ask to. They still follow the post " +
			"afterwards, so they still hear when it moves.",
		Annotations: writes(true),
	}, t.unvote)

	addTool(s, t, ToolSubmit, &mcp.Tool{
		Name: ToolSubmit,
		Description: "Send the person's feedback to Datum staff: an idea, a bug or anything else about Datum Cloud. " +
			"It is private. Staff review everything, and only a post they write from it, without the person's name " +
			"or organization, can become public. " +
			"It takes two calls. The first returns the draft, posts that look similar and a confirmToken, and sends " +
			"nothing. Show the person the draft, and send it only after they confirm in a message of their own, by " +
			"calling again with the same kind, title and body and that confirmToken. " +
			"Never use this for a vulnerability or anything that could be a security problem: use security__report, " +
			"which goes privately to the Security Team. Never put passwords, tokens or keys in feedback.",
		Annotations: writes(false),
	}, t.submit)

	addTool(s, t, ToolMine, &mcp.Tool{
		Name: ToolMine,
		Description: "What is happening with the person's feedback: what they sent and where it is in review, and " +
			"the posts they follow, each with its status, delivery stage and last change. Use it for questions " +
			"like \"what's happening with my requests?\".",
		Annotations: readOnly(),
	}, t.mine)
}

// postOut is a post as the list tools describe it.
type postOut struct {
	Name          string `json:"name"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	DeliveryStage string `json:"deliveryStage,omitempty"`
	Votes         int32  `json:"votes"`
	YouVoted      bool   `json:"youVoted"`
	Summary       string `json:"summary,omitempty"`
	URL           string `json:"url,omitempty"`
}

func summarize(post *v1.Post, voted bool) postOut {
	out := postOut{
		Name:     post.Name,
		Title:    post.Status.Title,
		Status:   string(post.Status.State),
		Votes:    post.Status.Votes.Total,
		YouVoted: voted,
		Summary:  truncate(post.Status.Summary, summaryRunes),
	}
	if out.Status == "" {
		out.Status = string(v1.PostStateNone)
	}
	if post.Status.Delivery != nil {
		out.DeliveryStage = string(post.Status.Delivery.Stage)
	}
	if post.Status.GitHub != nil {
		out.URL = post.Status.GitHub.URL
	}
	return out
}

func truncate(s string, runes int) string {
	if utf8.RuneCountInString(s) <= runes {
		return s
	}
	return string([]rune(s)[:runes]) + "…"
}

var (
	postNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.[a-z0-9._-]+\.[0-9]+$`)
	issueRefPattern = regexp.MustCompile(`^(?:https://github\.com/)?([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)(?:#|/issues/)([0-9]+)$`)
)

// postName is the post a tool argument names: its name, or the GitHub issue
// behind it as org/repo#number or its URL.
func postName(arg string) (string, bool) {
	arg = strings.TrimSpace(arg)
	if m := issueRefPattern.FindStringSubmatch(arg); m != nil {
		arg = m[1] + "." + m[2] + "." + m[3]
	}
	arg = strings.ToLower(arg)
	return arg, postNamePattern.MatchString(arg)
}

func badPostName(arg string) answer {
	return refused("%q isn't a post. Posts are named like datum-cloud.enhancements.913; search returns each post's name.", arg)
}

func noSuchPost(name string) answer {
	return refused("There is no post named %s, or it isn't public.", name)
}

// posts reads the named posts, keeping their order and leaving out any that
// aren't there or that the caller can't see.
func (c *caller) posts(ctx context.Context, names []string) ([]*v1.Post, error) {
	found := make([]*v1.Post, len(names))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(fetchWorkers)
	for i, name := range names {
		g.Go(func() error {
			post, err := c.milo.getPost(ctx, name)
			if errors.Is(err, errNotFound) {
				return nil
			}
			found[i] = post
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make([]*v1.Post, 0, len(found))
	for _, post := range found {
		if post != nil {
			out = append(out, post)
		}
	}
	return out, nil
}

// votedPosts is the set of posts the caller has voted for.
func (c *caller) votedPosts(ctx context.Context) (map[string]bool, error) {
	votes, err := c.milo.listVotes(ctx)
	if err != nil {
		return nil, err
	}
	voted := make(map[string]bool, len(votes))
	for _, vote := range votes {
		voted[vote.Spec.PostRef.Name] = true
	}
	return voted, nil
}

// find searches posts and reads what it finds, best first.
func (c *caller) find(ctx context.Context, query string, limit int) ([]postOut, error) {
	names, err := c.milo.searchPosts(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	posts, err := c.posts(ctx, names)
	if err != nil {
		return nil, err
	}
	voted, err := c.votedPosts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]postOut, 0, len(posts))
	for _, post := range posts {
		out = append(out, summarize(post, voted[post.Name]))
	}
	return out, nil
}

type searchOut struct {
	Posts []postOut `json:"posts"`
	Note  string    `json:"note,omitempty"`
}

func (t *tools) search(ctx context.Context, c *caller, args SearchArgs) answer {
	query := strings.Join(strings.Fields(args.Query), " ")
	if query == "" {
		return refused("query is required: say what to look for in a few words.")
	}
	query = string([]rune(query)[:min(utf8.RuneCountInString(query), maxQueryRunes)])
	limit := args.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	limit = min(limit, maxSearchLimit)
	posts, err := c.find(ctx, query, limit)
	if err != nil {
		if apiErr, ok := errors.AsType[*apiError](err); ok && apiErr.Status == http.StatusForbidden {
			return refused("Search isn't available to this account yet.")
		}
		return failed(err)
	}
	out := searchOut{Posts: posts}
	if len(posts) == 0 {
		out.Posts = []postOut{}
		out.Note = "No posts matched. Try other words, or the person can send this as new feedback with submit."
	}
	return done(out)
}

type workItemOut struct {
	Kind  string `json:"kind"`
	Ref   string `json:"ref"`
	Title string `json:"title,omitempty"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
}

type stageChange struct {
	Stage string `json:"stage"`
	At    string `json:"at"`
	Cause string `json:"cause,omitempty"`
}

type deliveryOut struct {
	Stage     string        `json:"stage,omitempty"`
	History   []stageChange `json:"history,omitempty"`
	WorkTotal int32         `json:"workItems,omitempty"`
	WorkDone  int32         `json:"workItemsDone,omitempty"`
	Work      []workItemOut `json:"work,omitempty"`
}

type postDetail struct {
	postOut
	YouFollow  bool         `json:"youFollow"`
	Categories []string     `json:"categories,omitempty"`
	Release    string       `json:"release,omitempty"`
	MergedInto string       `json:"mergedInto,omitempty"`
	Body       string       `json:"body,omitempty"`
	Delivery   *deliveryOut `json:"delivery,omitempty"`
	Notes      []string     `json:"notes,omitempty"`
}

func (t *tools) get(ctx context.Context, c *caller, args PostArgs) answer {
	name, ok := postName(args.Post)
	if !ok {
		return badPostName(args.Post)
	}
	post, err := c.milo.getPost(ctx, name)
	if errors.Is(err, errNotFound) {
		return noSuchPost(name)
	} else if err != nil {
		return failed(err)
	}
	voted, err := c.milo.has(ctx, "votes", name)
	if err != nil {
		return failed(err)
	}
	follows, err := c.milo.has(ctx, "subscriptions", name)
	if err != nil {
		return failed(err)
	}
	out := postDetail{
		postOut:    summarize(post, voted),
		YouFollow:  follows,
		Categories: post.Status.Categories,
		Release:    post.Status.Release,
		MergedInto: post.Status.MergedInto,
	}
	// The body says everything the summary does.
	out.Summary = ""
	body := htmlText(post.Status.BodyHTML)
	if body == "" {
		body = post.Status.Summary
	}
	if utf8.RuneCountInString(body) > maxBodyRunes {
		out.Notes = append(out.Notes, "The body is long and was cut short; the post's url has all of it.")
	}
	out.Body = truncate(body, maxBodyRunes)
	if d := post.Status.Delivery; d != nil {
		delivery := deliveryOut{Stage: string(d.Stage)}
		for _, event := range d.History {
			delivery.History = append(delivery.History, stageChange{Stage: string(event.Stage), At: event.At.UTC().Format(time.RFC3339), Cause: event.Cause})
		}
		if w := d.Work; w != nil {
			delivery.WorkTotal, delivery.WorkDone = w.Total, w.Done
			for i, item := range w.Items {
				if i == maxWorkItems {
					out.Notes = append(out.Notes, fmt.Sprintf("Only the first %d of %d pieces of work are listed.", maxWorkItems, len(w.Items)))
					break
				}
				delivery.Work = append(delivery.Work, workItemOut{Kind: item.Kind, Ref: item.Ref, Title: item.Title, State: item.State, URL: item.URL})
			}
		}
		out.Delivery = &delivery
	}
	return done(out)
}

type voteOut struct {
	Post     string `json:"post"`
	Title    string `json:"title,omitempty"`
	YouVoted bool   `json:"youVoted"`
	Note     string `json:"note"`
}

func (t *tools) vote(ctx context.Context, c *caller, args PostArgs) answer {
	name, ok := postName(args.Post)
	if !ok {
		return badPostName(args.Post)
	}
	post, err := c.milo.getPost(ctx, name)
	if errors.Is(err, errNotFound) {
		return noSuchPost(name)
	} else if err != nil {
		return failed(err)
	}
	if target := post.Status.MergedInto; target != "" {
		return refused("%s was closed as a duplicate of %s. Vote for %s instead.", name, target, target)
	}
	out := voteOut{Post: name, Title: post.Status.Title, YouVoted: true}
	switch err := c.milo.createVote(ctx, name); {
	case errors.Is(err, errExists):
		out.Note = "They had already voted for this post, so nothing changed."
	case errors.Is(err, errNotFound):
		return noSuchPost(name)
	case err != nil:
		return failed(err)
	default:
		out.Note = "Their vote is counted, and they follow this post now: they'll hear when it moves."
	}
	return done(out)
}

func (t *tools) unvote(ctx context.Context, c *caller, args PostArgs) answer {
	name, ok := postName(args.Post)
	if !ok {
		return badPostName(args.Post)
	}
	out := voteOut{Post: name}
	switch err := c.milo.deleteVote(ctx, name); {
	case errors.Is(err, errNotFound):
		out.Note = "They hadn't voted for this post, so nothing changed."
	case err != nil:
		return failed(err)
	default:
		out.Note = "Their vote is removed. They still follow the post; they can stop with `datumctl feedback unfollow " + name + "`."
	}
	return done(out)
}

// submitDraft is what the person confirms. Its fields are everything a
// confirm token covers.
type submitDraft struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type submitDraftOut struct {
	Sent           bool        `json:"sent"`
	Draft          submitDraft `json:"draft"`
	SimilarPosts   []postOut   `json:"similarPosts,omitempty"`
	AlreadyShipped []postOut   `json:"alreadyShipped,omitempty"`
	ConfirmToken   string      `json:"confirmToken"`
	ExpiresAt      string      `json:"expiresAt"`
	Next           string      `json:"next"`
	Notes          []string    `json:"notes,omitempty"`
}

type submittedOut struct {
	Sent       bool   `json:"sent"`
	Submission string `json:"submission"`
	Review     string `json:"review"`
	Note       string `json:"note"`
}

const submitNext = "Nothing has been sent. Show the person this draft, and any similar posts. If a similar post " +
	"already covers it, offer to vote for that post instead. Send only after the person says yes in a message of " +
	"their own: call submit again with the same kind, title and body, and this confirmToken. If they want changes, " +
	"call submit with the new text and no confirmToken to get a new draft."

func (t *tools) submit(ctx context.Context, c *caller, args SubmitArgs) answer {
	draft := submitDraft{
		Kind:  strings.ToLower(strings.TrimSpace(args.Kind)),
		Title: strings.TrimSpace(args.Title),
		Body:  strings.TrimSpace(args.Body),
	}
	if draft.Kind == "" {
		draft.Kind = string(v1.SubmissionKindIdea)
	}
	switch v1.SubmissionKind(draft.Kind) {
	case v1.SubmissionKindIdea, v1.SubmissionKindBug, v1.SubmissionKindOther:
	default:
		return refused("kind %q isn't one of idea, bug or other.", args.Kind)
	}
	if msg := checkLength("title", draft.Title, maxTitleRunes); msg != "" {
		return refused("%s", msg)
	}
	if msg := checkLength("body", draft.Body, maxBodyInput); msg != "" {
		return refused("%s", msg)
	}
	user, err := c.milo.userID(ctx)
	if err != nil {
		return failed(err)
	}

	var notes []string
	if args.ConfirmToken != "" {
		switch err := checkConfirmToken(args.ConfirmToken, c.token, user, ToolSubmit, draft, t.now()); {
		case err == nil:
			return t.sendSubmission(ctx, c, draft)
		case errors.Is(err, errDraftExpired):
			notes = append(notes, "That confirmation is more than 15 minutes old, so nothing was sent. Here is the draft again to confirm.")
		case errors.Is(err, errDraftChanged):
			notes = append(notes, "That confirmToken isn't for this exact draft, so nothing was sent. Here is the draft as it would be sent, to confirm again.")
		default:
			return answer{text: "Couldn't check the confirmation. Nothing was sent.", result: resultError}
		}
	}

	out := submitDraftOut{Draft: draft, Next: submitNext, Notes: notes}
	open, shipped, err := c.similar(ctx, draft.Title, draft.Body)
	if err != nil {
		if ctx.Err() != nil {
			return failed(err)
		}
		// Search being down shouldn't stop someone sending feedback.
		out.Notes = append(out.Notes, "Couldn't look for similar posts just now, so none are listed.")
	}
	out.SimilarPosts, out.AlreadyShipped = open, shipped
	expires := t.now().Add(confirmTTL)
	if out.ConfirmToken, err = confirmToken(c.token, user, ToolSubmit, draft, expires); err != nil {
		return answer{text: "Couldn't prepare the draft. Nothing was sent.", result: resultError}
	}
	out.ExpiresAt = expires.UTC().Format(time.RFC3339)
	return drafted(out)
}

func (t *tools) sendSubmission(ctx context.Context, c *caller, draft submitDraft) answer {
	submissionContext := map[string]any{
		"client":        string(v1.ClientPatch),
		"clientVersion": truncate("feedback-mcp@"+t.version, 128),
	}
	if c.project != "" {
		submissionContext["project"] = c.project
	}
	// Milo sets userRef from the request.
	sub, err := c.milo.createSubmission(ctx, map[string]any{
		"kind":    draft.Kind,
		"title":   draft.Title,
		"body":    draft.Body,
		"context": submissionContext,
	})
	if err != nil {
		return failed(err)
	}
	return done(submittedOut{
		Sent:       true,
		Submission: sub.Name,
		Review:     reviewLabel(v1.SubmissionPhasePendingReview),
		Note: "Sent. Datum staff review everything that comes in. If they accept it they write a public post " +
			"from it, without the person's name or organization, and the person votes for and follows that post " +
			"automatically. mine shows where it is.",
	})
}

func checkLength(field, value string, limit int) string {
	n := utf8.RuneCountInString(value)
	switch {
	case n == 0:
		return field + " is required."
	case n > limit:
		return fmt.Sprintf("%s is %d characters; the most it can be is %d.", field, n, limit)
	}
	return ""
}

// similar finds the posts about the same thing as a draft: the open ones,
// which the person could vote for instead, and the ones that already shipped.
func (c *caller) similar(ctx context.Context, title, body string) (open, shipped []postOut, err error) {
	query := similarposts.Query(title, body)
	if query == "" {
		return nil, nil, nil
	}
	posts, err := c.find(ctx, query, similarSearch)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range posts {
		if len(open)+len(shipped) == similarLimit {
			break
		}
		if !similarposts.Matches(title, body, p.Title) {
			continue
		}
		switch v1.PostState(p.Status) {
		case v1.PostStateClosed:
		case v1.PostStateShipped:
			shipped = append(shipped, p)
		default:
			open = append(open, p)
		}
	}
	return open, shipped, nil
}

type submissionOut struct {
	Name   string `json:"name"`
	Sent   string `json:"sent"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Review string `json:"review"`
	// Reason is why it wasn't accepted.
	Reason string `json:"reason,omitempty"`
	// Post is the public post it became or was merged into.
	Post string `json:"post,omitempty"`
}

type followedOut struct {
	postOut
	LastChange string `json:"lastChange,omitempty"`
	// Why is how they came to follow it: voted, submitted, merged or manual.
	Why string `json:"why,omitempty"`
}

type mineOut struct {
	FeedbackYouSent []submissionOut `json:"feedbackYouSent"`
	PostsYouFollow  []followedOut   `json:"postsYouFollow"`
	Notes           []string        `json:"notes,omitempty"`
}

func reviewLabel(phase v1.SubmissionPhase) string {
	switch phase {
	case v1.SubmissionPhaseApproved:
		return "accepted: it is now a public post"
	case v1.SubmissionPhaseMerged:
		return "merged into an existing post"
	case v1.SubmissionPhaseRejected:
		return "not accepted"
	}
	return "in review"
}

func (t *tools) mine(ctx context.Context, c *caller, _ MineArgs) answer {
	subs, err := c.milo.listSubmissions(ctx)
	if err != nil {
		return failed(err)
	}
	follows, err := c.milo.listSubscriptions(ctx)
	if err != nil {
		return failed(err)
	}
	out := mineOut{FeedbackYouSent: []submissionOut{}, PostsYouFollow: []followedOut{}}

	sort.SliceStable(subs, func(i, j int) bool { return subs[j].CreationTimestamp.Before(&subs[i].CreationTimestamp) })
	for _, sub := range subs {
		item := submissionOut{
			Name:   sub.Name,
			Sent:   sub.CreationTimestamp.UTC().Format(time.DateOnly),
			Kind:   string(sub.Spec.Kind),
			Title:  sub.Spec.Title,
			Review: reviewLabel(sub.Status.Phase),
		}
		if sub.Status.Phase == v1.SubmissionPhaseRejected {
			item.Reason = sub.Status.Reason
		}
		if sub.Status.PostRef != nil {
			item.Post = sub.Status.PostRef.Name
		}
		out.FeedbackYouSent = append(out.FeedbackYouSent, item)
	}

	// The follows made most recently first.
	sort.SliceStable(follows, func(i, j int) bool {
		return follows[j].CreationTimestamp.Before(&follows[i].CreationTimestamp)
	})
	if len(follows) > maxFollowed {
		out.Notes = append(out.Notes, fmt.Sprintf("They follow %d posts; only the %d followed most recently are listed.", len(follows), maxFollowed))
		follows = follows[:maxFollowed]
	}
	names := make([]string, 0, len(follows))
	why := make(map[string]string, len(follows))
	for _, follow := range follows {
		names = append(names, follow.Spec.PostRef.Name)
		why[follow.Spec.PostRef.Name] = string(follow.Spec.Reason)
	}
	posts, err := c.posts(ctx, names)
	if err != nil {
		return failed(err)
	}
	var voted map[string]bool
	if len(posts) > 0 {
		if voted, err = c.votedPosts(ctx); err != nil {
			return failed(err)
		}
	}
	for _, post := range posts {
		item := followedOut{postOut: summarize(post, voted[post.Name]), Why: why[post.Name]}
		item.Summary = ""
		if at := lastChange(post); !at.IsZero() {
			item.LastChange = at.UTC().Format(time.DateOnly)
		}
		out.PostsYouFollow = append(out.PostsYouFollow, item)
	}
	if len(out.FeedbackYouSent) == 0 && len(out.PostsYouFollow) == 0 {
		out.Notes = append(out.Notes, "They haven't sent any feedback or followed any posts yet.")
	}
	return done(out)
}

// lastChange is when a post last moved in delivery, or when its issue last
// changed if it hasn't.
func lastChange(post *v1.Post) time.Time {
	if d := post.Status.Delivery; d != nil && len(d.History) > 0 {
		latest := d.History[0].At.Time
		for _, event := range d.History[1:] {
			if event.At.After(latest) {
				latest = event.At.Time
			}
		}
		return latest
	}
	if gh := post.Status.GitHub; gh != nil {
		return gh.UpdatedAt.Time
	}
	return time.Time{}
}

// htmlText is the text of a post's sanitised HTML body, with a line break
// after each block.
func htmlText(body string) string {
	if body == "" {
		return ""
	}
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(body))
	for {
		switch z.Next() {
		case html.ErrorToken:
			lines := strings.Split(b.String(), "\n")
			kept := lines[:0]
			blank := false
			for _, line := range lines {
				line = strings.TrimRight(line, " \t")
				if strings.TrimSpace(line) == "" {
					if blank {
						continue
					}
					blank = true
				} else {
					blank = false
				}
				kept = append(kept, line)
			}
			return strings.TrimSpace(strings.Join(kept, "\n"))
		case html.TextToken:
			b.Write(z.Text())
		case html.StartTagToken, html.SelfClosingTagToken:
			switch tag, _ := z.TagName(); string(tag) {
			case "br":
				b.WriteByte('\n')
			case "li":
				b.WriteString("- ")
			}
		case html.EndTagToken:
			switch tag, _ := z.TagName(); string(tag) {
			case "p", "div", "li", "ul", "ol", "pre", "blockquote", "tr", "table", "h1", "h2", "h3", "h4", "h5", "h6":
				b.WriteByte('\n')
			}
		}
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

const (
	// maxAttachments and maxAttachmentSize are the service's limits, checked
	// here so a file that can't be sent is refused before anything is.
	maxAttachments    = 5
	maxAttachmentSize = 10 << 20
	// similarLimit is how many similar posts are shown before sending, and
	// similarSearch how many are asked for, since closed ones are left out.
	similarLimit  = 3
	similarSearch = 10
	// similarBody is how much of the body joins the title in the search for
	// similar posts.
	similarBody = 200
)

// binaryTypes are the non-text files feedback-uploads accepts, as their
// content is detected.
var binaryTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"}

// attachment is a file read from disk, ready to upload.
type attachment struct {
	name, contentType string
	data              []byte
}

// readAttachments reads the files named by --attach and works out each
// one's type the way feedback-uploads checks it: images and PDFs by their
// content, anything else as UTF-8 text.
func readAttachments(paths []string) ([]attachment, error) {
	if len(paths) > maxAttachments {
		return nil, usageErrorf("at most %d files can be attached, not %d", maxAttachments, len(paths))
	}
	out := make([]attachment, 0, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, usageErrorf("can't read %s: %v", path, errors.Unwrap(err))
		}
		if info.IsDir() {
			return nil, usageErrorf("%s is a directory; attach files", path)
		}
		if info.Size() > maxAttachmentSize {
			return nil, usageErrorf("%s is larger than %d MiB, the most an attachment can be", path, maxAttachmentSize>>20)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, usageErrorf("can't read %s: %v", path, errors.Unwrap(err))
		}
		if len(data) == 0 {
			return nil, usageErrorf("%s is empty", path)
		}
		name := filepath.Base(path)
		contentType := http.DetectContentType(data)
		switch {
		case slices.Contains(binaryTypes, contentType):
		case !utf8.Valid(data):
			return nil, usageErrorf("%s can't be attached: files must be PNG, JPEG, GIF, WebP, PDF, text or JSON", path)
		case strings.EqualFold(filepath.Ext(name), ".json"):
			contentType = "application/json"
		default:
			contentType = "text/plain"
		}
		out = append(out, attachment{name: name, contentType: contentType, data: data})
	}
	return out, nil
}

// uploadAll uploads the attachments for a submission or a report.
func uploadAll(ctx context.Context, client api, t *terminal, resource string, files []attachment) ([]v1.AttachmentReference, error) {
	var refs []v1.AttachmentReference
	for _, f := range files {
		t.note("Uploading %s…", f.name)
		ref, err := client.upload(ctx, resource, f.name, f.contentType, f.data)
		if err != nil {
			return nil, err
		}
		refs = append(refs, v1.AttachmentReference{UploadRef: ref.UploadRef})
	}
	return refs, nil
}

// readText is the text of a --x / --x-file pair: the flag's value, the
// file's contents, or stdin for "-".
func readText(cmd *cobra.Command, what, value, file string) (string, error) {
	if value != "" && file != "" {
		return "", usageErrorf("use --%s or --%s-file, not both", what, what)
	}
	if file == "" {
		return strings.TrimSpace(value), nil
	}
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return "", usageErrorf("can't read --%s-file: %v", what, err)
	}
	if !utf8.Valid(data) {
		return "", usageErrorf("--%s-file must be text", what)
	}
	return strings.TrimSpace(string(data)), nil
}

type submitOptions struct {
	title, body, bodyFile, kind string
	attach                      []string
	yes                         bool
}

// submitted is what submit prints.
type submitted struct {
	// Submission is the name of what was sent; empty when the caller voted
	// for a similar post instead.
	Submission string `json:"submission,omitempty"`
	Phase      string `json:"phase,omitempty"`
	// VotedFor is the similar post the caller voted for instead of sending.
	VotedFor string `json:"votedFor,omitempty"`
}

func newSubmitCommand(out io.Writer, newAPI func() (api, error), t *terminal) *cobra.Command {
	opts := submitOptions{}
	cmd := &cobra.Command{
		Use:   "submit",
		Short: "Send feedback: an idea, a problem, or anything else",
		Long: `Send feedback to Datum. It is private: only you and Datum staff can read it.
Staff review everything that is sent. If they accept it, they write a public
post from it, without your name, organization or attachments, and you vote
for and follow that post automatically.

Before sending, it looks for posts that already cover the same thing and
shows them, so you can vote for one of those instead. Without a terminal to
ask on, it stops and lists them; pass --yes to send yours anyway.

Don't send a security problem here. Use "datumctl feedback security report",
which goes straight to the Security Team and is never made public.`,
		Example: `  # An idea
  datumctl feedback submit --title "Wildcard hostnames on load balancers" \
    --body "I'd like *.example.com to reach one load balancer."

  # A problem, with notes from a file and a log attached
  datumctl feedback submit --kind bug --title "Workload stuck provisioning" \
    --body-file notes.md --attach err.log

  # From a script or an agent, sending even if similar posts exist
  echo "$NOTES" | datumctl feedback submit --title "..." --body-file - --yes`,
		Args: cobra.NoArgs,
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "A one-line summary (required)")
	cmd.Flags().StringVar(&opts.body, "body", "", "The details")
	cmd.Flags().StringVar(&opts.bodyFile, "body-file", "", "Read the details from this file, or - for standard input")
	cmd.Flags().StringVar(&opts.kind, "kind", string(v1.SubmissionKindIdea), "What it is: idea, bug or other")
	cmd.Flags().StringArrayVar(&opts.attach, "attach", nil, "Attach a file, up to 5: PNG, JPEG, GIF, WebP, PDF, text or JSON, 10 MiB each")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Send without checking for similar posts first")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		format, err := outputFormat(cmd)
		if err != nil {
			return err
		}
		title := strings.TrimSpace(opts.title)
		if title == "" {
			return usageErrorf("--title is required")
		}
		body, err := readText(cmd, "body", opts.body, opts.bodyFile)
		if err != nil {
			return err
		}
		if body == "" {
			return usageErrorf("say more with --body or --body-file")
		}
		kind := v1.SubmissionKind(strings.ToLower(opts.kind))
		switch kind {
		case v1.SubmissionKindIdea, v1.SubmissionKindBug, v1.SubmissionKindOther:
		default:
			return usageErrorf("unknown --kind %q; use idea, bug or other", opts.kind)
		}
		files, err := readAttachments(opts.attach)
		if err != nil {
			return err
		}
		client, err := newAPI()
		if err != nil {
			return err
		}
		ctx := cmd.Context()

		if !opts.yes {
			chosen, err := offerSimilar(ctx, client, t, title, body)
			if err != nil {
				return err
			}
			if chosen != nil {
				msg, err := vote(ctx, client, chosen.Name, chosen.Title)
				if err != nil {
					return err
				}
				return emit(out, format, submitted{VotedFor: chosen.Name}, func() error {
					_, _ = fmt.Fprintln(out, msg)
					return nil
				})
			}
		}

		refs, err := uploadAll(ctx, client, t, resourceSubmissions, files)
		if err != nil {
			return err
		}
		org, _ := cmd.Flags().GetString("org")
		project, _ := cmd.Flags().GetString("project")
		sub, err := client.createSubmission(ctx, v1.SubmissionSpec{
			Kind: kind, Title: title, Body: body, Attachments: refs,
			Context: v1.SubmissionContext{
				Client: v1.ClientDatumctl, ClientVersion: client.clientVersion(ctx),
				Organization: org, Project: project,
			},
		})
		if err != nil {
			return fmt.Errorf("sending your feedback: %w", err)
		}
		res := submitted{Submission: sub.Name, Phase: string(v1.SubmissionPhasePendingReview)}
		return emit(out, format, res, func() error {
			_, _ = fmt.Fprintf(out, "Sent as %s. Datum staff review everything that comes in.\n`datumctl feedback mine` shows where it is.\n", sub.Name)
			return nil
		})
	}
	return cmd
}

// similarQuery is the keyword search for posts like a draft: its title and
// the start of its body.
func similarQuery(title, body string) string {
	r := []rune(body)
	if len(r) > similarBody {
		r = r[:similarBody]
	}
	return strings.Join(strings.Fields(title+" "+string(r)), " ")
}

// similarPosts finds the closest posts to a draft, at most similarLimit of
// them: the ones still open, which can be voted for, and the ones already
// shipped, which may be what is being asked for. Closed posts are left out.
func similarPosts(ctx context.Context, client api, title, body string) (open, shipped []postSummary, err error) {
	posts, err := search(ctx, client, similarQuery(title, body), similarSearch)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range posts {
		if len(open)+len(shipped) == similarLimit {
			break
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

// offerSimilar shows the posts that look like the draft. At a terminal it
// asks whether an open one covers it, and returns that post, to vote for
// instead of sending; nil means send. With no one to ask, similar posts stop
// the command, so a script or an agent decides rather than sending a
// duplicate. A search that fails doesn't stop feedback being sent.
func offerSimilar(ctx context.Context, client api, t *terminal, title, body string) (*postSummary, error) {
	open, shipped, err := similarPosts(ctx, client, title, body)
	if err != nil {
		if _, usage := errors.AsType[*usageError](err); usage || ctx.Err() != nil {
			return nil, err
		}
		t.note("Couldn't look for similar posts (%v); sending without that check.", err)
		return nil, nil
	}
	if len(open)+len(shipped) == 0 {
		return nil, nil
	}
	if !t.interactive {
		return nil, usageErrorf("%s", similarRefusal(open, shipped))
	}

	if len(open) > 0 {
		t.note("These posts look similar:\n")
		rows := make([][]string, 0, len(open))
		for i, p := range open {
			rows = append(rows, []string{fmt.Sprintf("  %d.", i+1), p.Name, fmt.Sprintf("%d %s", p.Votes, plural(int(p.Votes), "vote", "votes")), dash(p.Status), truncate(p.Title, titleWidth)})
		}
		if err := printRows(t.err, rows); err != nil {
			return nil, err
		}
	}
	if len(shipped) > 0 {
		heading := "These look similar and have already shipped:\n"
		if len(open) > 0 {
			heading = "\nAlready shipped:\n"
		}
		t.note("%s", heading)
		rows := make([][]string, 0, len(shipped))
		for _, p := range shipped {
			rows = append(rows, []string{"  ", p.Name, truncate(p.Title, titleWidth)})
		}
		if err := printRows(t.err, rows); err != nil {
			return nil, err
		}
	}
	question := "\nEnter a number to vote for that post instead, or press Enter to send your feedback: "
	if len(open) == 0 {
		question = "\nPress Enter to send your feedback, or Ctrl-C to stop: "
	}
	for {
		answer, ok := t.ask(question)
		if !ok {
			return nil, errors.New("nothing was sent: no answer was given")
		}
		if answer == "" || len(open) == 0 {
			return nil, nil
		}
		n, convErr := strconv.Atoi(answer)
		if convErr != nil || n < 1 || n > len(open) {
			t.note("Enter a number from 1 to %d, or press Enter.", len(open))
			continue
		}
		return &open[n-1], nil
	}
}

// similarRefusal is what a script or an agent is told when similar posts
// stop its feedback being sent.
func similarRefusal(open, shipped []postSummary) string {
	var b strings.Builder
	list := func(posts []postSummary) {
		for _, p := range posts {
			fmt.Fprintf(&b, "  %s  %s\n", p.Name, truncate(p.Title, titleWidth))
		}
	}
	if len(open) > 0 {
		fmt.Fprintf(&b, "%d similar %s already %s:\n", len(open), plural(len(open), "post", "posts"), plural(len(open), "exists", "exist"))
		list(open)
	}
	if len(shipped) > 0 {
		if len(open) > 0 {
			b.WriteString("already shipped:\n")
		} else {
			fmt.Fprintf(&b, "%d similar %s already shipped:\n", len(shipped), plural(len(shipped), "post has", "posts have"))
		}
		list(shipped)
	}
	if len(open) > 0 {
		b.WriteString("vote for one with `datumctl feedback vote <post>`, or pass --yes to send yours anyway")
	} else {
		b.WriteString("pass --yes to send yours anyway")
	}
	return b.String()
}

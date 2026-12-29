# milo-feedback

The [datumctl](https://github.com/datum-cloud/datumctl) feedback plugin. It
searches and lists the posts on Datum Cloud's public roadmap, votes for and
follows them, sends feedback for Datum staff to review, and shows what
happened to everything you sent or follow. Security problems have their own
private track, which goes straight to the Security Team.

```sh
datumctl plugin index add milo-os milo-os/cli-plugins
datumctl plugin install milo-os/feedback
```

| Command | Does |
| --- | --- |
| `datumctl feedback search <words>` | Finds posts by keyword, best match first |
| `datumctl feedback list` | Lists posts with their votes, status and delivery stage |
| `datumctl feedback show <post>` | Shows one post, each step of its delivery and the work behind it |
| `datumctl feedback vote <post>` / `unvote` | Votes for a post, which also follows it, or takes the vote back |
| `datumctl feedback follow <post>` / `unfollow` | Follows a post without voting, or stops |
| `datumctl feedback submit` | Sends feedback, after showing posts that already cover it |
| `datumctl feedback mine` | Shows the feedback you sent and the posts you follow |
| `datumctl feedback security report` | Sends a private vulnerability report to the Security Team |
| `datumctl feedback security list` / `show <report>` | Shows your reports and what the Security Team said |
| `datumctl feedback staff user <user-id>` / `organization <name>` | For Datum staff: shows what a user or an organization sent, voted for and follows |

A post is named `<org>.<repo>.<number>` after its GitHub issue, such as
`datum-cloud.enhancements.913`. Commands also take
`datum-cloud/enhancements#913` or the issue's URL.

## Usage

```sh
# Has anyone asked for this already?
datumctl feedback search wildcard hostnames

# The most wanted open posts; what's in progress; what's gaining votes
datumctl feedback list
datumctl feedback list --status in-progress --category deliver
datumctl feedback list --sort trending

# Vote for one, and see how everything you follow is going
datumctl feedback vote datum-cloud.enhancements.913
datumctl feedback mine

# Send your own, with notes from a file and a log attached
datumctl feedback submit --kind bug --title "Workload stuck provisioning" \
  --body-file notes.md --attach err.log
```

```text
NAME                           VOTES   VOTED   STATUS        STAGE       TITLE
datum-cloud.enhancements.912   40      —       planning      planned     Bare Metal Infrastructure service
datum-cloud.enhancements.913   12      yes     in-progress   picked-up   Wildcard hostnames on ALBs

Showing 2 of 154 posts. Use --limit 0 for all of them.
```

- **It's all yours.** Every command except `staff` runs as your datumctl
  session in your own user context in Milo. You see every public post, and only your own votes,
  follows, feedback and reports. `--org` and `--project` only record where
  feedback was sent from.
- **`list`** leaves out posts that have shipped or been closed unless you pass
  `--status` or `--all`. Filters are `--status`, `--stage`, `--category` and
  `--github-org`; sorts are `top` (the default), `trending`, `newest` and
  `changed`.
- **`submit`** sends private feedback: only you and Datum staff can read it.
  Staff review everything. If they accept it, they write a public post from
  it, without your name, organization or attachments, and you vote for and
  follow that post automatically. If it duplicates a post, they merge it and
  you vote for that one instead.
  - Before sending, it looks for posts about the same thing, by the keywords
    in the title and the start of the body, and shows up to three. At a
    terminal you can pick one to vote for instead, or press Enter to send.
    A post that only shares a stray word with yours isn't shown, and with
    nothing to show it sends without asking.
  - Posts that have shipped are listed apart, since the thing may already
    exist; there is nothing to vote for on those. Closed posts are left out.
  - **With no terminal** (a script, a pipe or an agent), similar posts stop
    the command with exit code 2 and a list of them, so whatever is running
    it decides: vote for one, or pass `--yes` to send anyway. `--yes` skips
    the search.
  - `--attach` takes up to 5 files of 10 MiB each: PNG, JPEG, GIF, WebP, PDF,
    text or JSON.
  - The submission records `datumctl`, its version and the plugin's, and the
    active organization and project. None of that goes to GitHub.
- **`mine`** lists what you sent, newest first, with where each is in review
  (in review, accepted, merged or not accepted, with the reason) and the post
  it became, then every post you follow, with its delivery stage, latest
  stage change first.
- **`security report`** never searches posts, and nothing in it is posted,
  shared or sent to an AI model. Don't include passwords, tokens, keys or
  other customers' data. At a terminal it asks before sending; with no
  terminal it sends and marks the report as filed by an agent
  (`context.filedByAgent`), so the Security Team knows.
- **`staff user`** and **`staff organization`** need Datum staff access to
  feedback. They list the submissions, and the posts voted for or followed,
  with where each one stands.
  - An organization covers everything from its current members, plus older
    votes and feedback that name it from people who aren't members now, who
    are marked (`notAMemberNow` in JSON). Feedback names whatever organization
    its sender's client filled in, so treat theirs as unconfirmed. Someone in
    two organizations counts for both.
  - What a submission says is only printed once the security check has passed
    it, because a terminal's output often goes to scripts and AI agents. That
    covers its title, organization, project, the reason it was rejected for,
    and its name if the sender chose it. Read the others in the staff portal.
    Its body is never printed.
  - Staff who can read votes but not submissions still see the posts.
  - Security reports are never included.
- **Output.** `-o json` and `-o yaml` print summaries with stable field
  names, not the API objects. Questions and progress notes go to stderr.
- **Exit codes.** 0 for success, 1 for a failure, 2 for a mistake in how the
  command was called (and for similar posts with no terminal), 130 when
  interrupted.

## How it calls Datum Cloud

datumctl passes the plugin the API host, the credentials helper and the
active organization and project, and nothing else. The plugin:

- asks datumctl for a fresh token before every request, and never stores one;
- asks Milo who the session is with a `SelfSubjectReview`, once per run,
  because a user's context is addressed by their user ID
  (`/apis/iam.miloapis.com/v1alpha1/users/<id>/control-plane`);
- reads posts, and reads and writes votes, follows, submissions and reports,
  in that context, where Milo limits everything owned to its owner;
- reads `staff` lookups at the platform level instead, where only staff have
  access;
- searches with a `ResourceSearchQuery` in the same context, then reads each
  post it finds, since the search index holds no votes or delivery stage;
- uploads attachments to `feedback-uploads`, next to the API
  (`api.datum.net` has `feedback-uploads.datum.net`). Set
  `DATUM_FEEDBACK_UPLOADS_URL` to send them somewhere else.

## Development

The plugin is its own Go module, so the datumctl SDK's dependencies don't
move the operator's. Run its tests and build it from this directory:

```sh
go test ./...
go build -o milo-feedback .
```

To try a build against staging, without installing it, give it what datumctl
would:

```sh
DATUM_API_HOST=api.staging.env.datum.net \
DATUM_CREDENTIALS_HELPER="$(which datumctl)" \
DATUM_ORG=my-org DATUM_PROJECT=my-project \
  ./milo-feedback list
```

Or put it on your `PATH` and run `datumctl plugin trust feedback`, after which
`datumctl feedback` runs it.

Publishing a GitHub release builds it for each platform with goreleaser
(`.goreleaser.yaml`) and opens a pull request bumping `plugins/feedback.yaml`
in the [Milo catalog](https://github.com/milo-os/cli-plugins).

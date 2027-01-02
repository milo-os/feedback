# Feedback

Feedback, votes and roadmap, built in.

`feedback` defines the `feedback.miloapis.com` resources: public roadmap
posts synced from GitHub, votes, submissions, security reports, releases and
changelog entries. They are CRDs installed in Milo, like billing's, so the
website, cloud portal, `datumctl`, Patch and the staff portal all use Milo's
API. The `feedback` operator reconciles them and serves their admission
webhooks, `feedback sync` turns public GitHub issues into posts,
`feedback webhook` queues the GitHub App's webhooks for it, and
`feedback mcp` serves the tools Patch uses.

- Product: [Platform Feedback](https://github.com/datum-cloud/enhancements/blob/main/enhancements/platform/feedback/README.md)
- Design: [Platform Feedback: Architecture](https://github.com/datum-cloud/enhancements/pull/925)
- Tracking: [datum-cloud/enhancements#889](https://github.com/datum-cloud/enhancements/issues/889),
  service and API epic [#943](https://github.com/datum-cloud/enhancements/issues/943)
- Building a client: [datum.net](docs/website.md)

## Status

The CRDs are defined. The operator sets owners and reviewers in admission,
reconciles votes, follows, submission reviews and security reports, and
stores attachments. Activity and search are configured. `feedback-sync`
syncs posts from GitHub issues, releases from milestones and changelog
entries from discussions, on a periodic sweep and from webhooks that
`feedback-webhook` queues, and with `--write-back` creates the issues for
approved submissions and writes vote totals to the project. The rest of
triage (after its security check) is tracked as sub-issues of the epics.

| Resource | Who writes it | Who reads it |
| --- | --- | --- |
| `FeedbackSource` | staff | `feedback-sync` |
| `Post`, `Release`, `ChangelogEntry` | `feedback-sync`; the operator writes post votes and delivery | everyone |
| `Vote`, `Subscription`, `FeedbackProfile` | users, for themselves; the operator | the owner, staff |
| `Submission` | users, for themselves; the operator writes status | the owner, staff |
| `SubmissionReview` | staff decide; the operator writes triage; feedback-sync records the issue it created | staff |
| `SecurityReport` | users, for themselves; the Security Team writes status | the owner, the Security Team |
| `SecurityReportTriage` | the Security Team | the Security Team |
| `SecurityAcknowledgement`, `FeedbackDigest` | the operator | staff, the website |

## Who sees what

Milo stores user-owned resources in one platform-wide collection. Each
user-owned CRD names its owner field with the `iam.miloapis.com/owner-field`
annotation, and Milo limits user-context requests to the caller's objects
([milo-os/milo#1017](https://github.com/milo-os/milo/pull/1017)). `Post`
names `spec.hidden` with `iam.miloapis.com/hidden-field`, so hidden posts are
invisible to anyone without `get` on `posts/hidden`. Fields only staff may
see live on separate staff-only kinds (`SubmissionReview`,
`SecurityReportTriage`), since a CRD can't hide a field from some readers.

Vote and Subscription names are `<post>.<user>`, which gives one per user per
post across the shared collection.

The `owner` admission webhook sets `spec.userRef` on every user-owned kind
from the request: in a user's own context it is always that user. Only the
operator creates them for someone else, and the Security Team logs reports
for external reporters with no owner. The `reviewer` webhook records who
decided on a `SubmissionReview`.

## Votes

- **Admission** (`vote` webhook). A vote or follow needs a post that exists, isn't hidden and isn't merged. A vote also needs a verified email address.
- **`vote` reconciler.** It follows the post for each new voter, then sets `status.subscribed` so a follow the voter deletes isn't recreated. It records the voter's organizations and linked GitHub username in the vote's status; these Milo lookups are best effort, and a vote whose organizations couldn't be read is looked up again every 5 minutes until they can. Votes on a deleted post are marked with `feedback.miloapis.com/orphaned-at` and deleted after 30 days unless the post returns.
- **`post-votes` reconciler.** It counts a post's votes from the cache (indexed by `spec.postRef.name`) and applies `status.votes.{total,datum,linked,trendingScore}` with server-side apply as `feedback-operator`. `github` and `githubReactions` belong to feedback-sync's 👍 sweep (`feedback-sync-reactions`). `total = datum + github - linked`, where `linked` counts people whose 👍 comes from the GitHub account linked to their vote. Posts with a trending score are re-tallied hourly as votes age.
- **`merge` reconciler.** When `status.mergedInto` is set, it gives each voter and follower the same on the target post, unless they already have one, and deletes the old one.

## Delivery

- **`post-delivery` reconciler.** It works out each post's `status.delivery.stage`, the highest whose condition holds: `closed` when the issue was closed as not planned; `released` when its status is `shipped`, a `Release` it is on has shipped, or a `ChangelogEntry` links it; `picked-up` when its status is `in-progress` or a work item is in progress (a sub-issue in progress or shipped, or with an open closing pull request, or an open or merged pull request closing the post); `planned` for `planning` and `on-deck`; otherwise `requested`. Work items come from feedback-sync (`feedback-sync-work`), and are public only. Releases and changelog entries are found through cache indexes on `status.posts` and `status.issueRefs`, and posts through one on their work item refs, so a release shipping or an entry being published re-derives the posts it links.
- **History and the label.** Each stage change is added to `history` with what caused it (at most 50 kept), and the `feedback.miloapis.com/stage` label follows the stage. Both, `highestNotified` and `work.partShipped` are applied as `feedback-operator-delivery`; the status apply carries the resourceVersion the stage was worked out from, and the label apply the post's UID, so neither lands on a newer or recreated post. RBAC can't narrow the operator's `patch` on posts to that label, so a `ValidatingAdmissionPolicy` (`config/milo/rbac/feedback-operator-posts.yaml`) refuses any change it makes to a post's spec or other labels.
- **Announcing.** When the stage passes `highestNotified`, it moves up, and `picked-up` or `released` is added to the `FeedbackDigest` of every follower (`planned` never is). A stage going backwards shows in `history` and is announced only when it passes `highestNotified` again. `closed` is announced once, even from `released`, and nothing is announced after it. A changelog entry linking a work item but not the post is recorded in `work.partShipped` with the work items it links, and announced as `part-shipped` unless the post is released or closed, or every one of those items was announced before. So a renamed entry (a changelog file's heading fixed) or a second entry for the same work tells no one again, and a renamed entry takes over the record of its old name. A post's first stage and part-shipped entries are recorded without being announced, so the posts that existed before delivery tracking don't tell their followers about the past; that first look at an open post waits until feedback-sync has marked its work `synced`, so work it already had isn't announced when it arrives. Nothing is announced while a post is hidden, since followers can't open it, but its stage and `highestNotified` still move. A part-shipped line never replaces a stage line for the same post waiting in a digest. Followers are told before `highestNotified` moves; a digest holds one line per post, so telling them twice after a failure is harmless. Users with `digestEmails: false` in their `FeedbackProfile` are skipped. Merged posts are left alone: their follows moved to the post they were merged into.

## Submissions

- **Admission** (`submission` webhook): the sender's email must be verified, and each user can send at most `--submission-limit` (default 5) per `--submission-window` (default 10 minutes), counted from the cache. A `Merged` review decision must name a post that exists, isn't hidden and isn't merged (`submissionreview` webhook).
- **`submission` reconciler.** It creates each submission's `SubmissionReview`, owned by the submission so Milo's garbage collector deletes it with the submission, and sets the phase to `PendingReview`.
- **Security check.** The same reconciler then checks whether the submission reads like a vulnerability report, and writes the result to the review's `status.triage`.
  - **Where it runs.** Inside the operator, with no outside call (`internal/triage`). It is a word match on the title and body: it flags text that names a vulnerability or an attack, or that mentions something private (a token, a password) close to a sign it got out.
  - **What the result means.** `status.triage` being set says the check has run; `likelySecurityIssue` says it flagged the submission. Until `triage` is set, and while the flag is, nothing may send the submission's text or attachments to the AI gateway, an AI assistant or any other outside service.
  - **It leans towards flagging.** A wrong flag costs staff a glance; a miss could put a vulnerability in a public issue. Staff still read every submission, and move a real one with `MoveToSecurity`.
  - **Not built yet.** Similar posts, the draft from the AI gateway and the fraud score, the rest of `status.triage`.
- **`submission-review` reconciler.** It carries out the staff decision:
  - `Rejected` copies the reason to the submission.
  - `Merged` has the submitter follow (`reason: merged`) and vote on the post.
  - `Approved` waits until feedback-sync creates the GitHub issue and syncs a post annotated `feedback.miloapis.com/submission: <name>`. It then links the submission to that post and has the submitter follow (`reason: submitted`) and vote.
  - **Telling the submitter.** Once the decision is carried out, one line is added to the submitter's `FeedbackDigest`: `approved` with the post their feedback became, `merged` with the post it was merged into, or `rejected` with the submission, whose status has the reason. It is dated `reviewedAt`. An approval is only told once its post exists. `MoveToSecurity` adds nothing, and neither does anything for a user with `digestEmails: false`. A line for a post replaces an earlier line for that post, as delivery events do.
  - The `Applied` condition and `status.applied` record when the decision has been fully carried out. The line is queued just before, and a review that is already applied is never looked at again, so a restart or a retry doesn't tell anyone twice, and decisions made before this was added aren't announced.

## Digest email

The operator sends each user at most one email a day about what changed in
their `FeedbackDigest`: their own feedback (approved, merged, or not taken
forward with the reason staff gave) and the posts they follow (picked up,
part shipped, released, closed). It is a Milo `Email` made from the
`feedback-digest` `EmailTemplate` in `config/milo/notification`, sent to
the user the digest is named after.

- **When.** A digest day starts at `--digest-hour` UTC (15 by default). A
  digest is sent once a day starts if it holds an item queued before then,
  so nobody gets an email on a day nothing changed. One missed because the
  operator was down goes out when it is back.
- **Once.** The `Email` is named `feedback-digest-<user>-<YYYYMMDD>` for the
  day, so a day never gets two, and its `feedback.miloapis.com/digest-items`
  annotation lists the items it covers. The digest is then cleared of
  exactly those items, and `status.lastSentAt` and `status.lastEmail` are
  set. A crash in between finds the `Email` next time and only clears.
  Items queued after it was made wait for the next day.
- **What it says.** Lines are built at send time, linking to the post in the
  cloud portal (`--portal-url`), and to the changelog entry on GitHub for
  part-shipped and released. A post that is gone or hidden by then is left
  out, since followers can't open it. Each list shows up to 10 lines, then
  "and N more" linking to My feedback. A digest with nothing left to say,
  or whose user turned `digestEmails` off after the items were queued, is
  cleared without an email.
- **Ways out.** Every email links to My feedback and to the user's
  notification settings in the portal (`/account/notifications`), where
  they can unfollow posts and turn the emails off.
- **Off by default.** With no `--portal-url` (the `portal-url` key of
  `feedback-config`), nothing is sent and digests keep growing as before.

## GitHub sync

`feedback sync` (the `feedback-sync` Deployment) turns public GitHub issues
into posts, milestones into releases and changelog discussions into changelog
entries, as the "Datum Cloud Feedback" GitHub App. Each `FeedbackSource`
names one org and its installation, and is named after the org, so there is
one per org: a sweep treats every post of its org as its own.

- **Sweeps.** Three kinds of sweep catch whatever webhooks miss. The time
  each last ran is on the source's `status.sweeps`, so the schedule
  survives restarts. With fewer than `--min-rate-limit` GitHub API points
  left on an installation a sweep spends, a sweep waits for the limit to
  reset, and a rate limit from GitHub stops it until GitHub's retry time.
  - **Incremental**, every `--sweep-interval` (10 minutes): one GraphQL
    search for the org's public issues updated since the last search sweep
    started, less `--sweep-overlap` (5 minutes) for clock skew and search
    lag (`status.sweeps.updatedSince`). It searches the whole org, not just
    the source's issue types and labels, so an issue that lost its label is
    found and its post removed; issues that don't match and have no post
    are skipped. `updatedSince` moves on to the sweep's start, and never
    back before the last full sweep started, unless GitHub left issues out
    of the search: then the next incremental sweep searches the same window
    again, and once that reaches back `--full-sweep-interval` a full sweep
    runs instead. Issues a search sweep
    failed to sync go on `status.sweeps.retry` (at most 100; the oldest
    are dropped and counted in
    `feedback_sync_retries_dropped_total{source}`, and the next full sweep
    finds them), and the next incremental sweep reads each directly
    through `SyncIssue` until it syncs. Last, it reads the name and
    visibility of every repository the source's posts are in, 100 per
    query: the posts of one made private or internal, renamed, transferred
    or not returned are re-synced through `SyncIssue`, which removes or
    moves them, since none of those changes moves an issue's update time.
    If a repository GitHub didn't return had posts that were then removed,
    a full sweep follows to find their issues wherever they went. Posts
    with work items in a repository that changed are re-synced the same
    way, which drops work that is no longer public.
  - **Full**, every `--full-sweep-interval` (24 hours), when the source is
    created or its spec changes, when a webhook asks for one, and when the
    `feedback.miloapis.com/resync-requested-at` annotation gets a new
    value. It runs two searches, one for the source's issue types and one
    for its labels, syncs every issue found, and re-reads each of the
    org's posts the searches didn't return before deleting any, since
    search lags and can miss issues. A full sweep also runs instead of an
    incremental one until a search sweep has finished, or when the last
    one started more than `--full-sweep-interval` ago.
  - **👍**, every `--reactions-sweep-interval` (30 minutes), with a search
    sweep when one is due and on its own otherwise, so a failing 👍 sweep is
    retried without searching each time: it reads the state, update time and 👍 count of each open post's
    issue, with its repository's name and visibility and its labels, 100
    per query. A post whose issue was updated since its last sync, closed,
    transferred or not returned, whose repository isn't public any more,
    or whose labels differ from the post's (a label renamed or removed
    doesn't move the issue's update time) is re-synced through
    `SyncIssue`. Closed posts' label changes wait for the full sweep. Reactor logins are read only when the count differs from
    the post's `status.votes.github`, the repository is public, and any
    re-sync the post needed worked. At most the newest 1000 are kept,
    since trending weighs the newest most. They are applied with `githubReactions` as
    `feedback-sync-reactions`. Posts planned or picked up (`planning`,
    `on-deck`, `in-progress`) have their project Status read too, since a
    Status change doesn't move the issue's update time, and are re-synced
    when it maps to another state. Their work items are read again too,
    since pull requests aren't webhook-driven, as are those of any open
    post whose issue gained or lost sub-issues or closing pull requests.

  To resync a source now:

  ```bash
  kubectl annotate feedbacksource datum-cloud --overwrite \
    feedback.miloapis.com/resync-requested-at="$(date -u +%FT%TZ)"
  ```

  `status.sweeps.resyncRequestedAt` shows the last value handled.
- **Per item.** `githubsync.Syncer.SyncIssue` re-reads one issue and makes
  its post match. Sweeps and webhooks both use it.
- **Filter.** An issue is included when it has any of the source's issue
  types or labels, none of its excluded labels, and is in a public
  repository its globs select.
- **Map.** Status comes from the project's Status through `statusMapping`
  (`""` for none), and from the issue state when it is closed: completed is
  `shipped`, not planned or duplicate is `closed`. Categories come from
  labels through `categoryMapping`. `bodyHTML` is sanitised against an
  allow-list, with GitHub's expiring attachment URLs made permanent.
- **Write.** A new post is created, then its labels (`feedback.miloapis.com/org`,
  `/status`, one `category.feedback.miloapis.com/<category>` each,
  `search.miloapis.com/tenant: platform`) and its
  GitHub fields in `status` are applied with server-side apply as
  `feedback-sync`, only when they change. The operator's fields and staff's
  `spec.hidden` are left alone. A post whose issue no longer matches is
  deleted; the operator keeps its votes for 30 days. A transferred issue's
  old post is closed and marked merged into the post for its new location,
  so the operator moves its votes and follows there.
- **Work items.** After a post is written, the work behind its issue is
  read when the issue has sub-issues or closing pull requests (counted in
  the same read as the issue), or the post has work to remove: its
  sub-issues, one level deep and in any repository, each with its status
  mapped like a post's and its open and merged closing pull requests,
  then the open and merged pull requests that close the post itself.
  Sub-issues are read only when there are some, since they are most of
  the query's cost. Only public work is kept: an issue or pull request in
  a private or internal repository isn't listed, counted or named. GitHub
  refusing a sub-issue or pull request (no permission, or a repository
  the installation can't see) leaves it out; any other error about one,
  such as a timeout, fails the read, so a post's totals don't drop and
  move its stage back.
  `status.delivery.work` gets `synced: true`, even when there is no work,
  so the operator can tell no work from work not read yet; `items` (refs
  as `<org>/<repo>#<number>` in lower case); and `total` and `done`, counting sub-issues when there are
  any (not those closed as not planned; done when shipped) and otherwise
  pull requests (done when merged). They are applied as
  `feedback-sync-work`, which owns nothing else; the operator owns the
  rest of `status.delivery` and works out the stage from them. An
  `issues` or project item event for an issue that a post lists as a
  sub-issue re-syncs that post, found by scanning the post cache, so a
  sub-issue's progress reaches its parent straight away.
- **Releases.** Each milestone in the source's `milestones.repository`
  becomes a `Release` named `<org>.<repo>.<milestone number>`, which stays
  the same when the milestone is renamed. Its status has the title; a
  codename and version read from it (`October 2026 - "Hedy"` is codename
  `Hedy`, a quoted name only counting at the end after a dash; `Hedy: 2.0`
  is `Hedy` and `2.0`; `Datum Cloud 1.0` and `Datum Cloud 1.0 "beta"` are
  version `1.0`); `dueOn` as a date; `shipped` when the milestone is closed; the
  description, which GitHub doesn't render, rendered from markdown without
  raw HTML and sanitised like post bodies; the posts of the milestone's
  issues that have posts; and `github` (URL, number, `updatedAt`).
  `coverImage` isn't synced, since GitHub has nothing it could come from:
  feedback-sync neither compares, owns nor clears it, so another writer
  can set it.
- **Changelog entries.** Each discussion in the source's `changelog`
  repository and category (by slug or name) becomes a `ChangelogEntry`
  named `<org>.<repo>.<discussion number>`, with its title, `publishedAt`,
  `categories` from its labels through `categoryMapping` (and one
  `category.feedback.miloapis.com/<category>` label each), the sanitised
  body, the 👍 count and `github`. `issueRefs` are the issues the body links
  to, as `<org>/<repo>#<number>`: GitHub renders `#913`,
  `datum-cloud/enhancements#913` and issue URLs all as links to the issue,
  and leaves pull requests, discussions and references in code alone. Only
  issues in public repositories are kept, since the app can see private
  ones, and links to the others are unwrapped in the body, leaving their
  text. A link by a repository's old name counts as one to the repository
  it was renamed to. `posts` are those of them that have posts. The `repository` of
  `milestones` and `changelog` must make a valid object name, so the org's
  `.github` repository can't be used.
- **Changelog file.** `changelog.file` names a Mintlify changelog page
  (`repository`, `path`, and optionally `siteURL`), read from the default
  branch of a public repository in the source's org. A source can have a
  discussion category, a file or both. Each `<Update>` block becomes a
  `ChangelogEntry` named `<org>.<repo>.<YYYY-MM-DD>-<heading slug>`: the
  first heading is its title (or the `description` if it has none), the
  `label` its `publishedAt` (`December 11, 2026`), and its Markdown,
  rendered and sanitised, its body. Links to the docs site's own pages
  (`/domain-dns/dns`) are made absolute against `siteURL`. `categories` come
  from the `description` and `tags` through `categoryMapping`. Issue links
  are kept as for discussions; a pull request link adds the issues the pull
  request closes, so `Details: [Fix](https://github.com/org/repo/pull/7)`
  links the post of the issue #7 fixes, or marks it part-shipped. An Update
  that links one of the changelog category's discussions is that
  discussion's entry and isn't synced again. `github` links the file at the
  block's line, with the file's last commit as `updatedAt`. A block without
  a date in its label or a title is skipped and logged. Renaming a block's
  heading or date renames its entry; followers aren't told about its work
  again, since part-shipped notices follow work items, not entry names.
- **Releases and entries are written as posts are.** Each object's sync
  holds its lock. Only a direct read of a milestone or discussion creates
  one; a listing updates objects that exist, and has a new item read again.
  Labels are applied with the object's UID, so an update never creates one,
  and status with its UID and resourceVersion (`applyStatusTo`). A read
  older than the one an object was synced from (`status.github.updatedAt`)
  is never written over it. A release or entry is deleted when its
  milestone or discussion is deleted, its repository isn't public, the
  discussion leaves the category or repository, or the source stops naming
  the repository. Releases from a repository the source stops naming are
  deleted only once it names a milestones repository GitHub returns, so a
  typo or a spec applied without `milestones` doesn't delete them and the
  cover images set on them. A new object whose first status apply fails is
  deleted again, rather than listed with no title.
- **Release and changelog sweeps.** Every search sweep, full or incremental,
  then lists the source's milestones (with their issues) and the changelog
  category's discussions (number, update time and 👍 count, without bodies).
  Releases are updated from the listing; a discussion is read when its
  entry is missing, older, or has another 👍 count, and every one is read
  on a full sweep, so posts created since are linked. Each release or entry
  the listing didn't return is read on its own before it is deleted. The
  changelog file is read every sweep too: its entries are written again
  only when the file has a newer commit or the sweep is full, from one read
  of the issues all its linked pull requests close, and those whose block
  is gone are deleted. A file that is gone or no longer public, or no longer
  named, deletes its entries; one that can't be read keeps them. Their
  failures count as failed items of the search sweep. A rate limit stops
  them, but the search sweep, whose posts are done, is still recorded
  before the source waits for GitHub's retry time. They aren't added to `status.sweeps.retry` and don't hold back
  `updatedSince`: every sweep lists all milestones and discussions again,
  so whatever failed is read again then. `feedback_sync_releases_total{source,result}` and
  `feedback_sync_changelog_entries_total{source,result}` count them.
- **Status.** Each source's `Ready` condition, `lastReconcile` (the last
  search sweep, full or incremental), `rateLimit` and `sweeps` are applied
  as `feedback-sync`. `feedback_sync_sweeps_total{source,kind,result}`
  counts sweeps by kind (`full`, `incremental`, `reactions`) and result
  (`ok`, `items_failed`, `failed`, `rate_limited`), and
  `feedback_sync_retries_dropped_total{source}` the failed issues dropped
  from a full retry list. `lastWebhookAt` is applied
  as `feedback-sync-webhook`, at most once a minute, when a webhook for the
  source is handled.

### Write-back

With `--write-back`, feedback-sync makes the service's only two writes to
GitHub. Both run on the leader, and the app needs Issues and organization
Projects write access for them.

- **Approved submissions.** For each `SubmissionReview` approved, it creates
  an issue in the review's `spec.repository`, or in
  `--write-back-repository` (default `datum-cloud/enhancements`) when it
  names none, of type `--write-back-issue-type` (default
  `Feedback`), from `publicTitle` and `publicBody` only. The body ends with
  a footer, linking to the submission in the staff portal when
  `--submission-url` is set (`{name}` is the submission's name), and a
  hidden `<!-- feedback.miloapis.com/submission: <name> -->` marker as its
  last line; markers in the public body are stripped. Nothing else about
  the submission or its submitter goes to GitHub. The issue is recorded on
  the review's `status.issue` first. Then the post synced from it is
  annotated `feedback.miloapis.com/submission: <name>`, which the operator
  waits for, and the issue is added to the project of the repository's
  `FeedbackSource` with no Status (`status.issue.projectItem`); neither
  waits on the other, so a missing Projects permission doesn't hold up
  the submitter. The issue type must be among the source's `issueTypes`, so
  the post syncs.
- **Choosing the repository.** Staff can approve into any repository a
  `FeedbackSource` offers. An org opts in with `spec.github.writeBack`
  (`{}` for every repository it syncs, or `repositories` to narrow them);
  without it none of the org's can be chosen. Every search sweep lists those
  that are public, aren't archived, have issues turned on and have the
  issue type in `status.writeBackRepositories`, which clients offer to
  staff. It is empty when the source's `issueTypes` don't include the type,
  since the issue would never become a post. The admission webhook refuses
  an approval naming any other repository, because a decision can't be
  changed, and feedback-sync checks the source's spec again before it
  writes. `--write-back-repository` needs no opt-in.
- **Never two issues.** Before its first attempt it records
  `status.issueRequestedAt` on the review. Every attempt first lists the
  issues created in the repository since then, newest first, and records
  one an app opened whose body ends with the submission's marker rather
  than creating another; that listing, unlike search, is current as soon as an issue is
  created. The process also remembers an issue it created until its
  cache shows it recorded. The review's status is applied as `feedback-sync-writeback`,
  with the resourceVersion it was read at, and so is the post's annotation,
  with its UID.
- **Votes.** When a post's `votes.total` changes, and its source's project
  names a `votesField`, it reads the issue's item on the project and sets
  the field to the total if it differs (an empty field counts as 0), at
  most once per `--votes-interval` (one minute) per post. A post not on
  the project is left alone. Totals written are remembered, so a restart
  reads each post's field once. The project and field IDs are cached until
  a write with them fails, so a renamed or recreated field is looked up
  again.
- `feedback_sync_writeback_total{kind,result}` counts writes by kind
  (`issue`, `votes`) and result (`created`, `found`, `updated`, `failed`).

### Webhooks

`feedback webhook` (the `feedback-webhook` Deployment) answers the app's
deliveries on `POST /webhook`, and does no more than it must:

- **Verify.** `X-Hub-Signature-256` must be the HMAC-SHA256 of the payload
  with the webhook secret, or the delivery gets 401; a delivery without a
  well-formed one is refused before its payload is read, and payloads are
  limited to 2 MiB. Nothing in a delivery is read before that.
  `X-GitHub-Delivery` must be a UUID, or the delivery gets 400.
- **Drop.** Deliveries from installations no `FeedbackSource` names (the app
  is public), events in repositories that aren't public, and events
  feedback-sync has no use for are answered 200 and dropped. A repository
  made private is the exception: its `repository` event is queued so its
  posts go now, not at the next sweep.
- **Queue.** Each delivery becomes a small JSON event naming its item, with
  no titles, bodies or logins, published to the `FEEDBACK_GITHUB` stream on
  `feedback.github.<kind>.<org>.<repo>.<number>` (`issue`, `discussion`,
  `milestone`), `feedback.github.repository.<org>.<repo>` (`label`,
  `repository`) or `feedback.github.project-item.<org>.<node ID>`. An
  `issues` event also names the issue's milestone (for `milestoned` and
  `demilestoned`, the one it joined or left). Names are
  lowercased and escaped, so one item's events share a subject and stay in
  order. `X-GitHub-Delivery` is the message ID, so a redelivery within the
  stream's one-hour duplicate window is dropped. It answers 202 once
  JetStream has stored the event, or 503 when it can't, and GitHub's log
  shows the failure; the next sweep catches up.
- **Consume.** With `--nats-url`, `feedback sync` takes events from the
  `feedback-sync` durable consumer on its elected leader. Events are spread
  over `--webhook-workers` by subject, so one item's events are handled in
  order. An issue event re-reads the issue through `SyncIssue`. A project
  item event names only the issue's node ID; the issue is found through
  each source's installation in turn, starting with the sender's, since the
  datum-cloud project holds milo-os issues too. A repository made private
  or public, renamed, transferred, archived or deleted, or a label renamed
  or deleted, starts a full sweep of the source. A `milestone` event in the
  source's milestones repository re-reads the milestone through
  `SyncRelease`, and a `discussion` event in its changelog repository the
  discussion through `SyncChangelogEntry`. An issue that joins or leaves a
  milestone, or whose post is created or deleted, has its milestone's
  release re-read too. A failed event is redelivered after
  15 seconds, doubling to 5 minutes, or after a rate limit resets, until
  the consumer's `maxDeliver`; the next sweep syncs whatever is left.
- **Metrics.** `feedback webhook` serves
  `feedback_webhook_deliveries_total{event,result}` (`queued`, `duplicate`,
  `ping`, `unsupported`, `unknown_installation`, `private_repository`,
  `rejected_signature`, `invalid`, `failed`),
  `feedback_webhook_request_duration_seconds` and
  `feedback_webhook_publish_duration_seconds{outcome}` on
  `--metrics-bind-address` (default `:9090`). `feedback sync` adds
  `feedback_sync_webhook_events_total{event,result}` (`synced`, `sweep`,
  `ignored`, `retry`, `dropped`, `invalid`) and
  `feedback_sync_webhook_lag_seconds`, from receipt to handled.

`config/components/github-webhooks` adds `feedback-webhook` and points
`feedback-sync` at NATS; `config/nats-streams` is the stream and consumer for
NACK. The app subscribes to `issues`, `label`, `issue_comment`, `sub_issues`,
`projects_v2_item`, `milestone`, `discussion` and `repository`, with the
`webhook-secret` from the `feedback-github-app` Secret.

The environment provides the `feedback-github-app` Secret in
`feedback-system`, with `app-id`, `private-key` and `webhook-secret`
(staging keeps them in Secret Manager as `feedback-github-app-id`,
`feedback-github-app-private-key` and `feedback-github-app-webhook-secret`). A milo-os issue on the datum-cloud
Enhancements project has its Status read through the datum-cloud
installation, since an installation can't see another org's projects.

## Attachments

CRDs can't take file uploads, so `feedback uploads` (the `feedback-uploads` Deployment) handles them. Clients use the same bearer token they use for Milo.

```
POST /users/{user}/uploads/{submissions|securityreports}?name=shot.png   (body: the file, with its Content-Type)
GET  /users/{user}/{submissions|securityreports}/{name}/attachments/{ref} (the owner)
GET  /{submissions|securityreports}/{name}/attachments/{ref}             (staff)
```

- **Checking the caller.** A Milo `TokenReview` identifies the caller. A `SubjectAccessReview` checks that they may create (to upload) or get (to download) that resource in the context the path names. In a user's context, the service also checks that the object is theirs.
- **Files accepted.** Files are type-checked against their content: PNG, JPEG, GIF, WebP, PDF, text and JSON only. The size limit is 10 MiB by default, and each user gets a per-minute upload limit.
- **Storage.** Files land under `uploads/<purpose>/<user>/` in the bucket.
- **Malware scan.** With `--clamd-address`, every upload is scanned by a ClamAV daemon before it is stored, so staff never download a file it recognised.
  - **What happens.** A file clamd recognises is refused with 422. The reply doesn't say what was found; the log does, with the user, and never the file or its name.
  - **When clamd can't scan.** Uploads are refused with 503 and `Retry-After`: a file that wasn't scanned isn't stored. That covers clamd being down, still loading its signatures, or too slow.
  - **Too big to scan all of.** A file whose contents unpack to more than clamd will look through (64 MiB: a PDF whose streams inflate past that, or a file hidden inside another) is refused like malware, since the part it skipped could be anything. `clamd.conf` says which two settings that depends on.
  - **Where it runs.** The `malware-scan` component (`config/components/malware-scan`, part of the `core-control-plane` overlay) runs clamd beside the service in the same pod, listening on loopback only, with `freshclam` keeping its signatures up to date. The file is streamed to it and goes nowhere else, so security report uploads are scanned too.
  - **What it costs.** About 1.2 GiB of memory per pod, pulls of `clamav/clamav-debian` from Docker Hub, and HTTPS egress to `database.clamav.net`. Without the egress clamd runs on the signatures its image shipped with.
  - **What it doesn't do.** Files stored before it was turned on aren't scanned. A scanner only knows what it has signatures for, so a clean result isn't a promise.
- **Daily cap per user.** A user may upload `--upload-bytes-per-day` in a day (default 200 MiB), across every file and both kinds of upload; past it uploads get 429 until earlier ones are a day old.
  - **How it counts.** It adds up the user's objects under `uploads/` from the last day. Every upload stays there until the bucket's lifecycle rule deletes it, attached or not, so the count needs no state and is the same on every replica.
  - **When the bucket can't be read.** The upload is refused with 503, since not knowing isn't a reason to let any amount in.
  - **Overshoot.** Two uploads at the same moment can both pass, by a file or two at most.
- **Retention.** The operator deletes a submission's attachments `--attachment-retention` after its decision (default 90 days; 0 keeps them).
  - **What stays.** The submission, so its submitter still sees what they sent and what became of it. `status.attachmentsDeletedAt` says the files are gone, and `spec.attachments` still lists what they were.
  - **What counts as decided.** A decision that has been carried out, timed from `spec.reviewedAt` on its review.
  - **What is never deleted this way.** The attachments of a submission still waiting for a decision, and of security reports, which are the Security Team's records.
- **Limits per replica.** Downloads stream from the bucket. Each upload is buffered, up to the size limit, to check its type. `--max-concurrent-uploads` (default 4) and `--max-concurrent-downloads` (default 32) cap transfers on one replica; past them it answers 503 with `Retry-After`. One user may hold at most `--max-concurrent-uploads-per-user` (default 2) and `--max-concurrent-downloads-per-user` (default 8) of them, so slow requests from one user can't keep everyone else out; past that they get 429 with `Retry-After`. Each transfer gets a deadline sized for its file, at 64 KiB/s plus 30 seconds.
- **Metrics.** `feedback uploads` serves Prometheus metrics on `--metrics-bind-address` (default `:9090`), apart from the public listener: `feedback_uploads_requests_total{route,code}`, `feedback_uploads_request_duration_seconds{route}`, `feedback_uploads_refused_total{route,reason}` (`replica_busy`, `user_busy`, `rate_limited`, `daily_bytes`, `malware`), `feedback_uploads_bucket_errors_total{operation}` (`upload`, `get`, `open`, `usage`; a missing file isn't one), `feedback_uploads_scan_errors_total` (uploads refused because the scanner couldn't scan them), `feedback_uploads_transfers_in_flight{route}` and `feedback_uploads_stored_bytes_total`, whose rate is how fast the bucket is filling. The operator serves controller-runtime's metrics, which cover webhook latency and errors, reconcile errors and work queues, on `--metrics-bind-address` (default `:8080`).
- **Attaching.** The `attachments` mutating webhook checks every `uploadRef` on a new submission or report is the owner's upload for that purpose, and sets its name and type from the upload.
- **Keeping and deleting.** The operator copies attached files under `submissions/<name>/` as soon as the submission exists, and adds the `feedback.miloapis.com/attachments` finalizer. Deleting the submission deletes its files.
- **Lifecycle rule.** The bucket's lifecycle rule should delete `uploads/` after a day.
- **Configuration.** Set the bucket in the `feedback-config` ConfigMap (`attachments-bucket`). The operator and the upload service share it.

## Security reports

- **Admission** (`securityreport` webhook):
  - Credit links must be http(s), and public credit needs a name.
  - Reports with no owner (logged by the Security Team for someone without an account) need the reporter's email or GitHub username.
  - Status updates can add timeline entries but not change or remove them. A phase change needs an entry for the new phase; the `securitytimeline` webhook adds it if the update didn't. `NotApplicable` and `Duplicate` need a reason, credit rewards need an amount, and advisories need an https link.
- **`security-report` reconciler:**
  - A new report starts in `Received` with its first timeline entry.
  - It creates the report's `SecurityReportTriage` for the Security Team's private notes.
  - It copies attachments under `security-reports/<name>/` and deletes them with the report.
  - A `Fixed` or `Disclosed` report with public credit gets a `SecurityAcknowledgement` with the name, link, month and severity. It's deleted if that stops being true.
- **`security-report-email` reconciler:** sends Milo `Email`s from the `feedback-security-report-*` `EmailTemplate`s in `config/milo/notification`.
  - **The Security Team.** `--security-email` is told about each report waiting in `Received`, with a link to it in the staff portal (`--staff-portal-url`). The email has nothing from the report but its name, in the link.
  - **The reporter.** They get a receipt, then an email straight away for each phase change, sent to their account or to `spec.reporter.email`.
  - **Notes and reasons.** Staff outside the Security Team can read the emails Milo sent a user, so someone with an account is told the phase and sent to the cloud portal (`--portal-url`), or given the `datumctl feedback security show` command without one, to read the team's note. Someone without an account has nowhere else to read it, so their email includes it.
  - **Once.** Each `Email` is named after the report's UID and its timeline entry, so a retry or a restart never sends one twice. The reporter isn't emailed about a phase change more than a week old, so turning the emails on doesn't send old news.
  - **Off by default.** With no `--security-email` (the `security-email` key of `feedback-config`), none of these are sent.
- **`move-to-security` reconciler:** carries out `MoveToSecurity` review decisions. It creates a report owned by the submitter, named `<submission>-<submission UID>` and annotated with the submission's name and UID (`feedback.miloapis.com/moved-from-submission`, `-uid`). It reads the report back and checks the name, UID and owner before it copies the attachments and deletes the submission, which takes its review and files with it. If a report it didn't create already has that name, it keeps the submission and its files and sets `Applied=False` with reason `ReportNameTaken` on the review; the move is tried again when a report is deleted. Only the operator can set the moved-from annotations, and they can't change.

## Audit and activity

Milo audits feedback writes like any other CRD. Its audit policy (in `datum-cloud/infra`) logs feedback writes at `RequestResponse`, so search can index posts from the audit log. It logs `submissions`, `submissionreviews`, `securityreports`, `securityreporttriages` and `feedbackdigests`, with their subresources, at `Metadata` only: private context and vulnerability details never reach the audit log, activity or search.

`config/milo/activity` holds an `ActivityPolicy` per kind, so people's actions read as sentences in activity timelines: voting, following, sending feedback, staff decisions, hiding posts and editing sources. The service's own components are `system:` users and are left out. A delete's audit event carries a `Status`, not the deleted object, so a `ValidatingAdmissionPolicy` (`post-ref.yaml`) adds the post's name to vote and subscription deletes as the audit annotation `post-ref.feedback.miloapis.com/post`, and the unvote and unfollow rules read it there. Security reports and their triage have no `ActivityPolicy`: the activity service shows every entry to anyone who can read the platform timeline, with no per-entry access check, so an entry would reveal that a report exists. `test/config` compiles every rule in the activity service's CEL environment, checks that rules never read bodies a metadata-only kind or a delete won't have, renders delete events written by an envtest API server, and checks no policy covers security reports.

## Search

`config/milo/search` has a `ResourceIndexPolicy` for `Post`, `Release` and `ChangelogEntry`.

- **What's searchable:** title, summary or body, categories, labels and state. Derived fields (`votes`, `trendingScore`, `delivery`) aren't indexed, since they change as side effects and would go stale.
- **Hidden posts:** the policy's condition leaves them out, and hiding a post removes it from the index. The condition reads `spec.hidden`, and the indexer can't evaluate it on an object with no `spec` (it logs an error and treats the post as not matching, which also deletes it from the index), so the `Post` CRD defaults `spec` to `{}`.
- **Never indexed:** submissions, reviews, security reports, votes and follows.
- **Found from every context:** posts, releases and changelog entries carry the label `search.miloapis.com/tenant: platform`. Without it, a search reindex stores them as `unscoped` and only platform-root queries find them (milo-os/search#174).
- **What it relies on:** the indexer reads objects from Milo's audit log, so it needs Milo to log feedback writes at `RequestResponse` (see Audit and activity).
- **Draft text in queries:** similar-posts search sends keywords from a draft's title and body as the query, and someone may type a vulnerability into the general form before staff move it to the security track. Milo audits `ResourceSearchQuery` at `Metadata` only (its own rule, datum-cloud/infra#9711), so query text never reaches the audit log, and the search service only logs it at debug verbosity, which isn't enabled.
- **Measuring lag:** `hack/search-lag.sh <post>` measures how long a post change takes to reach the index. Run it against staging with a platform-root kubeconfig; it hides a visible post briefly and always puts back its original `spec.hidden`.

### Who can search posts

The search service filters every `ResourceSearchQuery` by the caller's Milo context, taken from the `iam.miloapis.com/parent-type` and `parent-name` user extras (`internal/registry/resourcesearchquery` in `milo-os/search`):

- **Platform root** (no parent context): no filter. The query sees every indexed document from every tenant.
- **User, organization or project control plane**: documents stored under that same user, organization or project, plus, for indexes whose policy sets `visibility: AllContexts` (milo-os/search#172), documents stored under the platform root.

feedback-sync and the operator write posts, releases and changelog entries at the platform root, and every policy in `config/milo/search` sets `visibility: AllContexts`, so a query in any context can find them. That's safe because everything in these indexes may be read by any signed-in user: hidden posts are left out by the posts policy's condition, and nothing private is indexed. `test/config` checks every policy sets it.

**Search serves `ResourceSearchQuery` at the platform root and in each user's own context** (milo-os/search#175). Organization and project control planes have no search API. In their own context a user finds visible posts, releases and changelog entries, and otherwise only their own documents; Milo accepts a user's control plane only from a caller with permission on that user, so no one can query another user's context.

| Caller | How it searches posts |
| --- | --- |
| datum.net | its server's service account, at the platform root, so anonymous visitors never call Milo |
| feedback-operator (submission triage) | its own identity, at the platform root |
| cloud portal | the user's token, in the user's context |
| `datumctl`, Patch | the user's credentials, in the user's context |

In their own context a user needs `search.miloapis.com/resourcesearchqueries.create` on their User (search's `search.miloapis.com-searcher` role). On staging every user gets it through `iam-user-self-manage` (datum-cloud/infra#9715); production doesn't grant it yet.

A server searching at the platform root needs the same permission there. That isn't limited to feedback: search doesn't check access per object or per kind, and a platform-root query with no `targetResources` searches every index across every tenant. So:

- Never grant it to end users at the platform root.
- Always set `targetResources` to the feedback kinds, and never pass through targets or tenant filters a client supplies.
- Don't filter on the result's tenant. Milo marks root requests as scope `global`, so posts indexed from the audit log carry tenant type `Global` while a reindex stores `platform`.

Nothing in `config/milo` grants it at the platform root yet. `hack/search-scope.sh` checks the behavior above against a real environment.

## Roles

| Role | For |
| --- | --- |
| `feedback.miloapis.com-user` | every signed-in user, in their own context, through Milo's `iam-user-self-manage` |
| `feedback.miloapis.com-public-reader` | the datum.net service account |
| `feedback.miloapis.com-viewer`, `-editor`, `-reviewer`, `-admin` | staff |
| `feedback.miloapis.com-security-team` | the Security Team only; the only role that reads every report and their triage |

The service's components (`system:feedback-operator`, `system:feedback-sync`,
`system:feedback-uploads`, `system:feedback-webhook`, all
`@feedback.miloapis.com`) authenticate with
client certificates and get Kubernetes RBAC in Milo (`config/milo/rbac`).

## datumctl plugin

`cmd/milo-feedback` is the `feedback` plugin for datumctl: `datumctl feedback`
searches and lists posts, votes for and follows them, sends feedback and shows
what happened to it, and `datumctl feedback security` sends a private report
to the Security Team. It runs as the user's own session in their user context,
so it needs nothing from this repo at run time but the API. Its commands,
behaviour without a terminal, and how it is released are in
[cmd/milo-feedback/README.md](cmd/milo-feedback/README.md).

It is its own Go module, so `task test` and `go build ./...` here don't reach
it: run `go test ./...` in `cmd/milo-feedback`, as the Feedback Plugin
workflow does.

## Patch tools

`feedback mcp` (feedback-mcp) serves feedback's tools to Datum's assistant,
Patch, over MCP. It is two MCP servers on one port, so Patch can offer the
tools under two names:

| Endpoint | Patch calls them | Tools |
| --- | --- | --- |
| `/mcp` | `feedback__<tool>` | `search`, `get`, `vote`, `unvote`, `submit`, `mine` |
| `/security/mcp` | `security__<tool>` | `report`, `mine` |

- **It runs as the person.** The server holds no credential. Every request
  calls Milo with the caller's own token, in their own user context, so a
  tool sees every visible post and only that person's votes, follows,
  feedback and reports. It needs no role in Milo. Feedback belongs to the
  person, not a project, so the tools work whatever project the conversation
  is about; the project only goes in the private context of feedback that is
  sent.
- **Sending takes two calls.** `submit` and `report` first return the draft
  and a `confirmToken`, and write nothing. The second call sends the draft
  when it carries that token. The token covers the person and every field of
  the draft and lasts 15 minutes; anything else gets the draft back to
  confirm again. It is keyed with the caller's token, which the model never
  sees, and nothing is stored.
- **That doesn't prove the person agreed.** Patch keeps only the text of a
  conversation between messages, so after a "yes" it has no token: it drafts
  again and sends that in the same turn. Asking first, and sending the text
  that was shown, rest on Patch's own rule to get an explicit yes, repeated
  in each tool's description and in what the first call returns. Enforcing
  them would be a change in Patch (milo-os/assistant#188).
- **Feedback and security stay apart.** `submit` shows posts that look
  similar, so the person can vote for one instead, and its description sends
  anything that could be a vulnerability to `security__report`. `report`
  never searches posts, tells the model never to include credentials or
  other customers' data, and marks the report as filed by an agent
  (`context.filedByAgent`).
- **No attachments.** A chat has no file to hand over; the portal and
  `datumctl feedback` take them.

It serves HTTPS itself (`--tls-cert-file`, `--tls-key-file`), because the
assistant only sends a caller's token over HTTPS, and Prometheus metrics on
`--metrics-bind-address`: `feedback_mcp_tool_calls_total{tool,result}` and
`feedback_mcp_tool_call_duration_seconds{tool}`. A result is `ok`, `draft`
(the first call of `submit` or `report`), `refused` (the caller's input or
state) or `error` (Milo or search failed, or the request carried no
identity).

To deploy it, add the `config/components/patch-tools` component and apply
`config/milo/assistant-capability` to Milo: the catalog `Service`, the
`feedback-assistant` agent and its configuration, which names the tools Patch
may call. The agent asks to reach every project
(`visibility.entitlement: None`), which the platform owner has to allow, and
the assistant has to forward callers' identities to feedback-mcp
(`CAPABILITY_IDENTITY_FORWARD_HOSTS`).

## Layout

```
cmd/feedback/             operator, sync, uploads, webhook, mcp and version commands
cmd/milo-feedback/        the datumctl feedback plugin, its own Go module
internal/attachments/     the attachments bucket
internal/controller/      reconcilers
internal/github/          GitHub App auth and GraphQL reads of issues
internal/ghwebhook/        the feedback-webhook HTTP service and the events it queues
internal/githubsync/      which issues become posts, how they map, and the sweep and webhook consumer that write them
internal/identity/        who a request comes from, from Milo's user info
internal/index/           cache field indexes shared by reconcilers and webhooks
internal/mcpserver/       the feedback-mcp service: Patch's tools
internal/milo/            voter lookups in Milo
internal/natstest/        an in-process JetStream for tests
internal/ratelimit/       per-user token bucket
internal/similar/         which posts are about the same thing as a draft, for the plugin and feedback-mcp
internal/uploads/         the feedback-uploads HTTP service
internal/webhook/         admission webhooks Milo calls
pkg/apis/feedback/        feedback.miloapis.com/v1alpha1 types (CRDs)
config/crd/               generated CRDs, installed in Milo
config/base/              operator, sync and uploads Deployments, Services, leader election RBAC
config/components/        milo-integration: Milo kubeconfig, client and webhook certificates;
                          github-webhooks: feedback-webhook and feedback-sync's NATS connection;
                          patch-tools: feedback-mcp
config/nats-streams/      the webhook event stream and feedback-sync's consumer, for NACK
config/milo/              applied to Milo: IAM (iam/), RBAC for the service's
                          components (rbac/), webhook config (webhook/),
                          activity rules (activity/), search index policies
                          (search/), optional role bindings (bindings/) and
                          the agent Patch gets (assistant-capability/)
config/samples/           an example of every resource
hack/search-lag.sh        measures how long a post change takes to reach search
hack/search-scope.sh      checks which Milo contexts can find a post in search
test/config/              checks config/ against the CRDs
test/e2e/                 Chainsaw end-to-end tests in kind (see End-to-end tests)
hack/e2e/                 deploys the end-to-end environment
```

## Development

```bash
task build      # bin/feedback
task test       # unit tests, plus CRD tests against an envtest API server
task generate   # after changing types in pkg/apis: deepcopy and CRDs
task docker-build
```

### End-to-end tests

`task e2e:up` builds a kind cluster from
[datum-cloud/test-infra](https://github.com/datum-cloud/test-infra) (cert-manager,
Envoy Gateway, Flux), deploys Milo into it from a Milo checkout, and installs
feedback in that Milo. `task e2e:test` runs the [Chainsaw](https://kyverno.github.io/chainsaw/)
tests in `test/e2e/` against it. Docker, kind, kubectl, kustomize, jq and yq
must be installed.

```bash
task e2e:up MILO_DIR=../milo   # MILO_DIR defaults to a sibling ../milo
task e2e:test                  # or: task e2e:test -- test/e2e/votes
task e2e:redeploy              # rebuild feedback and restart it
task e2e:down                  # deletes the kind cluster
```

`e2e:up` runs `e2e:cluster`, `e2e:milo` (Milo's own `dev:build`, `dev:load`
and `dev:deploy`, then `e2e:milo-identities`), `e2e:build` and `e2e:deploy`;
each can be run on its own. Milo answers on https://localhost:30443.

What runs where:

- **In Milo:** the CRDs, `config/milo/rbac` and the admission webhooks
  (with the webhook CA as `caBundle`, since cert-manager can't inject into
  Milo), and the `post-ref` admission policy from `config/milo/activity`.
  `config/milo/iam` is checked with a server-side dry run only.
- **In the cluster** (`config/overlays/e2e`): the operator and
  `feedback-uploads` (one replica each), a self-signed webhook certificate
  from cert-manager, MinIO as the attachments bucket through the
  `s3-attachments` component, and in `milo-system` a stand-in for Milo's
  audit log processor that logs the audit events Milo sends it.
- **GitHub, faked** (`config/overlays/e2e/github.yaml`): `fake-github`
  (`test/fakegithub`) answers the GitHub App's REST and GraphQL calls from
  an in-memory GitHub, and sends the webhooks GitHub would, signed, to
  `feedback-webhook`, which queues them on a plain JetStream server (`nats`,
  with the stream and consumer `config/nats-streams` describes).
  `feedback-sync` consumes them and sweeps against the fake, with
  `--write-back` to `feedback-e2e/enhancements`, a 15s incremental sweep and
  a 20s 👍 sweep. The fake
  starts with the `feedback-e2e` org (`fake-github-seed.yaml`), which the
  `feedback-e2e` FeedbackSource in `config/overlays/e2e/milo` syncs; tests
  add issues, reactions, project items, milestones and discussions through
  its `/_fake/` API (`fake_connect` and `fgh` in `test/e2e/lib.sh`), and
  read back what feedback-sync wrote. `deploy.sh` makes the
  `feedback-github-app` Secret with a throwaway key.
- **Identities:** `hack/e2e/milo-identities.sh` adds static tokens to Milo's
  token file (`config/overlays/e2e/milo/tokens.csv`) for
  `system:feedback-operator@feedback.miloapis.com`,
  `system:feedback-uploads@feedback.miloapis.com`,
  `system:feedback-sync@feedback.miloapis.com` and
  `system:feedback-webhook@feedback.miloapis.com` (production uses client
  certificates for the same usernames), and for `other-user`, `limit-user`,
  `staff-user` and `security-user` besides Milo's `test-user`.

test-infra's Milo authorizes with Kubernetes RBAC, not Milo IAM. The tests
grant the IAM roles' permissions as ClusterRoles instead
(`hack/e2e/iam-rbac.sh`): `feedback.miloapis.com-user` to every signed-in
user, `-reviewer` to `staff-user` and `-security-team` to `security-user`.
RBAC can't scope a grant to a user's own context, so the tests don't cover
what Milo IAM decides by context: for example, that a user can't act in
another user's context, or read a submission's attachments in the platform
context.

| Test | What it checks |
| --- | --- |
| `votes` | owner webhook, `<post>.<user>` names, owner filtering, follows, vote totals, post named in delete audit events |
| `hidden-posts` | hidden posts invisible to users, visible to staff, no votes on them |
| `merge-chain` | votes moved along merge chains; a hidden target keeps them, with a condition and no hot loop |
| `submissions` | review created, reviewer recorded, Rejected carried out, Approved through write-back to a post, each outcome queued in the submitter's digest |
| `github-sync` | issue to post through webhook, JetStream and sync; edits; project Status to state and stage; 👍 through the sweep; hiding label, private repository (through webhook and sweep) and repository made private |
| `github-delivery` | sub-issue work to picked-up; milestone to release, shipped to released; changelog discussion to entry; changelog file Update to entry, through the pull request it links |
| `write-back` | approval to exactly one issue with only the public text, its post linked, the vote on the project; approval into another repository the source offers, and refusal of one it doesn't; a lost createIssue answer retried without a second issue (sync logs that it found it) |
| `rate-limit` | 429 after the submission limit (`--submission-window=30s` here) |
| `attachments` | upload, attach, copy, download and delete through `feedback-uploads` and MinIO, called from inside the cluster |
| `security` | MoveToSecurity leaves an unrelated report with the target name alone, then moves once it's gone |
| `operator-readiness` | the operator isn't ready before its webhook server serves TLS |

Not covered: real GitHub (the fake models what our queries ask for; see
`test/fakegithub/doc.go` for what it doesn't), Milo IAM, activity and
search (their services don't run in test-infra), and sending the
digest (Milo's email service doesn't run there either; the operator's unit
tests cover it, and check the template against what it sends).

### Running the operator by hand

Run the operator against a Milo you can reach, in a container:

```bash
docker run --rm -v "$PWD:/src" -v "$HOME/.milo:/milo:ro" -w /src golang:1.27 \
  go run ./cmd/feedback operator --milo-kubeconfig=/milo/kubeconfig --webhook-cert-dir=/tmp/certs
```

## Before enabling for users

These ship outside this repository and must be live in an environment before
users can reach the feedback API there:

1. **Audit policy.** Milo's audit policy logs `Submission`,
   `SubmissionReview`, `SecurityReport`, `SecurityReportTriage` and
   `FeedbackDigest` at `Metadata` only
   ([datum-cloud/infra#9437](https://github.com/datum-cloud/infra/pull/9437)).
   Without it, private submission and report content would be written to
   audit logs.
2. **Owner filtering in Milo**
   ([milo-os/milo#1017](https://github.com/milo-os/milo/pull/1017)), released
   to that Milo. Without it, a user listing votes or submissions would see
   everyone's.
3. **User and public-reader bindings.** The `feedback.miloapis.com-user` role
   bound to every signed-in user in their own context (through Milo's
   `iam-user-self-manage`), and `feedback.miloapis.com-public-reader` bound to
   the datum.net service account. Without them, users and the website have no
   access.
4. **The operator is ready before its webhooks are registered.** The webhook
   configurations fail closed, so apply them after the operator's readiness
   check passes.

## License

[AGPL-3.0](LICENSE)

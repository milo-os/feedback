# CLAUDE.md

Guidance for agents working in this repository.

## What this is

`feedback`: the `feedback.miloapis.com/v1alpha1` CRDs, installed in Milo, and
the operator that reconciles them and serves their admission webhooks. It
follows `milo-os/billing` and `datum-cloud/compute`; look there first for
patterns (kubebuilder markers, controller-runtime, Milo integration).

The design is `architecture/design/feedback/README.md` in
`datum-cloud/enhancements`. Work is tracked in epic
datum-cloud/enhancements#943.

## Rules that shape the code

- Every resource is a cluster-scoped CRD in Milo's etcd. There is no
  database and no aggregated API server.
- User-owned kinds carry `spec.userRef`, declare
  `iam.miloapis.com/owner-field` and make it a selectable field. Milo limits
  user-context requests to the caller's objects; the admission webhook sets
  `spec.userRef` from the request. Never trust a client-supplied owner.
- Vote and Subscription names are `<post>.<user>` (`v1alpha1.OwnedName`), so
  there is one per user per post.
- Anything a submitter or reporter must not see goes on a staff-only kind
  (`SubmissionReview`, `SecurityReportTriage`), not on a field.
- Side effects are reconciled by the operator, not done in the request.
  Every reconcile step must be idempotent and keyed on deterministic names.
- GitHub-derived fields live in `status` and are written only by
  `feedback-sync`. The operator owns post `votes`, `delivery` and
  `conditions`, except the GitHub parts of them: `votes.github` and
  `githubReactions` (`feedback-sync-reactions`) and `delivery.work`'s
  `synced`, `total`, `done` and `items` (`feedback-sync-work`). With
  `--write-back`, sync also owns a `SubmissionReview`'s `status.issue` and
  `issueRequestedAt`, and a post's `feedback.miloapis.com/submission`
  annotation (`feedback-sync-writeback`). All use server-side
  apply with their own field manager.
  Never apply two of them with the same manager: an apply drops fields its
  manager applied before and left out. Staff can only patch
  `spec.hidden` on posts.
- `Submission`, `SubmissionReview`, `SecurityReport`, `SecurityReportTriage`
  and `FeedbackDigest` are audited at `Metadata` only (a rule in Milo's audit
  policy in datum-cloud/infra), so their activity rules can't read request or
  response bodies. Security reports are never indexed, synced or sent to the
  AI gateway, and have no ActivityPolicy: platform-timeline readers see every
  activity entry, whoever made it.
- A delete's audit event has a `Status` response, never the object. Activity
  rules for deletes use `objectRef` or an audit annotation (see
  `config/milo/activity/post-ref.yaml`); the activity service's CEL has no
  string functions, so names can't be split.
- Someone may report a vulnerability through the general form. Triage runs a
  check inside the operator first; a submission it flags
  (`status.triage.likelySecurityIssue`) is never sent to the AI gateway or any
  other outside service, and staff move it to the security track. Text typed
  into the general form, including similar-posts search queries, is audited at
  `Metadata` only.

## The datumctl plugin

`cmd/milo-feedback` is the `datumctl feedback` plugin, modelled on
`milo-os/billing`'s `cmd/milo-billing`. It is a separate Go module (the root
`go build ./...` and `task test` skip it), calls Milo in the user's own
context with raw REST and this repo's API types, and prints summaries, not API
objects. Every command needs help text, an example and a test against the
fake in `fake_test.go`; `TestCommandTree` lists the commands and flags.

## Commands

```bash
task build
task test         # needs network once, to fetch envtest binaries
task generate     # deepcopy and CRDs; CI fails if out of date
task vet
```

Run long-lived processes (the operator) in containers, not on the host.

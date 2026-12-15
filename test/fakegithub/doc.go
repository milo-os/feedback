// Package fakegithub is a fake GitHub for end-to-end tests of
// feedback-sync and feedback-webhook. It answers what internal/github asks
// of GitHub (the app's REST token exchange and its GraphQL queries and
// mutations) from an in-memory model, sends the webhooks GitHub would, and
// has a JSON control API under /_fake/ for tests to set GitHub up and see
// what was done to it.
//
// Run it in-process with New and httptest, or as the fake-github binary
// (cmd/fake-github, Dockerfile).
//
// # What it models
//
// Orgs, each with the app's installation ID (or none) and issue types.
// Repositories with a visibility (PUBLIC, PRIVATE, INTERNAL), labels,
// discussion categories and, optionally, their own issue types. Issues
// with their body (bodyHTML is the body escaped into paragraphs), state
// and reason, labels, type, author, times, reactions, sub-issues, closing
// pull requests and milestone. Pull requests (OPEN, CLOSED, MERGED).
// ProjectV2s owned by orgs, with single-select, number, text and date
// fields beside the built-in Title, and items with values. Milestones.
// Discussions. Issues, pull requests and discussions share a repository's
// numbers. Transferred issues and renamed repositories are followed, as
// GitHub does.
//
// An installation token reads public repositories of any org, and private
// and internal ones only of the org it is installed on; elsewhere they are
// NOT_FOUND. A ProjectV2 owned by another org is refused: an item's
// project is null with a FORBIDDEN error at its path, and its field values
// are null. A sub-issue, parent, closing pull request or item content in a
// repository the token can't see is null with a FORBIDDEN error at that
// node's path. Writes go only to the installation's own org.
//
// The GraphQL executor has no schema document: schema.go lists each type's
// fields and the arguments they take. A query naming any other field,
// argument, type or directive fails as a whole with an error naming it,
// as does a connection read without first or last, or with more than 100.
//
// # Webhooks
//
// Changes send the deliveries GitHub would to the configured URL, signed
// with X-Hub-Signature-256, with X-GitHub-Event, a fresh UUID in
// X-GitHub-Delivery and the org's installation.id. Nothing is sent for an
// org without the app installed (the delivery is logged as "skipped"), and
// with webhooks disabled or no URL they are logged as "disabled". They are
// sent in order by one goroutine; Flush, or POST /_fake/webhooks/flush,
// waits for the queue to empty.
//
//   - issues: opened (with labeled, typed, milestoned and closed after it
//     when the issue is created with those), edited (title or body),
//     labeled, unlabeled, typed, untyped, milestoned, demilestoned (with a
//     top-level milestone), closed, reopened, transferred (from the old
//     repository, then opened in the new one) and deleted.
//   - issue_comment: created.
//   - sub_issues: sub_issue_added/removed to the parent's org, and
//     parent_issue_added/removed to the child's, each with parent_issue
//     and parent_issue_repo.
//   - projects_v2_item: created, edited (one per field value changed, with
//     changes.field_value), archived, restored and deleted, to the project
//     owner's installation, with organization.login and content_node_id.
//   - repository: created, privatized, publicized, edited (private to
//     internal), renamed, archived, unarchived and deleted.
//   - label: created, edited (with changes) and deleted.
//   - milestone: created, edited, closed, opened and deleted.
//   - discussion: created, edited, category_changed, labeled, unlabeled
//     and deleted.
//
// As on GitHub, reactions, project field changes and linked pull requests
// send no issues webhook and don't change an issue's updatedAt. Seeds send
// no webhooks, nor does any control API call with ?webhooks=false.
//
// # Control API
//
// JSON in, JSON out. Errors are {"error": "..."} with 400, or 404 for
// something missing; unknown fields in a body are errors. Changes answer
// with the changed object.
//
//	POST   /_fake/reset                       empty everything but tokens
//	POST   /_fake/seed                        load a Seed (see below)
//	GET    /_fake/state                       everything, nested by org
//
//	PUT    /_fake/orgs/{org}                  OrgInput
//	       {"installationId": 7, "issueTypes": ["Bug", "Feature"]}
//	PUT    /_fake/repos/{org}/{repo}          RepoInput
//	       {"visibility": "PUBLIC", "labels": [{"name": "Build"}], "discussionCategories": [{"name": "Changelog"}]}
//	DELETE /_fake/repos/{org}/{repo}
//	POST   /_fake/repos/{org}/{repo}/rename   {"name": "new-name"}
//	PUT    /_fake/repos/{org}/{repo}/labels/{name}   {"color": "ff0000", "newName": "Renamed"}
//	DELETE /_fake/repos/{org}/{repo}/labels/{name}
//	PUT    /_fake/repos/{org}/{repo}/discussion-categories/{slug}   {"name": "Changelog"}
//
//	POST   /_fake/repos/{org}/{repo}/issues   IssueInput; the next number
//	       {"title": "Faster builds", "body": "...", "labels": ["Build"], "type": "Feature", "author": "alice"}
//	PUT    /_fake/repos/{org}/{repo}/issues/{n}   IssueInput; create or update
//	PATCH  /_fake/repos/{org}/{repo}/issues/{n}   IssueInput; update only
//	       {"state": "CLOSED", "stateReason": "NOT_PLANNED", "addLabels": ["x"], "removeLabels": ["y"],
//	        "milestone": 1, "thumbsUp": 5, "subIssues": [{"org": "o", "repo": "r", "number": 2}],
//	        "closingPullRequests": [{"org": "o", "repo": "r", "number": 9}], "searchHidden": true, "touch": true,
//	        "updatedAt": "2026-10-01T12:00:00Z"}
//	GET    /_fake/repos/{org}/{repo}/issues/{n}
//	DELETE /_fake/repos/{org}/{repo}/issues/{n}
//	POST   /_fake/repos/{org}/{repo}/issues/{n}/transfer       {"org": "o", "repo": "other"}
//	POST   /_fake/repos/{org}/{repo}/issues/{n}/comments       {"author": "bob", "body": "+1"}
//	POST   /_fake/repos/{org}/{repo}/issues/{n}/reactions      {"login": "bob", "content": "THUMBS_UP", "at": "..."}
//	       or {"login": "fan", "count": 150} for fan-1 to fan-150
//	DELETE /_fake/repos/{org}/{repo}/issues/{n}/reactions/{login}[?content=HEART]
//	POST   /_fake/repos/{org}/{repo}/issues/{n}/sub-issues     {"org": "o", "repo": "r", "number": 2}
//	DELETE /_fake/repos/{org}/{repo}/issues/{n}/sub-issues/{org}/{repo}/{number}
//	POST   /_fake/repos/{org}/{repo}/issues/{n}/closing-pull-requests   {"repo": "r", "number": 9}
//	PUT    /_fake/repos/{org}/{repo}/pulls/{n}   {"title": "Fix", "state": "MERGED"}
//
//	PUT    /_fake/repos/{org}/{repo}/milestones/{n}    {"title": "v1", "description": "...", "state": "OPEN", "dueOn": "2026-12-31T00:00:00Z"}
//	DELETE /_fake/repos/{org}/{repo}/milestones/{n}
//	PUT    /_fake/repos/{org}/{repo}/discussions/{n}   {"title": "Release", "body": "...", "category": "changelog", "labels": ["x"], "thumbsUp": 3}
//	DELETE /_fake/repos/{org}/{repo}/discussions/{n}
//	PUT    /_fake/repos/{org}/{repo}/files/{path}       {"text": "..."}  (one commit to the default branch, main)
//	GET    /_fake/repos/{org}/{repo}/files/{path}
//	DELETE /_fake/repos/{org}/{repo}/files/{path}
//
//	PUT    /_fake/orgs/{org}/projects/{n}     {"title": "Roadmap", "fields": [
//	         {"name": "Status", "dataType": "SINGLE_SELECT", "options": ["Todo", "Done"]}, {"name": "Votes", "dataType": "NUMBER"}]}
//	POST   /_fake/orgs/{org}/projects/{n}/items   add an issue or update its item
//	       {"issue": {"org": "o", "repo": "r", "number": 1}, "values": {"Status": "Done", "Votes": null}, "archived": false}
//	DELETE /_fake/orgs/{org}/projects/{n}/items/{itemID}
//
//	GET    /_fake/writes[?op=createIssue]     the GraphQL writes, as Write
//	DELETE /_fake/writes
//	GET    /_fake/requests                    GraphQL requests: root fields, status, error count
//	DELETE /_fake/requests
//
//	GET    /_fake/webhooks[?event=&action=&status=&org=&repo=]   deliveries, as Delivery
//	DELETE /_fake/webhooks
//	POST   /_fake/webhooks/flush              wait until queued webhooks are sent
//	GET    /_fake/webhooks/config
//	PUT    /_fake/webhooks/config             {"url": "http://...", "secret": "...", "enabled": true}
//	POST   /_fake/webhooks/{id}/redeliver     send again with the same delivery ID
//	POST   /_fake/webhooks/send               SendInput: build one for an item, or send a payload
//	       {"event": "issues", "action": "edited", "org": "o", "repo": "r", "number": 1}
//	       {"event": "label", "action": "deleted", "org": "o", "payload": {"repository": {...}, "label": {...}}}
//
//	GET    /_fake/failures
//	POST   /_fake/failures                    Failure; see its fields
//	       {"match": "createIssue", "count": 2, "type": "SERVICE_UNAVAILABLE"}
//	       {"match": "createIssue", "mode": "http", "status": 502, "after": true}   creates it, then loses the answer
//	       {"match": "search", "mode": "secondaryRateLimit", "retryAfter": 60}
//	       {"match": "projectItems", "mode": "field", "type": "FORBIDDEN", "nullParent": true, "count": -1}
//	DELETE /_fake/failures[/{id}]
//	POST   /_fake/tokens/revoke               invalidate installation tokens
//
// A Seed (POST /_fake/seed, or the binary's --seed file in JSON or YAML)
// has lists of the inputs above: orgs, repos, discussionCategories,
// milestones, pullRequests, issues, projects, projectItems and
// discussions, each with its org (and repo) in the body. See
// testdata/seed.yaml.
//
// # What it doesn't model
//
// Search returns changes at once: there is no index lag, except an issue
// marked searchHidden. Search finds issues only, ranks "best match" as
// newest first, and supports the qualifiers in search.go. GraphQL rate
// limits count requests, not query cost, and secondary rate limits happen
// only when injected. Comments are a count; there are no users, teams,
// assignees, timelines, iterations, draft issues, user-owned projects,
// pull request webhooks or REST endpoints beyond the app's token exchange.
// Webhooks aren't retried, and installation tokens can't be scoped.
package fakegithub

# Building datum.net on the feedback service

For the people building the Releases, Roadmap, Changelog and Feedback pages on
datum.net. It says where each thing in the design comes from, and what isn't
there yet. The service itself is described in the [README](../README.md).

There are two halves, and they authenticate differently:

| What | Who calls | As whom |
| --- | --- | --- |
| Reading posts, releases and the changelog | The website's **server** calls the Datum API | The website's service account |
| Sending feedback, voting, "my votes" | The **browser** calls the cloud portal | The signed-in visitor, through their portal session |

The browser never calls the Datum API, and the website never holds a visitor's
token.

**Where you can build against it.** Staging has both halves. Production runs
the feedback service, but the website's account can't read from it yet and the
portal's website routes aren't switched on there, so build and test on staging.

## Reading

### Signing in

The website's server signs in with a service account, the same way it already
does for the newsletter form (`src/libs/datumServiceAccount.ts`): it signs a
short-lived JWT with the account's key and trades it for a bearer token.

The account has the `feedback.miloapis.com-public-reader` role. That lets it
get and list posts, releases, changelog entries and security acknowledgements,
and nothing else. Hidden posts are left out of everything it reads, so the
website has no filtering of its own to do for them.

On staging the API is `https://api.staging.env.datum.net`. The account is
`datum-net-miloapis-sa` in the `datum-cloud` project, and it already has the
role. What's left is on the website's side: add a key to the account in the
staging portal and put it in `datum-net-staging-secrets`. Production has no
access yet. Both are tracked in [datum-cloud/infra#12034](https://github.com/datum-cloud/infra/issues/12034).

### The three lists

All three are at the platform root, with no organization or project in the
path:

```
GET /apis/feedback.miloapis.com/v1alpha1/posts
GET /apis/feedback.miloapis.com/v1alpha1/releases
GET /apis/feedback.miloapis.com/v1alpha1/changelogentries
```

Each answers `{ "items": [...], "metadata": { "continue": "..." } }`. Pass
`limit=500` and, while `metadata.continue` is set, ask again with
`continue=<that value>` to get the next page.

**Keep them in a cache on the server and build every page from it.** List all
three, hold them for 60 seconds, and sort, filter and count in memory. The API
can filter (below) but it can't sort or count, and the lists are small enough
to hold: staging has about 530 posts, 26 releases and 95 changelog entries. The
full post list is about 3 MB because each post carries its body, so don't send
it to the browser; send what each page shows.

Everything the service fills in is under `status`. Names are stable: a post is
`<org>.<repo>.<issue number>`, a release is `<org>.<repo>.<milestone number>`.

### A post

```json
{
  "metadata": {
    "name": "datum-cloud.enhancements.912",
    "labels": {
      "category.feedback.miloapis.com/build": "",
      "feedback.miloapis.com/org": "datum-cloud",
      "feedback.miloapis.com/stage": "picked-up",
      "feedback.miloapis.com/status": "in-progress"
    },
    "creationTimestamp": "2026-11-26T16:49:14Z"
  },
  "spec": {},
  "status": {
    "bodyHTML": "<h3>High-Level Summary</h3>\n<p>This enhancement expands Datum&#39;s platform to support fu…",
    "categories": [
      "build"
    ],
    "delivery": {
      "highestNotified": "picked-up",
      "history": [
        {
          "at": "2026-12-09T12:36:23Z",
          "cause": "status in-progress",
          "stage": "picked-up"
        }
      ],
      "stage": "picked-up",
      "work": {
        "items": [
          {
            "kind": "issue",
            "ref": "datum-cloud/enhancements#933",
            "state": "closed",
            "status": "closed",
            "title": "Represent bare metal assets in API and portal",
            "url": "https://github.com/datum-cloud/enhancements/issues/933"
          }
        ],
        "synced": true
      }
    },
    "github": {
      "createdAt": "2026-10-01T19:44:52Z",
      "number": 912,
      "org": "datum-cloud",
      "repository": "enhancements",
      "state": "open",
      "updatedAt": "2026-12-14T16:07:24Z",
      "url": "https://github.com/datum-cloud/enhancements/issues/912"
    },
    "issueType": "Enhancement",
    "labels": [
      "Build"
    ],
    "lastSyncedAt": "2026-12-14T16:16:31Z",
    "state": "in-progress",
    "summary": "High-Level Summary This enhancement expands Datum's platform to support full lifecycle management of physical…",
    "title": "Bare Metal Infrastructure service",
    "votes": {
      "datum": 0,
      "github": 1,
      "githubReactions": [
        {
          "login": "octocat",
          "at": "2026-10-01T20:14:51Z"
        }
      ],
      "linked": 0,
      "total": 1,
      "trendingScore": 1
    }
  }
}
```

| In the design | Field |
| --- | --- |
| Title | `status.title` |
| The line under the title in a list | `status.summary`, plain text |
| The body in the detail view | `status.bodyHTML`. Already sanitised against an allow-list, so it can be rendered as is |
| Tags | `status.categories` (`build`, `connect`, `deliver`, `platform`, `infrastructure`, `experience`). Many posts have none |
| Roadmap column | `status.state`: `planning`, `on-deck` or `in-progress` |
| Upvote count | `status.votes.total`: votes on Datum plus 👍 on GitHub, with people who did both counted once |
| "View on GitHub" | `status.github.url` |
| Voter avatars | `status.publicVoters`: up to 10 `{ displayName, avatarURL }`. Empty for now (see [Not there yet](#not-there-yet)) |
| A duplicate | `status.mergedInto` names the post it was closed into. Its votes moved there; link to that post |

`status.state` is one of `none`, `backlog`, `planning`, `on-deck`,
`in-progress`, `shipped` and `closed`. The Roadmap page shows the middle three.
The Feedback page's status filter offers the first five; `shipped` and `closed`
posts can't be voted for.

**Filters** in the design are labels, so the API can do them, though filtering
the cached list is simpler:

```
?labelSelector=feedback.miloapis.com/status=in-progress
?labelSelector=feedback.miloapis.com/status notin (shipped,closed)
?labelSelector=category.feedback.miloapis.com/build
?labelSelector=feedback.miloapis.com/org=datum-cloud
```

Staging also syncs a sandbox org, `datum-feedback-sandbox`, which we use to
test approvals. Filter on `feedback.miloapis.com/org` if you don't want its
posts on a page.

**Sorts** are done on the cached list:

| In the design | Sort by |
| --- | --- |
| Most upvotes | `status.votes.total`, highest first |
| Newest | `status.github.createdAt`, latest first |
| Trending | `status.votes.trendingScore`, highest first. Recent votes count for more: a vote's weight halves every 7 days |

### A release

```json
{
  "metadata": {
    "name": "datum-cloud.enhancements.11",
    "labels": {
      "feedback.miloapis.com/org": "datum-cloud"
    },
    "creationTimestamp": "2026-12-09T11:25:51Z"
  },
  "status": {
    "codename": "Kwolek",
    "descriptionHTML": "<p>Stephanie Louise Kwolek (born on July 31st, 1923) was an American chemist known for inv…",
    "dueOn": "2026-07-31",
    "github": {
      "number": 11,
      "updatedAt": "2026-08-09T17:39:39Z",
      "url": "https://github.com/datum-cloud/enhancements/milestone/11"
    },
    "posts": [
      "datum-cloud.enhancements.816",
      "datum-cloud.enhancements.840",
      "datum-cloud.enhancements.841"
    ],
    "shipped": true,
    "title": "July 2026 - \"Kwolek\""
  }
}
```

| In the design | Field |
| --- | --- |
| Name | `status.codename`, or `status.title` when a milestone has no codename |
| Version | `status.version`, when the milestone's title has one. Most don't yet |
| Month | `status.dueOn`, a date |
| Upcoming or past | `status.shipped` |
| What's in it | `status.posts`, the names of its posts |
| Description | `status.descriptionHTML`, sanitised |

The service has no artwork. Keep the images on the website, keyed by codename.

### A changelog entry

```json
{
  "metadata": {
    "name": "datum-cloud.datum.117",
    "labels": {
      "feedback.miloapis.com/org": "datum-cloud"
    },
    "creationTimestamp": "2026-12-09T11:26:14Z"
  },
  "status": {
    "bodyHTML": "<p>With this release users can now create Standard Organizations and invite friends to the…",
    "github": {
      "number": 117,
      "updatedAt": "2025-11-07T03:57:45Z",
      "url": "https://github.com/orgs/datum-cloud/discussions/117"
    },
    "issueRefs": [
      "datum-cloud/enhancements#282"
    ],
    "posts": [
      "datum-cloud.enhancements.282"
    ],
    "publishedAt": "2025-11-07T03:57:44Z",
    "reactions": {
      "thumbsUp": 1
    },
    "title": "Introducing Standard Orgs & Teams"
  }
}
```

| In the design | Field |
| --- | --- |
| Title | `status.title` |
| Date | `status.publishedAt` |
| Body | `status.bodyHTML`, sanitised |
| "View on GitHub" | `status.github.url` |
| Related posts | `status.posts` |

## What visitors do as themselves

A visitor signed in on datum.net is signed in to the cloud portal. The browser
calls the portal's `/api/website/*` routes with `credentials: 'include'`, the
way the site already does for `session-status`. Writes also need the header
`X-Datum-Website: 1`. Show these controls only when `session-status` says
`signedIn: true`, and send everyone else to `/api/website/login`.

| Route | Does |
| --- | --- |
| `POST /api/website/feedback` | Sends feedback. Body `{ body, pageUrl, title?, kind? }`; answers 201 `{ id }` |
| `POST /api/website/feedback/votes/{post}` | Votes. Answers `{ post, voted: true }` |
| `DELETE /api/website/feedback/votes/{post}` | Takes the vote back. Answers `{ post, voted: false }` |
| `GET /api/website/feedback/me` | Answers `{ votes: [post names], submissions: [{ id, kind, status, sentAt, post }] }` |

- **The form can be one box.** `title` is optional; without it the portal makes
  one from the first line of the body. `kind` is `idea`, `bug` or `other` and
  defaults to `other`.
- **Voting is safe to repeat.** Voting twice, or taking back a vote that isn't
  there, succeeds, so send what the visitor wants and update the button.
- **The count lags the click.** A vote is stored at once, but
  `status.votes.total` is updated by the service a moment later, and your cache
  holds the list for up to 60 seconds. After a vote, add or take one from the
  count you are showing and mark the post voted; don't wait for the list.
- **Voted state** comes from `me`: fetch it once per page for a signed-in
  visitor and mark the posts whose names are in `votes`.
- **A vote follows the post.** Whoever votes, or sends feedback that becomes a
  post, gets the daily email when it moves (see [Updates by email](#updates-by-email)).
- **Feedback isn't public.** What a visitor sends goes to staff, who approve it
  as a public post, merge it into one, or reject it. It doesn't appear in the
  posts list until then. `me` returns each submission's status, and the post it
  became, but never its text.

Errors are `{ "error": "<code>" }`:

| Status | `error` | Show |
| --- | --- | --- |
| 401 | `unauthenticated` | Ask them to sign in |
| 403 | `email_unverified` | They need to verify their email address before voting or sending feedback |
| 404 | `post_not_found` | The post is gone or has been hidden |
| 409 | `post_merged` | It was closed as a duplicate; `mergedInto` is the post to vote for instead |
| 429 | `rate_limited` | Too many in a short time; `Retry-After` may say how long |
| 400 | `invalid_input` | The body is too short (under 10 characters) or too long (over 4000) |
| 502, 503 | `upstream_unavailable`, `feedback_unavailable` | Try again later |

These routes are live on the staging portal ([datum-cloud/cloud-portal#1944](https://github.com/datum-cloud/cloud-portal/pull/1944)).
Where the portal doesn't have the feedback service switched on
(`WEBSITE_FEEDBACK_SERVICE`), which today includes production, sent feedback is
only written to the portal's log, and voting and `me` answer 503
`feedback_unavailable`. The portal's own write-up is
`docs/architecture/website-api.md` in that repository.

### Updates by email

People who vote for a post, follow it, or send feedback get at most one email
a day, at 15:00 UTC, and only on days something changed: a post they follow was
picked up, part shipped, released or closed, or staff decided what to do with
their feedback. It's on for staging now. Production sends nothing until it's
switched on there.

The website doesn't need to do anything for it. The links in the email go to
the cloud portal: each post's page, the person's feedback, and their account
settings, where they unfollow posts or turn the emails off. Where it's on, the
confirmation after a vote or a submission can say "We'll email you when it
moves". Leave that out in production until then.

### Testing signed-in calls on staging

The portal's session cookie is only sent from pages on the same site as the
portal, which for staging means a host under `datum.net`. The staging website
runs at `skirt-region-5c3cz.datumproxy.net` today, which is a different site, so
calls from it reach the staging portal without a session and voting can't be
tested there. Until the staging website has a `datum.net` host, test these
against a local site and a local portal (`WEBSITE_ORIGINS=http://localhost:4321`).

## Not there yet

Don't build against these:

- **Search and "Similar feedback".** Search the cached list by title, summary
  and category for now. Whether the website's account may use the search
  service is undecided ([datum-cloud/infra#12034](https://github.com/datum-cloud/infra/issues/12034)).
- **Voter avatars.** Voters appear in `publicVoters` only if they chose to, and
  there is no way to choose yet, so the list is empty.
- **Attachments.** The "+" on the form has nothing to send to from the website.
- **Release artwork and version numbers** aren't in the data.

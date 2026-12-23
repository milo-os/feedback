package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"go.miloapis.com/feedback/internal/github"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// Defaults for SourceReconciler.
const (
	DefaultInterval          = 10 * time.Minute
	DefaultFullInterval      = 24 * time.Hour
	DefaultReactionsInterval = 30 * time.Minute
	DefaultOverlap           = 5 * time.Minute
	DefaultRetry             = time.Minute
	DefaultMinRateLimit      = 500
)

// maxMessage bounds the error text put in a condition message.
const maxMessage = 1024

var (
	syncedPosts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feedback_sync_posts_total",
		Help: "Posts synced from GitHub issues, by source and result (created, updated, unchanged, deleted, skipped, failed).",
	}, []string{"source", "result"})
	sweepRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feedback_sync_sweeps_total",
		Help: "Sweeps of a FeedbackSource, by source, kind (full, incremental, reactions) and result (ok, items_failed, failed, rate_limited).",
	}, []string{"source", "kind", "result"})
	retriesDropped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feedback_sync_retries_dropped_total",
		Help: "Failed issues dropped from a FeedbackSource's retry list because it was full. The next full sweep finds them again.",
	}, []string{"source"})
)

// MaxRetries bounds a source's status.sweeps.retry.
const MaxRetries = 100

func init() {
	metrics.Registry.MustRegister(syncedPosts, sweepRuns, retriesDropped)
}

// SourceReconciler sweeps each FeedbackSource. Three kinds of sweep catch
// whatever webhooks miss:
//
//   - incremental, every Interval: a search for the org's issues updated
//     since the last search sweep, less Overlap (SweepUpdated);
//   - full, every FullInterval, when the spec changes, when RequestSweep
//     asks, and when the resync-requested-at annotation changes: a search
//     for every issue the source includes, then a re-read of the org's
//     posts it didn't find, deleting those that no longer match (Sweep);
//   - 👍, every ReactionsInterval, over the org's open posts
//     (SweepReactions). It runs with a search sweep, so the Ready condition
//     always describes a search.
//
// Each search sweep also syncs the source's releases and changelog entries
// (sweepMirrors).
//
// When each kind last ran is kept on the source's status, so the schedule
// survives a restart. Results are reported on the status too.
type SourceReconciler struct {
	// Client reads FeedbackSources and writes their status.
	Client client.Client
	// Reader reads a FeedbackSource at the start of each reconcile. It
	// should read the API server, not a cache, so the sweep times on its
	// status are never older than the last ones written. Defaults to
	// Client.
	Reader client.Reader
	Syncer *Syncer
	// Interval between incremental sweeps of a source. Defaults to
	// DefaultInterval.
	Interval time.Duration
	// FullInterval between full sweeps. Defaults to DefaultFullInterval.
	FullInterval time.Duration
	// ReactionsInterval between 👍 sweeps. Defaults to
	// DefaultReactionsInterval.
	ReactionsInterval time.Duration
	// Overlap is how far before the last search sweep started an
	// incremental sweep searches from, for clock skew and GitHub's search
	// index lag. Defaults to DefaultOverlap.
	Overlap time.Duration
	// Retry is how soon a failed sweep is tried again. Defaults to
	// DefaultRetry.
	Retry time.Duration
	// MinRateLimit is the GitHub rate limit a sweep keeps in hand: with fewer
	// points left, it waits for the limit to reset. Defaults to
	// DefaultMinRateLimit.
	MinRateLimit int
	// WriteBackIssueType is the issue type approved submissions' issues
	// get. Empty means write-back is off, and no source lists repositories
	// for it.
	WriteBackIssueType string

	// sweeps carries requests for a sweep now, from RequestSweep.
	sweeps chan event.TypedGenericEvent[*v1.FeedbackSource]

	mu sync.Mutex
	// unwritten holds, by source name, a status that couldn't be written,
	// so a retry writes it without sweeping again.
	unwritten map[string]unwrittenStatus
	// requested holds, by source name, the number of the last full sweep
	// RequestSweep asked for and no full sweep has finished since.
	requested map[string]uint64
	requests  uint64
}

type unwrittenStatus struct {
	// uid and generation are the swept source's. A source created again
	// under the same name is swept, not given this status.
	uid        types.UID
	generation int64
	status     sourceStatus
}

// ItemsFailedError means a sweep finished, but some issues or posts failed
// to sync. Sweeping again straight away is unlikely to fix them, so the
// source waits for its next sweep.
type ItemsFailedError struct {
	Err error
	// Retry are the issues a search sweep failed to sync, for the next
	// incremental sweep to read again.
	Retry []v1.RetryIssue
	// Incomplete means GitHub left issues out of the search, so issues may
	// have been missed that aren't on Retry.
	Incomplete bool
	// RateLimit stopped the releases and changelog after the posts were
	// swept: the sweep is recorded, then waits for GitHub's retry time.
	RateLimit *github.RateLimitError
}

func (e *ItemsFailedError) Error() string { return e.Err.Error() }
func (e *ItemsFailedError) Unwrap() error { return e.Err }

func (r *SourceReconciler) interval() time.Duration { return orDefault(r.Interval, DefaultInterval) }
func (r *SourceReconciler) fullInterval() time.Duration {
	return orDefault(r.FullInterval, DefaultFullInterval)
}
func (r *SourceReconciler) reactionsInterval() time.Duration {
	return orDefault(r.ReactionsInterval, DefaultReactionsInterval)
}
func (r *SourceReconciler) overlap() time.Duration { return orDefault(r.Overlap, DefaultOverlap) }
func (r *SourceReconciler) retry() time.Duration   { return orDefault(r.Retry, DefaultRetry) }

func (r *SourceReconciler) minRateLimit() int {
	if r.MinRateLimit > 0 {
		return r.MinRateLimit
	}
	return DefaultMinRateLimit
}

func (r *SourceReconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// Kinds of sweep.
const (
	sweepFull        = "full"
	sweepIncremental = "incremental"
	sweepReactions   = "reactions"
)

// sweepPlan is what a reconcile runs.
type sweepPlan struct {
	// search is sweepFull, sweepIncremental or "" for no search sweep.
	search string
	// why a full sweep runs.
	why string
	// resync is the resync-requested-at value a full sweep handles.
	resync string
	// request is the RequestSweep a full sweep handles, or 0.
	request uint64
	// reactions runs the 👍 sweep too.
	reactions bool
	// next is when the next sweep is due, when nothing is due now.
	next time.Time
}

// plan decides which sweeps are due at now, from the times on the status.
// A 👍 sweep runs on its own when no search is due, so a 👍 sweep that keeps
// failing is retried without searching every time.
func (r *SourceReconciler) plan(src *v1.FeedbackSource, st *sourceStatus, now time.Time) sweepPlan {
	sw := v1.SweepStatus{}
	if st.Sweeps != nil {
		sw = *st.Sweeps
	}
	var p sweepPlan
	resync := src.Annotations[v1.AnnotationResyncRequestedAt]
	r.mu.Lock()
	p.request = r.requested[src.Name]
	r.mu.Unlock()
	switch {
	case resync != "" && resync != sw.ResyncRequestedAt:
		p.search, p.why, p.resync = sweepFull, "a resync was requested", resync
	case p.request != 0:
		p.search, p.why = sweepFull, "a webhook asked for one"
	case sw.LastFull == nil:
		p.search, p.why = sweepFull, "the source hasn't had one"
	case sw.FullGeneration != src.Generation:
		p.search, p.why = sweepFull, "the spec changed"
	case !now.Before(sw.LastFull.CompletedAt.Add(r.fullInterval())):
		p.search, p.why = sweepFull, "the full sweep interval has passed since the last one"
	case sw.UpdatedSince != nil && !now.Before(sw.UpdatedSince.Add(r.fullInterval())):
		// An incremental sweep would search further back than a full one.
		p.search, p.why = sweepFull, "the last search sweep started more than the full sweep interval ago"
	}

	searchAt := now
	if st.LastReconcile != nil {
		searchAt = st.LastReconcile.CompletedAt.Add(r.interval())
	}
	reactionsAt := now
	if sw.LastReactions != nil {
		reactionsAt = sw.LastReactions.CompletedAt.Add(r.reactionsInterval())
	}
	p.reactions = !now.Before(reactionsAt)
	if p.search == "" && !now.Before(searchAt) {
		p.search = sweepIncremental
		if sw.UpdatedSince == nil {
			p.search, p.why = sweepFull, "no search sweep has finished yet"
		}
	}
	p.next = minTime(searchAt, reactionsAt)
	if sw.LastFull != nil {
		p.next = minTime(p.next, sw.LastFull.CompletedAt.Add(r.fullInterval()))
	}
	if p.search != "" || p.reactions {
		p.next = now
	}
	return p
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// Reconcile implements reconcile.Reconciler. It runs the sweeps that are
// due, records them on the source's status, and requeues the source for
// the next one.
func (r *SourceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	var src v1.FeedbackSource
	if err := r.reader().Get(ctx, req.NamespacedName, &src); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if src.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	now := r.Syncer.now()
	st, unwritten := statusOf(&src), false
	if u, ok := r.takeUnwritten(src.Name); ok && u.uid == src.UID && u.generation == src.Generation {
		st, unwritten = u.status, true
	}
	p := r.plan(&src, &st, now)
	if p.search == "" && !p.reactions {
		if unwritten {
			return r.finish(ctx, &src, st, p.next)
		}
		return ctrl.Result{RequeueAfter: max(p.next.Sub(now), time.Second)}, nil
	}

	insts, err := r.installations(ctx, &src)
	if err != nil {
		// Without the project owner's installation the sweep can't read
		// project Status, so don't spend a search finding that out.
		log.Error(err, "Sweep can't start")
		st.setReady(&src, metav1.ConditionFalse, v1.FeedbackSourceReasonSyncFailed, truncate(err.Error(), maxMessage))
		return r.finish(ctx, &src, st, now.Add(r.retry()))
	}
	var message string
	var problems []string
	if p.search != "" {
		if res, waiting := r.waitIfLow(ctx, &src, st, insts); waiting {
			return res, nil
		}

		// The search sweep.
		start := now
		var synced int
		var sweepErr error
		var since time.Time
		if p.search == sweepFull {
			log.Info("Starting a full sweep", "reason", p.why)
			synced, sweepErr = r.Sweep(ctx, &src)
		} else {
			since = incrementalSince(st.Sweeps, r.overlap())
			synced, sweepErr = r.SweepUpdated(ctx, &src, since, st.Sweeps.Retry)
		}
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		countSweep(src.Name, p.search, sweepErr)
		failed, itemsFailed := errors.AsType[*ItemsFailedError](sweepErr)
		if rl, ok := errors.AsType[*github.RateLimitError](sweepErr); ok && !itemsFailed {
			log.Info("GitHub rate limited the sweep", "kind", p.search, "retryAt", rl.RetryAt, "message", rl.Message, "postsSynced", synced)
			return r.waitForRateLimit(ctx, &src, st, rl.RetryAt,
				fmt.Sprintf("GitHub rate limited the sweep: %s; the next sweep starts at %s", truncate(rl.Message, maxMessage/2), rl.RetryAt.UTC().Format(time.RFC3339)))
		}
		if sweepErr != nil && !itemsFailed {
			// Search or listing posts failed, so the sweep didn't get far.
			log.Error(sweepErr, "Sweep failed", "kind", p.search, "postsSynced", synced)
			st.setReady(&src, metav1.ConditionFalse, v1.FeedbackSourceReasonSyncFailed, truncate(sweepErr.Error(), maxMessage))
			return r.finish(ctx, &src, st, r.Syncer.now().Add(r.retry()))
		}
		// The sweep finished. Issues that failed are kept to be read again by
		// the next incremental sweep, not by sweeping the whole source again
		// now, and don't hold back where it searches from. Issues GitHub left
		// out of an incremental search aren't known, so they do.
		started := &metav1.Time{Time: start.UTC().Truncate(time.Second)}
		done := metav1.NewTime(r.Syncer.now().UTC().Truncate(time.Second))
		st.LastReconcile = &v1.ReconcileStatus{StartedAt: started, CompletedAt: done, PostsSynced: int32(synced)}
		sw := st.sweeps()
		if itemsFailed && failed.Incomplete && p.search == sweepIncremental {
			// GitHub left issues out of the search, so the next incremental
			// sweep searches the same window again. Once that window reaches
			// back the full sweep interval, plan runs a full sweep instead.
			log.Info("Searching the same window again: GitHub left issues out of the search", "updatedSince", since)
		} else {
			sw.UpdatedSince = started
		}
		sw.Retry = nil
		if itemsFailed {
			sw.Retry = r.boundRetries(ctx, src.Name, failed.Retry)
		}
		if p.search == sweepFull {
			sw.LastFull = &v1.ReconcileStatus{StartedAt: started, CompletedAt: done, PostsSynced: int32(synced)}
			sw.FullGeneration = src.Generation
			if p.resync != "" {
				sw.ResyncRequestedAt = p.resync
			}
			r.clearRequest(src.Name, p.request)
			message = fmt.Sprintf("Full sweep: %d posts synced from %s", synced, src.Spec.GitHub.Org)
		} else {
			message = fmt.Sprintf("Incremental sweep: %d posts synced from issues updated since %s", synced, since.UTC().Format(time.RFC3339))
		}
		log.Info("Swept source", "kind", p.search, "postsSynced", synced, "took", r.Syncer.now().Sub(start).Round(time.Millisecond))
		if itemsFailed && failed.RateLimit != nil {
			rl := failed.RateLimit
			log.Info("GitHub rate limited the releases and changelog; the sweep's posts are recorded", "kind", p.search, "retryAt", rl.RetryAt, "message", rl.Message, "postsSynced", synced)
			return r.waitForRateLimit(ctx, &src, st,
				rl.RetryAt, fmt.Sprintf("%s; GitHub rate limited the releases and changelog: %s; the next sweep starts at %s", message, truncate(rl.Message, maxMessage/2), rl.RetryAt.UTC().Format(time.RFC3339)))
		}
		if itemsFailed {
			log.Error(sweepErr, "Some issues failed to sync", "kind", p.search, "postsSynced", synced)
			problems = append(problems, sweepErr.Error())
		}
		// On failure the last list stays, and the next sweep reads it again.
		repos, err := r.writeBackRepositories(ctx, &src)
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		if err != nil {
			log.Error(err, "Listing the repositories for approved submissions failed")
			problems = append(problems, err.Error())
		} else {
			st.WriteBackRepositories = repos
		}
	}

	next := time.Time{}
	if p.reactions {
		if res, waiting := r.waitIfLow(ctx, &src, st, insts); waiting {
			return res, nil
		}
		start := r.Syncer.now()
		checked, err := r.SweepReactions(ctx, &src)
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		countSweep(src.Name, sweepReactions, err)
		if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
			log.Info("GitHub rate limited the 👍 sweep", "retryAt", rl.RetryAt, "message", rl.Message)
			return r.waitForRateLimit(ctx, &src, st, rl.RetryAt,
				fmt.Sprintf("GitHub rate limited the 👍 sweep: %s; the next sweep starts at %s", truncate(rl.Message, maxMessage/2), rl.RetryAt.UTC().Format(time.RFC3339)))
		}
		_, failedItems := errors.AsType[*ItemsFailedError](err)
		switch {
		case err != nil && !failedItems:
			log.Error(err, "👍 sweep failed")
			problems = append(problems, "👍 sweep: "+err.Error())
			next = r.Syncer.now().Add(r.retry())
		default:
			st.sweeps().LastReactions = &v1.ReconcileStatus{
				StartedAt:   &metav1.Time{Time: start.UTC().Truncate(time.Second)},
				CompletedAt: metav1.NewTime(r.Syncer.now().UTC().Truncate(time.Second)),
				PostsSynced: int32(checked),
			}
			if message != "" {
				message += "; "
			}
			message += fmt.Sprintf("👍 sweep: %d open posts checked", checked)
			log.Info("Swept 👍 reactions", "postsChecked", checked, "took", r.Syncer.now().Sub(start).Round(time.Millisecond))
			if err != nil {
				log.Error(err, "Some posts failed in the 👍 sweep")
				problems = append(problems, "👍 sweep: "+err.Error())
			}
		}
	}

	if len(problems) > 0 {
		st.setReady(&src, metav1.ConditionFalse, v1.FeedbackSourceReasonSyncFailed, truncate(strings.Join(problems, "; "), maxMessage))
	} else {
		st.setReady(&src, metav1.ConditionTrue, v1.FeedbackSourceReasonSynced, message)
	}
	if next.IsZero() {
		next = r.plan(&src, &st, r.Syncer.now()).next
	}
	return r.finish(ctx, &src, st, next)
}

// incrementalSince is where an incremental sweep searches from: the start
// of the last search sweep less the overlap, but never before the last full
// sweep started less the overlap.
func incrementalSince(sw *v1.SweepStatus, overlap time.Duration) time.Time {
	since := sw.UpdatedSince.Time
	if lf := sw.LastFull; lf != nil && lf.StartedAt != nil && since.Before(lf.StartedAt.Time) {
		since = lf.StartedAt.Time
	}
	return since.Add(-overlap)
}

// boundRetries drops repeats from a retry list, and its oldest entries
// beyond MaxRetries.
func (r *SourceReconciler) boundRetries(ctx context.Context, source string, list []v1.RetryIssue) []v1.RetryIssue {
	seen := map[string]bool{}
	var out []v1.RetryIssue
	for _, ri := range list {
		k := strings.ToLower(ri.Repository) + "#" + strconv.Itoa(int(ri.Number))
		if !seen[k] {
			seen[k] = true
			out = append(out, ri)
		}
	}
	if n := len(out) - MaxRetries; n > 0 {
		logf.FromContext(ctx).Info("Dropping the oldest failed issues from the retry list; the next full sweep finds them again", "dropped", n)
		retriesDropped.WithLabelValues(source).Add(float64(n))
		out = out[n:]
	}
	return out
}

func countSweep(source, kind string, err error) {
	result := "ok"
	if _, ok := errors.AsType[*github.RateLimitError](err); ok {
		result = "rate_limited"
	} else if _, ok := errors.AsType[*ItemsFailedError](err); ok {
		result = "items_failed"
	} else if err != nil {
		result = "failed"
	}
	sweepRuns.WithLabelValues(source, kind, result).Inc()
}

// waitIfLow reports the source waiting for GitHub's rate limit, and
// requeues it for after the reset, when an installation it spends has
// fewer than MinRateLimit points left.
func (r *SourceReconciler) waitIfLow(ctx context.Context, src *v1.FeedbackSource, st sourceStatus, insts []installation) (ctrl.Result, bool) {
	now := r.Syncer.now()
	for _, inst := range insts {
		if rl := r.Syncer.GitHub.RateLimit(inst.id); rl != nil && rl.Remaining < r.minRateLimit() && now.Before(rl.ResetAt) {
			logf.FromContext(ctx).Info("Waiting for the GitHub rate limit to reset", "org", inst.org, "remaining", rl.Remaining, "resetAt", rl.ResetAt)
			res, _ := r.waitForRateLimit(ctx, src, st, rl.ResetAt,
				fmt.Sprintf("%d GitHub API points left on the %s installation; the next sweep starts after the limit resets at %s", rl.Remaining, inst.org, rl.ResetAt.UTC().Format(time.RFC3339)))
			return res, true
		}
	}
	return ctrl.Result{}, false
}

// finish writes the status and requeues the source for next. When the
// write fails, the status is kept and written on a retry soon, without
// sweeping again, until the next sweep is due. Returning the error instead
// would make controller-runtime retry within milliseconds, ignoring
// RequeueAfter. RequeueAfter is never zero: a zero result with no error
// isn't requeued at all.
func (r *SourceReconciler) finish(ctx context.Context, src *v1.FeedbackSource, st sourceStatus, next time.Time) (ctrl.Result, error) {
	until := next.Sub(r.Syncer.now())
	if err := r.writeStatus(ctx, src, st); err != nil {
		r.logStatusError(ctx, err)
		r.mu.Lock()
		if r.unwritten == nil {
			r.unwritten = map[string]unwrittenStatus{}
		}
		r.unwritten[src.Name] = unwrittenStatus{uid: src.UID, generation: src.Generation, status: st}
		r.mu.Unlock()
		return ctrl.Result{RequeueAfter: max(min(r.retry(), until), time.Second)}, nil
	}
	return ctrl.Result{RequeueAfter: max(until, time.Second)}, nil
}

func (r *SourceReconciler) takeUnwritten(name string) (unwrittenStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.unwritten[name]
	delete(r.unwritten, name)
	return u, ok
}

// request asks for a full sweep of the source, and returns its number.
func (r *SourceReconciler) request(name string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requested == nil {
		r.requested = map[string]uint64{}
	}
	r.requests++
	r.requested[name] = r.requests
	return r.requests
}

// clearRequest forgets the full sweep RequestSweep asked for, if a sweep
// that started after it, numbered n, finished. A newer request stays.
func (r *SourceReconciler) clearRequest(name string, n uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n != 0 && r.requested[name] == n {
		delete(r.requested, name)
	}
}

type installation struct {
	org string
	id  int64
}

// installations are the installations a sweep of the source spends: its
// own, and the project owner's when the project is in another org.
func (r *SourceReconciler) installations(ctx context.Context, src *v1.FeedbackSource) ([]installation, error) {
	gh := src.Spec.GitHub
	out := []installation{{org: gh.Org, id: gh.InstallationID}}
	if p := gh.Project; p != nil && !strings.EqualFold(p.Owner, gh.Org) {
		id, err := r.Syncer.GitHub.InstallationID(ctx, p.Owner)
		if err != nil {
			return nil, fmt.Errorf("finding the app's installation on %s, which owns the project: %w", p.Owner, err)
		}
		out = append(out, installation{org: p.Owner, id: id})
	}
	return out, nil
}

// waitForRateLimit reports that the source is waiting for GitHub's rate
// limit and requeues it shortly after until. What st already records of
// this reconcile's sweeps is kept.
func (r *SourceReconciler) waitForRateLimit(ctx context.Context, src *v1.FeedbackSource, st sourceStatus, until time.Time, message string) (ctrl.Result, error) {
	st.setReady(src, metav1.ConditionFalse, v1.FeedbackSourceReasonRateLimited, message)
	return r.finish(ctx, src, st, maxTime(until, r.Syncer.now()).Add(5*time.Second))
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// logStatusError logs a failed status write. Reconcile doesn't return it:
// controller-runtime retries an error within milliseconds, ignoring
// RequeueAfter, and that would run the whole sweep again.
func (r *SourceReconciler) logStatusError(ctx context.Context, err error) {
	if err != nil {
		logf.FromContext(ctx).Error(err, "Writing the FeedbackSource status")
	}
}

// UpdatedQuery is an incremental sweep's search: every public issue in the
// org updated at or after since. Unlike SearchQueries it doesn't filter by
// issue type or label, so an issue that stopped matching (a label removed,
// an excluded label added) is found too and its post removed.
func UpdatedQuery(src *v1.GitHubSource, since time.Time) string {
	q := []string{"org:" + src.Org, "is:issue", "is:public"}
	for _, r := range src.Repositories.Exclude {
		if !strings.ContainsAny(r, `*?[\`) {
			q = append(q, "-repo:"+src.Org+"/"+r)
		}
	}
	q = append(q, "updated:>="+since.UTC().Format("2006-01-02T15:04:05")+"+00:00")
	return strings.Join(q, " ")
}

// SweepUpdated is the incremental sweep: it syncs the issues of the
// source's org updated at or after since. Issues that don't match the
// source are synced only when they have a post, which is then removed;
// the rest are skipped without being read again. It returns how many of
// the issues found have posts.
//
// It then reads each issue in retry, which earlier sweeps failed to sync,
// through SyncIssue, unless the search just synced it. Last, it checks the
// repositories of the source's posts (checkRepositories), so posts in a
// repository made private or renamed are re-synced even though none of
// their issues changed.
//
// It never creates a post from what search returned: Sync reads a new
// post's issue first, as for a full sweep. Failures of single issues are
// returned as an *ItemsFailedError once the sweep has finished, with the
// issues to retry next time: those of retry that still fail, then the new
// ones.
func (r *SourceReconciler) SweepUpdated(ctx context.Context, src *v1.FeedbackSource, since time.Time, retry []v1.RetryIssue) (int, error) {
	gh := src.Spec.GitHub
	count := func(res Result) { syncedPosts.WithLabelValues(src.Name, string(res)).Inc() }

	var itemErrs []error
	var failed []v1.RetryIssue
	found, err := r.Syncer.GitHub.SearchIssues(ctx, gh.InstallationID, UpdatedQuery(&gh, since), statusField(src), r.Syncer.now())
	_, incomplete := errors.AsType[*github.IncompleteError](err)
	if incomplete {
		itemErrs = append(itemErrs, err)
	} else if err != nil {
		return 0, err
	}
	var issues []*github.Issue
	for i := range found {
		is := &found[i]
		if ok, _ := Match(&gh, is); !ok {
			var post v1.Post
			err := r.Syncer.reader().Get(ctx, client.ObjectKey{Name: v1.PostName(is.Org, is.Repo, is.Number)}, &post)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				itemErrs = append(itemErrs, fmt.Errorf("reading post %s: %w", v1.PostName(is.Org, is.Repo, is.Number), err))
				failed = append(failed, v1.RetryIssue{Repository: is.Repo, Number: is.Number})
				continue
			}
		}
		issues = append(issues, is)
	}

	synced := 0
	results, err := r.Syncer.Sync(ctx, src, issues)
	if results == nil && err != nil {
		return 0, err
	}
	if err != nil {
		itemErrs = append(itemErrs, err)
	}
	done := map[string]bool{}
	for i, res := range results {
		if res == "" {
			count("failed")
			failed = append(failed, v1.RetryIssue{Repository: issues[i].Repo, Number: issues[i].Number})
			continue
		}
		done[v1.PostName(issues[i].Org, issues[i].Repo, issues[i].Number)] = true
		count(res)
		if kept(res) {
			synced++
		}
	}

	var still []v1.RetryIssue
	for _, ri := range retry {
		name := v1.PostName(gh.Org, ri.Repository, ri.Number)
		if done[name] || slices.Contains(failed, ri) {
			continue
		}
		res, err := r.Syncer.SyncIssue(ctx, src, ri.Repository, ri.Number)
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			count("failed")
			return synced, err
		}
		if err != nil {
			count("failed")
			itemErrs = append(itemErrs, err)
			still = append(still, ri)
			continue
		}
		count(res)
		done[name] = true
		logf.FromContext(ctx).Info("Synced an issue an earlier sweep failed to", "post", name, "result", res)
	}

	if err := r.checkRepositories(ctx, src); err != nil {
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			return synced, err
		}
		itemErrs = append(itemErrs, err)
	}
	limit, err := r.sweepMirrors(ctx, src, false)
	if err != nil {
		itemErrs = append(itemErrs, err)
	}
	if len(itemErrs) > 0 {
		return synced, &ItemsFailedError{Err: errors.Join(itemErrs...), Retry: append(still, failed...), Incomplete: incomplete, RateLimit: limit}
	}
	return synced, nil
}

// checkRepositories reads the name and visibility of every repository the
// source's posts are in, open or closed, or have work in, in one query per
// 100. The posts of a repository that isn't public any more, was renamed or
// transferred, or that GitHub didn't return are re-synced through
// SyncIssue, which removes or moves them, and so are posts with work there,
// which drops work that is no longer public. None of those changes moves an issue's update time, so
// without a webhook an incremental search can't see them.
//
// When a repository GitHub didn't return had posts SyncIssue then deleted,
// as when it was renamed and GitHub doesn't follow the old name, it asks
// for a full sweep, which finds its issues again wherever they are now.
func (r *SourceReconciler) checkRepositories(ctx context.Context, src *v1.FeedbackSource) error {
	gh := src.Spec.GitHub
	count := func(res Result) { syncedPosts.WithLabelValues(src.Name, string(res)).Inc() }
	var list v1.PostList
	if err := r.Syncer.reader().List(ctx, &list); err != nil {
		return fmt.Errorf("listing posts: %w", err)
	}
	prefix := strings.ToLower(gh.Org) + "."
	// byRepo are the posts in each repository, and byWorkRepo the posts
	// with work in each, keyed "org/repo" in lower case.
	byRepo, byWorkRepo := map[string][]*v1.Post{}, map[string][]*v1.Post{}
	var refs []github.RepositoryRef
	add := func(m map[string][]*v1.Post, org, repo string, p *v1.Post) {
		k := strings.ToLower(org + "/" + repo)
		if _, ok := byRepo[k]; !ok {
			if _, ok := byWorkRepo[k]; !ok {
				refs = append(refs, github.RepositoryRef{Org: org, Repo: repo})
			}
		}
		if !slices.Contains(m[k], p) {
			m[k] = append(m[k], p)
		}
	}
	for i := range list.Items {
		p := &list.Items[i]
		// A merged post stays where its issue was; the post it was merged
		// into is checked instead.
		if p.DeletionTimestamp != nil || p.Status.MergedInto != "" || p.Status.GitHub == nil || p.Status.GitHub.Number == 0 || !ownedBy(p, gh.Org, prefix) {
			continue
		}
		add(byRepo, p.Status.GitHub.Org, p.Status.GitHub.Repository, p)
		for _, it := range workOf(&p.Status).Items {
			for _, ref := range append([]string{it.Ref}, prRefs(it.PullRequests)...) {
				if r, ok := parseIssueRef(ref); ok {
					add(byWorkRepo, r.Org, r.Repo, p)
				}
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	slices.SortFunc(refs, func(a, b github.RepositoryRef) int {
		return strings.Compare(strings.ToLower(a.Org+"/"+a.Repo), strings.ToLower(b.Org+"/"+b.Repo))
	})
	got, err := r.Syncer.GitHub.Repositories(ctx, gh.InstallationID, refs)
	if err != nil {
		return err
	}
	var errs []error
	full := false
	resynced := map[string]bool{}
	for i, ref := range refs {
		g := got[i]
		if g != nil && g.Visibility == "public" && strings.EqualFold(g.Ref.Org, ref.Org) && strings.EqualFold(g.Ref.Repo, ref.Repo) {
			continue
		}
		why := "GitHub didn't return it"
		if g != nil {
			why = fmt.Sprintf("it is %s at %s/%s", g.Visibility, g.Ref.Org, g.Ref.Repo)
		}
		k := strings.ToLower(ref.Org + "/" + ref.Repo)
		// A post with work there is re-synced too, which reads its work
		// again and drops what is no longer public.
		posts := append(slices.Clone(byRepo[k]), byWorkRepo[k]...)
		logf.FromContext(ctx).Info("Re-syncing the posts of a repository that changed", "repository", ref.Org+"/"+ref.Repo, "reason", why, "posts", len(posts))
		for _, p := range posts {
			if resynced[p.Name] {
				continue
			}
			resynced[p.Name] = true
			res, err := r.Syncer.SyncIssue(ctx, src, p.Status.GitHub.Repository, p.Status.GitHub.Number)
			if _, ok := errors.AsType[*github.RateLimitError](err); ok {
				count("failed")
				return err
			}
			if err != nil {
				count("failed")
				errs = append(errs, err)
				continue
			}
			count(res)
			if g == nil && res == Deleted && slices.Contains(byRepo[k], p) {
				full = true
			}
		}
	}
	if full {
		logf.FromContext(ctx).Info("Asking for a full sweep to find the issues of a repository GitHub didn't return")
		r.request(src.Name)
	}
	return errors.Join(errs...)
}

// Sweep syncs every issue the source includes and removes posts whose issue
// no longer matches. It returns how many of the source's issues have posts.
//
// Search can miss issues (its index lags, and an issue that stopped matching
// isn't returned at all), so each of the source's posts the searches didn't
// return is re-read on its own before anything is deleted. When GitHub
// refuses some search results, the rest are still synced. Failures of single
// issues or posts are returned as an *ItemsFailedError once the sweep has
// finished. A rate limit stops the sweep where it is. A post merged into
// another that exists (a transferred issue's old post) is left alone; one
// merged into a post that's gone is re-read, so it's deleted or re-marked.
func (r *SourceReconciler) Sweep(ctx context.Context, src *v1.FeedbackSource) (int, error) {
	gh := src.Spec.GitHub
	count := func(res Result) { syncedPosts.WithLabelValues(src.Name, string(res)).Inc() }

	var issues []*github.Issue
	// itemErrs are failures of single issues or posts.
	var itemErrs []error
	ids := map[string]bool{}
	for _, q := range SearchQueries(&gh) {
		found, err := r.Syncer.GitHub.SearchIssues(ctx, gh.InstallationID, q, statusField(src), r.Syncer.now())
		if _, ok := errors.AsType[*github.IncompleteError](err); ok {
			itemErrs = append(itemErrs, err)
		} else if err != nil {
			return 0, err
		}
		for i := range found {
			if !ids[found[i].ID] {
				ids[found[i].ID] = true
				issues = append(issues, &found[i])
			}
		}
	}

	synced := 0
	seen := map[string]bool{}
	results, err := r.Syncer.Sync(ctx, src, issues)
	if results == nil && err != nil {
		return 0, err
	}
	if err != nil {
		itemErrs = append(itemErrs, err)
	}
	var failed []v1.RetryIssue
	for i, res := range results {
		seen[v1.PostName(issues[i].Org, issues[i].Repo, issues[i].Number)] = true
		if res == "" {
			count("failed")
			failed = append(failed, v1.RetryIssue{Repository: issues[i].Repo, Number: issues[i].Number})
			continue
		}
		count(res)
		if kept(res) {
			synced++
		}
	}

	var posts v1.PostList
	if err := r.Syncer.reader().List(ctx, &posts); err != nil {
		return synced, fmt.Errorf("listing posts: %w", err)
	}
	exists := make(map[string]bool, len(posts.Items))
	for i := range posts.Items {
		if posts.Items[i].DeletionTimestamp == nil {
			exists[posts.Items[i].Name] = true
		}
	}
	prefix := strings.ToLower(gh.Org) + "."
	for i := range posts.Items {
		p := &posts.Items[i]
		if seen[p.Name] || p.DeletionTimestamp != nil || !ownedBy(p, gh.Org, prefix) {
			continue
		}
		if exists[p.Status.MergedInto] {
			if p.Labels[v1.SearchTenantLabel] != v1.SearchTenantRoot {
				if err := r.Syncer.labelMerged(ctx, p.Name); err != nil {
					itemErrs = append(itemErrs, err)
				}
			}
			continue
		}
		repo, number, ok := IssueRef(p)
		if !ok {
			logf.FromContext(ctx).Info("Can't tell which issue a post is for; leaving it", "post", p.Name)
			continue
		}
		res, err := r.Syncer.SyncIssue(ctx, src, repo, number)
		if _, ok := errors.AsType[*github.RateLimitError](err); ok {
			count("failed")
			return synced, err
		}
		if err != nil {
			count("failed")
			itemErrs = append(itemErrs, err)
			failed = append(failed, v1.RetryIssue{Repository: repo, Number: number})
			continue
		}
		count(res)
		if kept(res) {
			synced++
		}
	}
	limit, err := r.sweepMirrors(ctx, src, true)
	if err != nil {
		itemErrs = append(itemErrs, err)
	}
	if len(itemErrs) > 0 {
		return synced, &ItemsFailedError{Err: errors.Join(itemErrs...), Retry: failed, RateLimit: limit}
	}
	return synced, nil
}

// sweepMirrors syncs the source's releases and changelog entries after its
// posts, so they link the posts as they now are (SweepReleases,
// SweepChangelog). Both are cheap enough to run with every search sweep:
// one listing of the milestones, and one of the changelog category without
// bodies. A full sweep re-reads every changelog discussion. Their failures
// are failures of items in the search sweep: it still finishes and is
// reported as failed. They need no entry in the retry list, and never hold
// back the incremental window: neither sweep searches by update time, and
// each lists every milestone and discussion again, so whatever failed is
// read again next time. A rate limit stops them where they are, and is
// returned on its own as well, so the search sweep, whose posts are done,
// is still recorded before waiting for it.
func (r *SourceReconciler) sweepMirrors(ctx context.Context, src *v1.FeedbackSource, full bool) (*github.RateLimitError, error) {
	log := logf.FromContext(ctx)
	releases, err := r.SweepReleases(ctx, src)
	if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
		return rl, err
	}
	errs := []error{err}
	entries, err := r.SweepChangelog(ctx, src, full)
	if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
		return rl, errors.Join(append(errs, err)...)
	}
	log.V(1).Info("Swept releases and changelog entries", "releases", releases, "changelogEntries", entries, "full", full)
	return nil, errors.Join(append(errs, err)...)
}

// ownedBy reports whether a post is for an issue in org.
func ownedBy(p *v1.Post, org, prefix string) bool {
	if gh := p.Status.GitHub; gh != nil && gh.Org != "" {
		return strings.EqualFold(gh.Org, org)
	}
	return strings.HasPrefix(p.Name, prefix)
}

// sourceStatus is the part of a FeedbackSource's status that sweeps own.
// lastWebhookAt belongs to the webhook consumer, under its own field
// manager.
type sourceStatus struct {
	Conditions    []metav1.Condition  `json:"conditions,omitempty"`
	LastReconcile *v1.ReconcileStatus `json:"lastReconcile,omitempty"`
	RateLimit     *v1.RateLimitStatus `json:"rateLimit,omitempty"`
	Sweeps        *v1.SweepStatus     `json:"sweeps,omitempty"`

	WriteBackRepositories []string `json:"writeBackRepositories,omitempty"`
}

// statusOf is what sweeps last wrote to the source's status.
func statusOf(src *v1.FeedbackSource) sourceStatus {
	st := sourceStatus{
		LastReconcile: src.Status.LastReconcile.DeepCopy(),
		RateLimit:     src.Status.RateLimit.DeepCopy(),
		Sweeps:        src.Status.Sweeps.DeepCopy(),

		WriteBackRepositories: slices.Clone(src.Status.WriteBackRepositories),
	}
	if c := meta.FindStatusCondition(src.Status.Conditions, v1.FeedbackSourceConditionReady); c != nil {
		st.Conditions = []metav1.Condition{*c}
	}
	return st
}

func (st *sourceStatus) sweeps() *v1.SweepStatus {
	if st.Sweeps == nil {
		st.Sweeps = &v1.SweepStatus{}
	}
	return st.Sweeps
}

// setReady sets the Ready condition, keeping its transition time when its
// status doesn't change.
func (st *sourceStatus) setReady(src *v1.FeedbackSource, status metav1.ConditionStatus, reason, message string) {
	conds := slices.Clone(st.Conditions)
	meta.SetStatusCondition(&conds, metav1.Condition{
		Type:               v1.FeedbackSourceConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: src.Generation,
	})
	st.Conditions = []metav1.Condition{*meta.FindStatusCondition(conds, v1.FeedbackSourceConditionReady)}
}

// writeStatus applies st and the installation's current rate limit. Every
// field is applied each time: an apply drops what its manager applied
// before and left out. It writes only to src: if src is gone, or another
// source has its name, nothing is written (see applyStatusTo).
func (r *SourceReconciler) writeStatus(ctx context.Context, src *v1.FeedbackSource, st sourceStatus) error {
	if rl := r.Syncer.GitHub.RateLimit(src.Spec.GitHub.InstallationID); rl != nil {
		st.RateLimit = &v1.RateLimitStatus{Remaining: int32(rl.Remaining), ResetAt: metav1.NewTime(rl.ResetAt.UTC())}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var status map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1.SchemeGroupVersion.String(),
		"kind":       "FeedbackSource",
		"metadata":   map[string]any{"name": src.Name},
		"status":     status,
	}}
	err = applyStatusTo(ctx, r.Client, u, src.UID, src.ResourceVersion, FieldManager)
	if errors.Is(err, errGone) {
		logf.FromContext(ctx).V(1).Info("Not writing the status of a source that is gone", "source", src.Name, "reason", err.Error())
		return nil
	}
	if err != nil {
		return fmt.Errorf("writing the status of FeedbackSource %s: %w", src.Name, err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// RequestSweep asks for a full sweep of the named source as soon as the one
// running, if any, finishes. Requests for a source that is already waiting
// to be swept are merged. It needs SetupWithManager first.
func (r *SourceReconciler) RequestSweep(ctx context.Context, name string) error {
	if r.sweeps == nil {
		return errors.New("the sweep isn't set up")
	}
	r.request(name)
	ev := event.TypedGenericEvent[*v1.FeedbackSource]{Object: &v1.FeedbackSource{ObjectMeta: metav1.ObjectMeta{Name: name}}}
	select {
	case r.sweeps <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// resyncRequested passes updates that set the resync-requested-at
// annotation to a new value.
var resyncRequested = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		if e.ObjectOld == nil || e.ObjectNew == nil {
			return false
		}
		v := e.ObjectNew.GetAnnotations()[v1.AnnotationResyncRequestedAt]
		return v != "" && v != e.ObjectOld.GetAnnotations()[v1.AnnotationResyncRequestedAt]
	},
}

// SetupWithManager reconciles each FeedbackSource when it is created, its
// spec changes, its resync-requested-at annotation changes, or RequestSweep
// asks, and then whenever its next sweep is due. Sources are swept one at
// a time.
func (r *SourceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.sweeps = make(chan event.TypedGenericEvent[*v1.FeedbackSource], 16)
	return ctrl.NewControllerManagedBy(mgr).
		Named("feedback-source-sweep").
		For(&v1.FeedbackSource{}, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, resyncRequested))).
		WatchesRawSource(source.Channel(r.sweeps, &handler.TypedEnqueueRequestForObject[*v1.FeedbackSource]{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

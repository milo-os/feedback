package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.github.org.lowerAscii()",message="metadata.name must be spec.github.org in lower case, so there is one source per org"
// +kubebuilder:printcolumn:name="Org",type=string,JSONPath=`.spec.github.org`
// +kubebuilder:printcolumn:name="Last reconcile",type=date,JSONPath=`.status.lastReconcile.completedAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// FeedbackSource configures what the feedback service syncs from one GitHub
// organization and how GitHub fields map onto posts. There is one per org,
// named after it: a sweep treats every post of the org as its own.
//
// FeedbackSource is a Platform resource stored in etcd.
type FeedbackSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FeedbackSourceSpec   `json:"spec,omitempty"`
	Status FeedbackSourceStatus `json:"status,omitempty"`
}

// FeedbackSourceSpec defines what to sync and how to map it.
type FeedbackSourceSpec struct {
	// GitHub configures the GitHub organization this source syncs.
	GitHub GitHubSource `json:"github"`

	// StatusMapping maps Enhancements project Status option names to post
	// statuses. The empty key matches items with no Status set.
	// +optional
	StatusMapping map[string]PostState `json:"statusMapping,omitempty"`

	// CategoryMapping maps GitHub label names to post categories.
	// +optional
	CategoryMapping map[string]string `json:"categoryMapping,omitempty"`
}

// GitHubSource identifies a GitHub organization and the content to sync from it.
// +kubebuilder:validation:XValidation:rule="has(self.issues) && ((has(self.issues.issueTypes) && size(self.issues.issueTypes) > 0) || (has(self.issues.labels) && size(self.issues.labels) > 0))",message="issues needs at least one issue type or label; a source that includes nothing would delete every post of the org"
type GitHubSource struct {
	// Org is the GitHub organization login.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`
	Org string `json:"org"`

	// InstallationID is the GitHub App installation ID for Org.
	InstallationID int64 `json:"installationID"`

	// Repositories selects which public repositories are synced. Private
	// repositories are always skipped.
	// +optional
	Repositories RepositorySelector `json:"repositories,omitempty"`

	// Issues selects which issues become posts. An issue is included when it
	// matches any issue type or label, and is not excluded.
	// +optional
	Issues IssueSelector `json:"issues,omitempty"`

	// Project is the GitHub project that provides status and receives vote
	// totals.
	// +optional
	Project *ProjectRef `json:"project,omitempty"`

	// Milestones configures the repository whose milestones become releases.
	// +optional
	Milestones *MilestoneSource `json:"milestones,omitempty"`

	// Changelog configures the discussion category that becomes changelog
	// entries.
	// +optional
	Changelog *ChangelogSource `json:"changelog,omitempty"`

	// WriteBack lets staff create approved submissions' issues in the org's
	// repositories (SubmissionReview.spec.repository). Without it, none can
	// be chosen.
	// +optional
	WriteBack *WriteBackSource `json:"writeBack,omitempty"`
}

// WriteBackSource selects the repositories staff can choose for an approved
// submission's issue.
type WriteBackSource struct {
	// Repositories narrows the repositories that can be chosen. Only ones
	// the source syncs ever can, since the issue must become a post; with
	// no patterns, all of those.
	// +optional
	Repositories RepositorySelector `json:"repositories,omitempty"`
}

// RepositorySelector includes and excludes repositories by name or glob
// (path.Match syntax), ignoring case.
type RepositorySelector struct {
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^([A-Za-z0-9._*?-]|\[([A-Za-z0-9._](-[A-Za-z0-9._])?)+\])+$`
	Include []string `json:"include,omitempty"`
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^([A-Za-z0-9._*?-]|\[([A-Za-z0-9._](-[A-Za-z0-9._])?)+\])+$`
	Exclude []string `json:"exclude,omitempty"`
}

// IssueSelector selects issues by type and label, ignoring case. Values
// can't contain a double quote, which GitHub search can't escape.
type IssueSelector struct {
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[^"]+$`
	IssueTypes []string `json:"issueTypes,omitempty"`
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[^"]+$`
	Labels []string `json:"labels,omitempty"`
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[^"]+$`
	ExcludeLabels []string `json:"excludeLabels,omitempty"`
	// ExcludeClosedIssueTypes lists issue types that stop being posts once
	// the issue is closed, whatever else selects them. A post whose issue
	// closes is removed by the next sync.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[^"]+$`
	ExcludeClosedIssueTypes []string `json:"excludeClosedIssueTypes,omitempty"`
}

// ProjectRef identifies a GitHub ProjectV2 and the fields the service uses.
type ProjectRef struct {
	// Owner is the org that owns the project.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`
	Owner string `json:"owner"`
	// Number is the project number.
	Number int32 `json:"number"`
	// StatusField is the single-select field that holds item status.
	// +optional
	StatusField string `json:"statusField,omitempty"`
	// VotesField is the number field the service writes vote totals to.
	// +optional
	VotesField string `json:"votesField,omitempty"`
}

// MilestoneSource is the repository whose milestones become releases.
type MilestoneSource struct {
	// Repository is in the source's org. Releases are named
	// "<org>.<repository>.<number>", so it must make a valid object name:
	// letters, digits and hyphens, in parts separated by dots, each
	// starting and ending with a letter or digit. The org's ".github"
	// repository can't be used.
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`
	Repository string `json:"repository"`
}

// ChangelogSource is where changelog entries come from: a discussion
// category, a changelog file, or both.
// +kubebuilder:validation:XValidation:rule="has(self.repository) == has(self.discussionCategory)",message="repository and discussionCategory are set together"
// +kubebuilder:validation:XValidation:rule="has(self.repository) || has(self.file)",message="changelog needs a discussion category, a file or both"
type ChangelogSource struct {
	// Repository is in the source's org, and must make a valid object name
	// as for MilestoneSource: entries for its discussions are named
	// "<org>.<repository>.<number>".
	// +optional
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`
	Repository string `json:"repository,omitempty"`
	// DiscussionCategory is the slug or name of the category in Repository
	// whose discussions are changelog entries.
	// +optional
	DiscussionCategory string `json:"discussionCategory,omitempty"`
	// File is a Mintlify changelog page whose <Update> blocks are changelog
	// entries.
	// +optional
	File *ChangelogFile `json:"file,omitempty"`
}

// ChangelogFile is a Mintlify changelog page in a repository of the
// source's org, read from its default branch. Each <Update> block is an
// entry: its "## " heading the title, its label ("December 11, 2026") the
// publish date, and the rest its body. An Update that links one of
// Repository's discussions is that discussion's entry, so it isn't synced
// twice.
type ChangelogFile struct {
	// Repository is in the source's org, and must make a valid object name
	// as for MilestoneSource: its entries are named
	// "<org>.<repository>.<date>-<heading>".
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`
	Repository string `json:"repository"`
	// Path is the file's path in the repository, such as "changelog.mdx".
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	// +kubebuilder:validation:XValidation:rule="!self.split('/').exists(p, p == '..' || p == '.')",message="path can't contain . or .. parts"
	Path string `json:"path"`
	// SiteURL is where the docs site is published, such as
	// "https://www.datum.net/docs". Links in the file to the site's own
	// pages ("/domain-dns/dns") are made absolute against it; without it
	// they are left as they are.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^https://[^\s"]+[^/]$`
	SiteURL string `json:"siteURL,omitempty"`
}

// FeedbackSourceStatus reports sync health for the source.
type FeedbackSourceStatus struct {
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastWebhookAt is when the last webhook for this source was processed.
	// +optional
	LastWebhookAt *metav1.Time `json:"lastWebhookAt,omitempty"`

	// LastReconcile describes the last search sweep, full or incremental,
	// to finish. Its postsSynced counts the posts of the issues that sweep
	// found: every included issue for a full sweep, only those updated
	// since the last one for an incremental sweep.
	// +optional
	LastReconcile *ReconcileStatus `json:"lastReconcile,omitempty"`

	// RateLimit is the GitHub rate limit for this installation.
	// +optional
	RateLimit *RateLimitStatus `json:"rateLimit,omitempty"`

	// Sweeps records feedback-sync's sweeps of the source, which decide
	// when each kind is next due.
	// +optional
	Sweeps *SweepStatus `json:"sweeps,omitempty"`

	// WriteBackRepositories are the names of the org's repositories an
	// approved submission's issue can be created in, sorted: those
	// spec.github.writeBack selects that are public, aren't archived, have
	// issues turned on and have the issue type write-back uses. Every search
	// sweep lists them again. Clients offer these to staff.
	// +optional
	// +listType=set
	WriteBackRepositories []string `json:"writeBackRepositories,omitempty"`
}

// SweepStatus records the sweeps feedback-sync runs over a source.
type SweepStatus struct {
	// UpdatedSince is when the last search sweep to finish started. The
	// next incremental sweep searches for issues updated since then, less
	// an overlap for clock skew and search lag, and never from before the
	// last full sweep started. Issues a sweep failed to sync are kept in
	// retry instead of holding it back.
	// +optional
	UpdatedSince *metav1.Time `json:"updatedSince,omitempty"`

	// Retry are issues search sweeps found but failed to sync, oldest
	// first. Each incremental sweep reads them again directly and drops
	// those that sync. A full sweep replaces the list with its own
	// failures. When more than 100 fail, the oldest are dropped; the next
	// full sweep finds them again.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	Retry []RetryIssue `json:"retry,omitempty"`

	// LastFull is the last full sweep to finish: a search for every issue
	// the source includes, and a re-read of each of the org's posts it
	// didn't find, removing those that no longer match.
	// +optional
	LastFull *ReconcileStatus `json:"lastFull,omitempty"`

	// FullGeneration is the generation of the spec the last full sweep
	// used. A spec change runs a full sweep.
	// +optional
	FullGeneration int64 `json:"fullGeneration,omitempty"`

	// LastReactions is the last 👍 sweep to finish. Its postsSynced counts
	// the open posts it checked.
	// +optional
	LastReactions *ReconcileStatus `json:"lastReactions,omitempty"`

	// ResyncRequestedAt is the last value of the
	// feedback.miloapis.com/resync-requested-at annotation a full sweep
	// handled. A different value runs another.
	// +optional
	ResyncRequestedAt string `json:"resyncRequestedAt,omitempty"`
}

// RetryIssue is an issue in the source's org a sweep failed to sync.
type RetryIssue struct {
	Repository string `json:"repository"`
	Number     int32  `json:"number"`
}

// ReconcileStatus describes a completed reconcile.
type ReconcileStatus struct {
	// StartedAt is when the sweep started.
	// +optional
	StartedAt   *metav1.Time `json:"startedAt,omitempty"`
	CompletedAt metav1.Time  `json:"completedAt"`
	// +optional
	PostsSynced int32 `json:"postsSynced,omitempty"`
}

// RateLimitStatus is a snapshot of the GitHub rate limit.
type RateLimitStatus struct {
	Remaining int32       `json:"remaining"`
	ResetAt   metav1.Time `json:"resetAt"`
}

// +kubebuilder:object:root=true

// FeedbackSourceList is a list of FeedbackSource.
type FeedbackSourceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []FeedbackSource `json:"items"`
}

// AnnotationResyncRequestedAt on a FeedbackSource asks feedback-sync for a
// full sweep. Each new value, such as the time it was set, runs one.
const AnnotationResyncRequestedAt = "feedback.miloapis.com/resync-requested-at"

// FeedbackSource conditions and their reasons, written by feedback-sync.
const (
	// FeedbackSourceConditionReady is True when the last sweep synced every
	// matching issue.
	FeedbackSourceConditionReady = "Ready"

	// FeedbackSourceReasonSynced: the last sweep finished without errors.
	FeedbackSourceReasonSynced = "Synced"
	// FeedbackSourceReasonSyncFailed: the last sweep couldn't read GitHub or
	// write some posts; the message says what failed.
	FeedbackSourceReasonSyncFailed = "SyncFailed"
	// FeedbackSourceReasonRateLimited: the sweep is waiting for the
	// installation's GitHub rate limit to reset.
	FeedbackSourceReasonRateLimited = "RateLimited"
)

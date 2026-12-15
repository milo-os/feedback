package v1alpha1

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReleaseName is the name of the Release for a GitHub milestone:
// "<org>.<repository>.<number>", lower-cased. The milestone number never
// changes, so neither does the name when the milestone is renamed.
func ReleaseName(org, repository string, number int32) string {
	return fmt.Sprintf("%s.%s.%d", strings.ToLower(org), strings.ToLower(repository), number)
}

// ChangelogEntryName is the name of the ChangelogEntry for a GitHub
// discussion: "<org>.<repository>.<number>", lower-cased.
func ChangelogEntryName(org, repository string, number int32) string {
	return fmt.Sprintf("%s.%s.%d", strings.ToLower(org), strings.ToLower(repository), number)
}

// ChangelogFileEntryName is the name of the ChangelogEntry for an Update
// block of a changelog file: "<org>.<repository>.<date>-<slug>", lower-cased,
// where date is the entry's publish date as YYYY-MM-DD and slug is its
// title's letters and digits joined by hyphens, cut so the name fits in 253
// characters. It never ends in a number on its own, so it can't be taken for
// a discussion's entry.
func ChangelogFileEntryName(org, repository string, published time.Time, title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	prefix := fmt.Sprintf("%s.%s.%s", strings.ToLower(org), strings.ToLower(repository), published.UTC().Format("2006-01-02"))
	slug := strings.Trim(b.String(), "-")
	if max := 253 - len(prefix) - 1; len(slug) > max {
		slug = strings.TrimRight(slug[:max], "-")
	}
	if slug == "" {
		slug = "entry"
	}
	return prefix + "-" + slug
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform;User"
// +kubebuilder:printcolumn:name="Title",type=string,JSONPath=`.status.title`
// +kubebuilder:printcolumn:name="Due",type=string,JSONPath=`.status.dueOn`
// +kubebuilder:printcolumn:name="Shipped",type=boolean,JSONPath=`.status.shipped`

// Release maps to a milestone in the FeedbackSource's milestones repository.
// Only feedback-sync writes releases; everyone can read them.
type Release struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status ReleaseStatus `json:"status,omitempty"`
}

// ReleaseStatus is synced from the milestone.
type ReleaseStatus struct {
	// Title is the milestone title, e.g. "Hedy: 2.0".
	Title string `json:"title"`
	// +optional
	Codename string `json:"codename,omitempty"`
	// +optional
	Version string `json:"version,omitempty"`
	// DueOn is the milestone due date, as YYYY-MM-DD.
	// +optional
	DueOn string `json:"dueOn,omitempty"`
	// Shipped is set when the milestone is closed.
	// +optional
	Shipped bool `json:"shipped,omitempty"`
	// +optional
	DescriptionHTML string `json:"descriptionHTML,omitempty"`
	// CoverImage is a key into the website's static assets. feedback-sync
	// doesn't set it, since GitHub has nothing it could come from, and
	// leaves it to whoever does.
	// +optional
	CoverImage string `json:"coverImage,omitempty"`
	// Posts are the names of posts on the milestone.
	// +optional
	// +listType=set
	Posts []string `json:"posts,omitempty"`
	// +optional
	GitHub *GitHubLink `json:"github,omitempty"`
}

// +kubebuilder:object:root=true

// ReleaseList is a list of Release.
type ReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Release `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="discovery.miloapis.com/parent-contexts=Platform;User"
// +kubebuilder:printcolumn:name="Title",type=string,JSONPath=`.status.title`
// +kubebuilder:printcolumn:name="Published",type=date,JSONPath=`.status.publishedAt`

// ChangelogEntry maps to a discussion in the FeedbackSource's changelog
// category, or an Update block of its changelog file. Only feedback-sync
// writes entries; everyone can read them.
type ChangelogEntry struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status ChangelogEntryStatus `json:"status,omitempty"`
}

// ChangelogEntryStatus is synced from the discussion or Update block.
type ChangelogEntryStatus struct {
	Title       string      `json:"title"`
	PublishedAt metav1.Time `json:"publishedAt"`
	// Categories are mapped from discussion labels, or from an Update
	// block's description and tags.
	// +optional
	// +listType=set
	Categories []string `json:"categories,omitempty"`
	// BodyHTML is the discussion body, or the Update block's Markdown
	// rendered, sanitised like post bodies.
	// +optional
	BodyHTML string `json:"bodyHTML,omitempty"`
	// Posts are the names of posts referenced in the body.
	// +optional
	// +listType=set
	Posts []string `json:"posts,omitempty"`
	// IssueRefs are every issue referenced in the body, as
	// "<org>/<repo>#<number>". A reference to a post's work item rather than
	// the post marks that post part-shipped.
	// +optional
	// +listType=set
	IssueRefs []string `json:"issueRefs,omitempty"`
	// +optional
	Reactions ChangelogReactions `json:"reactions,omitempty"`
	// +optional
	GitHub *GitHubLink `json:"github,omitempty"`
}

// ChangelogReactions are reaction counts on the discussion.
type ChangelogReactions struct {
	// +optional
	ThumbsUp int32 `json:"thumbsUp,omitempty"`
}

// +kubebuilder:object:root=true

// ChangelogEntryList is a list of ChangelogEntry.
type ChangelogEntryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ChangelogEntry `json:"items"`
}

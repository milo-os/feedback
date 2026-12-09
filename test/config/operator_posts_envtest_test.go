package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// TestOperatorPostWritesInAnAPIServer loads feedback-operator-posts.yaml into
// an envtest API server and checks feedback-operator can change a post's
// stage label and status, and nothing else about it, while other users
// can.
func TestOperatorPostWritesInAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run with task test")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start API server: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range load(t, "../../config/milo/rbac") {
		if k := o.str("kind"); k == "ValidatingAdmissionPolicy" || k == "ValidatingAdmissionPolicyBinding" {
			if err := admin.Create(ctx, &unstructured.Unstructured{Object: o}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// system:masters gets past RBAC, so only the policy can refuse.
	user, err := env.AddUser(envtest.User{Name: "system:feedback-operator@feedback.miloapis.com", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	operator, err := client.New(user.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	post := &v1.Post{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud.enhancements.912", Labels: map[string]string{
		v1.LabelOrg: "datum-cloud", v1.LabelStage: string(v1.DeliveryStageRequested),
	}}}
	if err := admin.Create(ctx, post); err != nil {
		t.Fatal(err)
	}
	change := func(c client.Client, f func(*v1.Post)) error {
		var p v1.Post
		if err := admin.Get(ctx, client.ObjectKeyFromObject(post), &p); err != nil {
			return err
		}
		f(&p)
		return c.Update(ctx, &p)
	}
	refused := func(err error) bool {
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "feedback-operator may")
	}

	// The policy takes effect once the API server has loaded it.
	hide := func(p *v1.Post) { p.Spec.Hidden = true }
	deadline := time.Now().Add(30 * time.Second)
	for err := change(operator, hide); !refused(err); err = change(operator, hide) {
		if time.Now().After(deadline) {
			t.Fatalf("changing spec: %v; want the policy to refuse it", err)
		}
		if err == nil {
			// Undo it as admin and try again.
			if err := change(admin, func(p *v1.Post) { p.Spec.Hidden = false }); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}

	for _, tc := range []struct {
		what   string
		change func(*v1.Post)
		allow  bool
	}{
		{"the stage label", func(p *v1.Post) { p.Labels[v1.LabelStage] = string(v1.DeliveryStagePlanned) }, true},
		{"removing the stage label", func(p *v1.Post) { delete(p.Labels, v1.LabelStage) }, true},
		{"adding the stage label", func(p *v1.Post) { p.Labels[v1.LabelStage] = string(v1.DeliveryStagePickedUp) }, true},
		{"another label", func(p *v1.Post) { p.Labels[v1.LabelOrg] = "milo-os" }, false},
		{"adding a label", func(p *v1.Post) { p.Labels["extra"] = "x" }, false},
		{"removing a label", func(p *v1.Post) { delete(p.Labels, v1.LabelOrg) }, false},
		{"the spec", hide, false},
	} {
		err := change(operator, tc.change)
		if tc.allow && err != nil {
			t.Errorf("%s: %v; want it allowed", tc.what, err)
		}
		if !tc.allow && !refused(err) {
			t.Errorf("%s: %v; want the policy to refuse it", tc.what, err)
		}
	}

	// Status is a subresource the policy doesn't match.
	var p v1.Post
	if err := admin.Get(ctx, client.ObjectKeyFromObject(post), &p); err != nil {
		t.Fatal(err)
	}
	p.Status.State = v1.PostStatePlanning
	if err := operator.Status().Update(ctx, &p); err != nil {
		t.Errorf("status: %v; want it allowed", err)
	}
	// Other users aren't limited.
	if err := change(admin, func(p *v1.Post) { p.Labels["extra"] = "x"; p.Spec.Hidden = true }); err != nil {
		t.Errorf("admin: %v; want it allowed", err)
	}
}

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	vpaAPIGroup = "autoscaling.k8s.io"

	vpaResource        = "verticalpodautoscalers"
	checkpointResource = "verticalpodautoscalercheckpoints"

	// Access checks are retried for a while because the default ClusterRoles
	// (admin, edit, view) are re-aggregated by the kube-controller-manager in the
	// background, and because a freshly created RoleBinding may need a moment to
	// be reflected in the authorizer.
	accessCheckTimeout  = 2 * time.Minute
	accessCheckInterval = 2 * time.Second
)

// accessCheck is a single SubjectAccessReview expectation.
type accessCheck struct {
	verb     string
	group    string
	resource string
	allowed  bool
}

func checks(group, resource string, allowed bool, verbs ...string) []accessCheck {
	out := make([]accessCheck, 0, len(verbs))
	for _, verb := range verbs {
		out = append(out, accessCheck{verb: verb, group: group, resource: resource, allowed: allowed})
	}
	return out
}

// newClient returns a client for the cluster described by the ambient kubeconfig.
func newClient(t *testing.T) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	for _, addToScheme := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		rbacv1.AddToScheme,
		authorizationv1.AddToScheme,
	} {
		if err := addToScheme(scheme); err != nil {
			t.Fatalf("add to scheme: %v", err)
		}
	}

	cfg, err := config.GetConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}

	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	return cl
}

// verifyAccess polls until every check for the user in the namespace has the
// expected SubjectAccessReview result.
func verifyAccess(t *testing.T, cl client.Client, user, namespace string, expected []accessCheck) {
	t.Helper()

	ctx := context.Background()
	deadline := time.Now().Add(accessCheckTimeout)

	for {
		mismatch := ""

		for _, c := range expected {
			sar := &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User: user,
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: namespace,
						Verb:      c.verb,
						Group:     c.group,
						Resource:  c.resource,
					},
				},
			}
			if err := cl.Create(ctx, sar); err != nil {
				t.Fatalf("create SubjectAccessReview for %s %s.%s: %v", c.verb, c.resource, c.group, err)
			}
			if sar.Status.Allowed != c.allowed {
				mismatch = fmt.Sprintf("user %q: %s %s.%s in namespace %s: allowed=%t, expected %t",
					user, c.verb, c.resource, c.group, namespace, sar.Status.Allowed, c.allowed)
				break
			}
		}

		if mismatch == "" {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for namespace user access: %s", accessCheckTimeout, mismatch)
		}

		time.Sleep(accessCheckInterval)
	}
}

// bindUserToDefaultRole binds user to one of the default namespace ClusterRoles
// (admin, edit, view) in the given namespace.
func bindUserToDefaultRole(t *testing.T, cl client.Client, user, role, namespace string) {
	t.Helper()

	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "vpa-e2e-" + role, Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
	}
	if err := cl.Create(context.Background(), binding); err != nil {
		t.Fatalf("create %s RoleBinding: %v", role, err)
	}
}

// TestNamespaceUserAccess verifies that the default namespace admin, edit and
// view ClusterRoles grant access to VerticalPodAutoscaler objects in the user's
// own namespace.
//
// The access may come either from the aggregated ClusterRoles shipped with this
// operator or from OLM's own role aggregation for provided APIs, so only access
// that must be granted is asserted here. Neither source grants less than what is
// checked below, which means this test passes regardless of which one is in
// effect, but still fails if the default roles lose access to
// VerticalPodAutoscalers (the regression this test exists for).
func TestNamespaceUserAccess(t *testing.T) {
	ctx := context.Background()
	cl := newClient(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vpa-e2e-rbac-"}}
	if err := cl.Create(ctx, ns); err != nil {
		t.Fatalf("create test namespace: %v", err)
	}
	t.Cleanup(func() {
		if err := cl.Delete(context.Background(), ns); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete test namespace %s: %v", ns.Name, err)
		}
	})

	readVerbs := []string{"get", "list", "watch"}
	writeVerbs := []string{"create", "update", "patch", "delete"}

	editorClaims := checks(vpaAPIGroup, vpaResource, true, readVerbs...)
	editorClaims = append(editorClaims, checks(vpaAPIGroup, vpaResource, true, writeVerbs...)...)
	editorClaims = append(editorClaims, checks(vpaAPIGroup, checkpointResource, true, readVerbs...)...)

	viewerClaims := checks(vpaAPIGroup, vpaResource, true, readVerbs...)
	viewerClaims = append(viewerClaims, checks(vpaAPIGroup, checkpointResource, true, readVerbs...)...)

	users := []struct {
		role   string
		claims []accessCheck
	}{
		{role: "admin", claims: editorClaims},
		{role: "edit", claims: editorClaims},
		{role: "view", claims: viewerClaims},
	}

	for _, u := range users {
		user := "vpa-e2e-" + u.role
		bindUserToDefaultRole(t, cl, user, u.role, ns.Name)

		t.Run(u.role, func(t *testing.T) {
			verifyAccess(t, cl, user, ns.Name, u.claims)
		})
	}
}

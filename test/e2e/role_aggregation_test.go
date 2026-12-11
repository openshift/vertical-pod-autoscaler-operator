package e2e

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	vpaAPIGroup           = "autoscaling.k8s.io"
	vpaControllerAPIGroup = "autoscaling.openshift.io"
	olmConfigName         = "cluster"
	olmConfigCRDName      = "olmconfigs.operators.coreos.com"
	olmManagedLabel       = "olm.managed"

	vpaResource           = "verticalpodautoscalers"
	checkpointResource    = "verticalpodautoscalercheckpoints"
	vpaControllerResource = "verticalpodautoscalercontrollers"
)

var (
	olmConfigGVK = schema.GroupVersionKind{Group: "operators.coreos.com", Version: "v1", Kind: "OLMConfig"}
	crdGVK       = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

	// olmGeneratedRolePrefixes are the name prefixes of the ClusterRoles that OLM
	// generates for the operator's provided APIs, e.g.
	// "verticalpodautoscalers.autoscaling.k8s.io-v1-admin".
	olmGeneratedRolePrefixes = []string{
		vpaResource + "." + vpaAPIGroup + "-",
		checkpointResource + "." + vpaAPIGroup + "-",
		vpaControllerResource + "." + vpaControllerAPIGroup + "-",
	}
)

// olmSupportsRoleAggregation reports whether the cluster's OLMConfig CRD has
// the spec.features.roleAggregation field.
func olmSupportsRoleAggregation(ctx context.Context, cl client.Client) bool {
	GinkgoHelper()

	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	err := cl.Get(ctx, types.NamespacedName{Name: olmConfigCRDName}, crd)
	if apierrors.IsNotFound(err) {
		return false
	}
	Expect(err).NotTo(HaveOccurred(), "get OLMConfig CRD")

	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	Expect(err).NotTo(HaveOccurred(), "read OLMConfig CRD versions")
	for _, v := range versions {
		version, ok := v.(map[string]interface{})
		if !ok || version["name"] != olmConfigGVK.Version {
			continue
		}
		_, found, err := unstructured.NestedMap(version,
			"schema", "openAPIV3Schema", "properties", "spec", "properties",
			"features", "properties", "roleAggregation")
		return err == nil && found
	}
	return false
}

// getRoleAggregation returns a copy of the OLMConfig's
// spec.features.roleAggregation, or nil if it is not set.
func getRoleAggregation(ctx context.Context, cl client.Client) map[string]interface{} {
	GinkgoHelper()

	olmConfig := &unstructured.Unstructured{}
	olmConfig.SetGroupVersionKind(olmConfigGVK)
	Expect(cl.Get(ctx, types.NamespacedName{Name: olmConfigName}, olmConfig)).To(Succeed(), "get OLMConfig")
	roleAggregation, found, err := unstructured.NestedMap(olmConfig.Object, "spec", "features", "roleAggregation")
	Expect(err).NotTo(HaveOccurred(), "read OLMConfig roleAggregation")
	if !found {
		return nil
	}
	return roleAggregation
}

// setRoleAggregation sets the OLMConfig's spec.features.roleAggregation to the
// given value, or removes it when roleAggregation is nil.
func setRoleAggregation(ctx context.Context, cl client.Client, roleAggregation map[string]interface{}) {
	GinkgoHelper()

	Eventually(func(g Gomega) {
		olmConfig := &unstructured.Unstructured{}
		olmConfig.SetGroupVersionKind(olmConfigGVK)
		g.Expect(cl.Get(ctx, types.NamespacedName{Name: olmConfigName}, olmConfig)).To(Succeed(), "get OLMConfig")
		if roleAggregation == nil {
			unstructured.RemoveNestedField(olmConfig.Object, "spec", "features", "roleAggregation")
		} else {
			g.Expect(unstructured.SetNestedMap(olmConfig.Object, roleAggregation,
				"spec", "features", "roleAggregation")).To(Succeed(), "set OLMConfig roleAggregation")
		}
		g.Expect(cl.Update(ctx, olmConfig)).To(Succeed(), "update OLMConfig")
	}, verifyPollTimeout, verifyPollInterval).Should(Succeed())
}

// waitForOLMRoleAggregation waits until the ClusterRoles that OLM generates for
// the operator's provided APIs carry (aggregated=true) or lack
// (aggregated=false) the default-role aggregation labels. If the operator was
// not installed by OLM there are no such roles and this returns immediately.
func waitForOLMRoleAggregation(ctx context.Context, cl client.Client, aggregated bool) {
	GinkgoHelper()

	Eventually(func(g Gomega) {
		roles := &rbacv1.ClusterRoleList{}
		g.Expect(cl.List(ctx, roles, client.HasLabels{olmManagedLabel})).To(Succeed(), "list OLM-managed ClusterRoles")
		for _, role := range roles.Items {
			suffix := role.Name[strings.LastIndex(role.Name, "-")+1:]
			if suffix != "admin" && suffix != "edit" && suffix != "view" {
				continue
			}
			for _, prefix := range olmGeneratedRolePrefixes {
				if !strings.HasPrefix(role.Name, prefix) {
					continue
				}
				label := "rbac.authorization.k8s.io/aggregate-to-" + suffix
				_, has := role.Labels[label]
				g.Expect(has).To(Equal(aggregated), "ClusterRole %s label %s", role.Name, label)
			}
		}
	}, verifyPollTimeout, verifyPollInterval).Should(Succeed())
}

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

// verifyAccess polls until every check for the user in the namespace has the
// expected SubjectAccessReview result. Polling covers the delay before the
// kube-controller-manager re-aggregates the default ClusterRoles.
func verifyAccess(ctx context.Context, cl client.Client, user, namespace string, expected []accessCheck) {
	GinkgoHelper()

	Eventually(func(g Gomega) {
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
			g.Expect(cl.Create(ctx, sar)).To(Succeed(), "create SubjectAccessReview")
			g.Expect(sar.Status.Allowed).To(Equal(c.allowed),
				"user %q %s %s.%s in namespace %s", user, c.verb, c.resource, c.group, namespace)
		}
	}, verifyPollTimeout, verifyPollInterval).Should(Succeed())
}

var _ = Describe("VerticalPodAutoscaler access for namespace users", func() {
	var (
		ctx       context.Context
		cl        client.Client
		namespace string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		cl, err = newClient()
		Expect(err).NotTo(HaveOccurred(), "create client")

		if !olmSupportsRoleAggregation(ctx, cl) {
			Skip("OLMConfig does not support spec.features.roleAggregation on this cluster")
		}

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vpa-e2e-role-aggregation-"}}
		Expect(cl.Create(ctx, ns)).To(Succeed(), "create test namespace")
		namespace = ns.Name
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(cl.Delete(ctx, ns))).To(Succeed(), "delete test namespace")
		})

		for _, role := range []string{"admin", "edit", "view"} {
			binding := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "vpa-e2e-" + role, Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "vpa-e2e-" + role}},
			}
			Expect(cl.Create(ctx, binding)).To(Succeed(), fmt.Sprintf("create %s RoleBinding", role))
		}
	})

	It("keeps access when OLM role aggregation is disabled", func() {
		initial := getRoleAggregation(ctx, cl)
		DeferCleanup(func() {
			By("restoring the initial OLM role aggregation configuration")
			setRoleAggregation(ctx, cl, initial)
			// If aggregation was initially disabled, an allowlist may make the
			// expected labels vary per API, so only wait for the common case.
			if disabled, _ := initial["disable"].(bool); !disabled {
				waitForOLMRoleAggregation(ctx, cl, true)
			}
		})

		By("disabling OLM role aggregation for all provided APIs")
		setRoleAggregation(ctx, cl, map[string]interface{}{"disable": true})
		waitForOLMRoleAggregation(ctx, cl, false)

		vpaWrite := []string{"create", "update", "patch", "delete"}
		read := []string{"get", "list", "watch"}

		var editorChecks []accessCheck
		editorChecks = append(editorChecks, checks(vpaAPIGroup, vpaResource, true, read...)...)
		editorChecks = append(editorChecks, checks(vpaAPIGroup, vpaResource, true, vpaWrite...)...)
		editorChecks = append(editorChecks, checks(vpaAPIGroup, checkpointResource, true, read...)...)
		editorChecks = append(editorChecks, checks(vpaAPIGroup, checkpointResource, false, vpaWrite...)...)
		editorChecks = append(editorChecks, checks(vpaControllerAPIGroup, vpaControllerResource, false, "get", "create")...)

		var viewerChecks []accessCheck
		viewerChecks = append(viewerChecks, checks(vpaAPIGroup, vpaResource, true, read...)...)
		viewerChecks = append(viewerChecks, checks(vpaAPIGroup, vpaResource, false, vpaWrite...)...)
		viewerChecks = append(viewerChecks, checks(vpaAPIGroup, checkpointResource, true, read...)...)
		viewerChecks = append(viewerChecks, checks(vpaControllerAPIGroup, vpaControllerResource, false, "get")...)

		By("verifying namespace admin users can manage VerticalPodAutoscalers")
		verifyAccess(ctx, cl, "vpa-e2e-admin", namespace, editorChecks)
		By("verifying namespace edit users can manage VerticalPodAutoscalers")
		verifyAccess(ctx, cl, "vpa-e2e-edit", namespace, editorChecks)
		By("verifying namespace view users can read VerticalPodAutoscalers")
		verifyAccess(ctx, cl, "vpa-e2e-view", namespace, viewerChecks)
	})
})

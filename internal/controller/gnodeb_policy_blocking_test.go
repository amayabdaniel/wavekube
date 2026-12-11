package controller

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

// docs/SECURITY_REVIEW_2026-09.md 5: "the allowed-registry check is
// prefix-match, log-only and non-blocking -- a disallowed-registry image is
// still deployed."
//
// checkSecurityPolicy was never the problem. It returned an error and
// TestGNodeB_checkSecurityPolicy_EnforcesAllowedRegistries passed. The problem
// was the caller:
//
//	if err := r.checkSecurityPolicy(ctx, gnb); err != nil {
//	    logger.Error(err, "Security policy check failed")
//	}
//
// and the fact that this block sat BELOW reconcileDeployment, so the refused
// image was deployed before anything looked at the policy. A unit test on the
// predicate cannot see either half of that: the tests here drive Reconcile and
// assert on the Deployment, which is the only thing that says whether the
// check is a control or a log line.

func policyFixture(t *testing.T, registries ...string) *ranv1alpha1.RANSecurityPolicy {
	t.Helper()
	return &ranv1alpha1.RANSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "strict-policy", Namespace: "default"},
		Spec:       ranv1alpha1.RANSecurityPolicySpec{AllowedRegistries: registries},
	}
}

func gnbFixture(name, image string) *ranv1alpha1.GNodeB {
	return &ranv1alpha1.GNodeB{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: ranv1alpha1.GNodeBSpec{
			Image:             image,
			SecurityPolicyRef: "strict-policy",
			Replicas:          1,
		},
	}
}

// deploymentFor looks up the Deployment reconcileDeployment actually creates.
// The name is gnb.Name + "-ran": an earlier version of this helper used the
// plain GNodeB name, so every "no Deployment exists" assertion below passed
// against a tree that had deployed the refused image under <name>-ran. The
// suffix is read off reconcileDeployment rather than spelled twice.
func deploymentFor(t *testing.T, r *GNodeBReconciler, gnbName string) (*appsv1.Deployment, error) {
	t.Helper()
	deploy := &appsv1.Deployment{}
	err := r.Get(context.Background(),
		types.NamespacedName{Name: gnbName + "-ran", Namespace: "default"}, deploy)
	return deploy, err
}

func TestReconcile_DisallowedRegistryDeploysNothing(t *testing.T) {
	scheme := gnbScheme(t)
	gnb := gnbFixture("evil-cell", "evil.example/aerial:latest")
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policyFixture(t, "nvcr.io/nvidia"), gnb).
		WithStatusSubresource(gnb).Build()
	r := &GNodeBReconciler{Client: c, Scheme: scheme}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "evil-cell", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("a refused spec is not an operator-visible controller error; got %v", err)
	}

	// THE assertion. Everything else here is detail.
	if _, err := deploymentFor(t, r, "evil-cell"); !apierrors.IsNotFound(err) {
		t.Fatalf("a Deployment exists for an image from a disallowed registry (get err = %v)", err)
	}

	// Retrying cannot change the answer; only an edit to the spec or the policy
	// can, and either triggers a fresh reconcile. A requeue here would be a hot
	// loop against the apiserver for as long as the bad spec is applied.
	if res.Requeue || res.RequeueAfter != 0 {
		t.Errorf("violation requeued (%+v); nothing will change until the operator edits something", res)
	}

	got := &ranv1alpha1.GNodeB{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "evil-cell", Namespace: "default"}, got); err != nil {
		t.Fatalf("get gnodeb: %v", err)
	}
	if got.Status.Phase != "Rejected" {
		t.Errorf("phase = %q, want Rejected; an operator reading Initializing would wait for a cell that is never coming", got.Status.Phase)
	}
	ready := findCondition(got.Status.Conditions, "Ready")
	if ready == nil {
		t.Fatal("no Ready condition; kubectl wait --for=condition=Ready and Argo/Flux health checks block to timeout with no reason")
	}
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s, want False", ready.Status)
	}
	if ready.Reason != "SecurityPolicyViolation" {
		t.Errorf("Ready reason = %q, want SecurityPolicyViolation", ready.Reason)
	}
	// The message has to name the image, or the operator has to go digging to
	// find out which of their fields was refused.
	if !contains(ready.Message, "evil.example/aerial:latest") {
		t.Errorf("Ready message does not name the refused image: %q", ready.Message)
	}
}

// TestReconcile_MissingPolicyRequeuesRatherThanDeploying — a referenced policy
// that does not exist yet is a GitOps apply-ordering race, not a violation.
// Nothing in this controller watches RANSecurityPolicy, so returning without a
// requeue would stall the GNodeB until something else touched it. It must still
// not deploy: a policy that cannot be evaluated is not a policy that passed.
func TestReconcile_MissingPolicyRequeuesRatherThanDeploying(t *testing.T) {
	scheme := gnbScheme(t)
	gnb := gnbFixture("orphan-cell", "nvcr.io/nvidia/aerial:24.3")
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gnb). // no policy object at all
		WithStatusSubresource(gnb).Build()
	r := &GNodeBReconciler{Client: c, Scheme: scheme}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "orphan-cell", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("a not-yet-applied policy is transient, not a controller error; got %v", err)
	}
	if _, err := deploymentFor(t, r, "orphan-cell"); !apierrors.IsNotFound(err) {
		t.Fatalf("deployed while the referenced policy could not be evaluated (get err = %v)", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("no requeue (%+v); nothing watches RANSecurityPolicy, so this GNodeB would stall forever", res)
	}
	if res.RequeueAfter > 5*time.Minute {
		t.Errorf("requeue after %v is long enough to look like a stall", res.RequeueAfter)
	}

	got := &ranv1alpha1.GNodeB{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "orphan-cell", Namespace: "default"}, got); err != nil {
		t.Fatalf("get gnodeb: %v", err)
	}
	ready := findCondition(got.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != "SecurityPolicyNotFound" {
		t.Errorf("Ready condition must distinguish a missing policy from a violated one, got %+v", ready)
	}
}

// Deliberately-green sibling: the allowed image must still deploy. Without
// this, "refuse everything" passes both tests above.
func TestReconcile_AllowedRegistryStillDeploys(t *testing.T) {
	scheme := gnbScheme(t)
	gnb := gnbFixture("good-cell", "nvcr.io/nvidia/aerial/aerial-ran:24.3")
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policyFixture(t, "nvcr.io/nvidia"), gnb).
		WithStatusSubresource(gnb).Build()
	r := &GNodeBReconciler{Client: c, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "good-cell", Namespace: "default"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	d, gerr := deploymentFor(t, r, "good-cell")
	if gerr != nil {
		t.Fatalf("an allowed image must still be deployed; get err = %v", gerr)
	}
	if got := d.Spec.Template.Spec.Containers[0].Image; got != "nvcr.io/nvidia/aerial/aerial-ran:24.3" {
		t.Errorf("deployed image = %q", got)
	}

	gotGNB := &ranv1alpha1.GNodeB{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "good-cell", Namespace: "default"}, gotGNB); err != nil {
		t.Fatalf("get gnodeb: %v", err)
	}
	if gotGNB.Status.Phase == "Rejected" {
		t.Error("an allowed image was marked Rejected")
	}
}

// TestReconcile_NoPolicyRefIsUnchanged — a GNodeB with no SecurityPolicyRef is
// not governed by any policy, and this change must not start refusing it. The
// security controller reports the missing reference as its own Warning
// violation; that stays its job.
func TestReconcile_NoPolicyRefIsUnchanged(t *testing.T) {
	scheme := gnbScheme(t)
	gnb := gnbFixture("ungoverned-cell", "anything.example/whatever:1")
	gnb.Spec.SecurityPolicyRef = ""
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gnb).
		WithStatusSubresource(gnb).Build()
	r := &GNodeBReconciler{Client: c, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "ungoverned-cell", Namespace: "default"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, err := deploymentFor(t, r, "ungoverned-cell"); err != nil {
		t.Fatalf("a GNodeB with no policy reference must deploy as before; get err = %v", err)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

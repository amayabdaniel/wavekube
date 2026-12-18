package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

// These tests drive the real Reconcile, not desiredFronthaulPolicySpec. A table
// test over the spec builder proves the builder is right; it cannot prove the
// controller ever calls it with the GNodeBs' CIDRs, which is precisely what was
// missing before — the fields parsed, round-tripped through the CRD, and reached
// no NetworkPolicy.
func reconcileSecurity(t *testing.T, policy *ranv1alpha1.RANSecurityPolicy, gnbs ...ranv1alpha1.GNodeB) (*networkingv1.NetworkPolicy, *ranv1alpha1.RANSecurityPolicy) {
	t.Helper()
	scheme := secScheme(t)
	b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).WithStatusSubresource(policy)
	for i := range gnbs {
		g := gnbs[i]
		b = b.WithObjects(&g)
	}
	c := b.Build()

	r := &RANSecurityPolicyReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name + "-fronthaul-isolation"}, np); err != nil {
		t.Fatalf("get networkpolicy: %v", err)
	}
	got := &ranv1alpha1.RANSecurityPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: policy.Namespace, Name: policy.Name}, got); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	return np, got
}

func isolationPolicy() *ranv1alpha1.RANSecurityPolicy {
	return &ranv1alpha1.RANSecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pol", Namespace: "default"},
		Spec:       ranv1alpha1.RANSecurityPolicySpec{NetworkIsolation: true},
	}
}

func withPolicyRef(g ranv1alpha1.GNodeB) ranv1alpha1.GNodeB {
	g.Spec.SecurityPolicyRef = "pol"
	return g
}

func violationsFor(p *ranv1alpha1.RANSecurityPolicy, rule string) []ranv1alpha1.SecurityViolation {
	var out []ranv1alpha1.SecurityViolation
	for _, v := range p.Status.Violations {
		if v.Rule == rule {
			out = append(out, v)
		}
	}
	return out
}

func npCondition(p *ranv1alpha1.RANSecurityPolicy) *metav1.Condition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == "NetworkPolicyReconciled" {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func TestSecurityReconcile_FronthaulPeersComeFromGNodeBCIDRs(t *testing.T) {
	np, got := reconcileSecurity(t, isolationPolicy(),
		withPolicyRef(gnbWithCIDRs("cell-a", "10.10.0.0/24", "10.20.0.0/24")),
		withPolicyRef(gnbWithCIDRs("cell-b", "10.30.0.0/24", "")),
	)

	want := []string{"10.10.0.0/24", "10.20.0.0/24", "10.30.0.0/24"}
	if g := ingressPeerCIDRs(np.Spec, 44000); !reflect.DeepEqual(g, want) {
		t.Fatalf("NetworkPolicy ingress peers = %v, want %v (the declared CIDRs never reached the policy)", g, want)
	}
	if g := egressPeerCIDRs(np.Spec, 44000); !reflect.DeepEqual(g, want) {
		t.Fatalf("NetworkPolicy egress peers = %v, want %v", g, want)
	}
	if ingressAllowsPortFromAnySource(np.Spec, 44000) {
		t.Fatal("44000/UDP still open to all sources")
	}
	// The mode must be legible from status, not only from the NP's shape.
	cond := npCondition(got)
	if cond == nil {
		t.Fatal("no NetworkPolicyReconciled condition")
	}
	if !strings.Contains(cond.Message, "10.10.0.0/24") {
		t.Errorf("condition message does not name the peers it applied: %q", cond.Message)
	}
	if len(violationsFor(got, "NetworkCIDR")) != 0 {
		t.Errorf("valid CIDRs produced violations: %+v", violationsFor(got, "NetworkCIDR"))
	}
}

// The dangerous case end-to-end: a typo'd CIDR must not reach the cluster as
// allow-all, and the operator must be able to find out why their network stopped
// working from the policy's own status.
func TestSecurityReconcile_UnparseableCIDRDeniesAndIsReported(t *testing.T) {
	np, got := reconcileSecurity(t, isolationPolicy(),
		withPolicyRef(gnbWithCIDRs("cell-a", "10.10.0.0./24", "")),
	)

	if ingressAllowsPortFromAnySource(np.Spec, 44000) {
		t.Fatal("an unparseable CIDR widened the policy to all sources")
	}
	if peers := ingressPeerCIDRs(np.Spec, 44000); len(peers) != 0 {
		t.Fatalf("unparseable CIDR produced peers anyway: %v", peers)
	}
	vs := violationsFor(got, "NetworkCIDR")
	if len(vs) != 1 {
		t.Fatalf("want exactly 1 NetworkCIDR violation, got %d (%+v)", len(vs), vs)
	}
	if vs[0].Severity != "Critical" {
		t.Errorf("severity = %q, want Critical: the declared network is being dropped from the policy", vs[0].Severity)
	}
	if !strings.Contains(vs[0].Message, "midhaulCIDR") || !strings.Contains(vs[0].Message, "10.10.0.0./24") {
		t.Errorf("violation names neither the field nor the raw value: %q", vs[0].Message)
	}
	if vs[0].Timestamp == "" {
		t.Error("violation has no timestamp")
	}
	if got.Status.Compliant {
		t.Error("policy reports Compliant with a Critical violation outstanding")
	}
	if c := npCondition(got); c == nil || !strings.Contains(c.Message, "denied") {
		t.Errorf("status does not say the fronthaul was denied: %+v", c)
	}
}

// One bad field must not take its good sibling down with it.
func TestSecurityReconcile_OneBadCIDRKeepsTheGoodPeer(t *testing.T) {
	np, got := reconcileSecurity(t, isolationPolicy(),
		withPolicyRef(gnbWithCIDRs("cell-a", "garbage", "10.20.0.0/24")),
	)
	if g := ingressPeerCIDRs(np.Spec, 44000); !reflect.DeepEqual(g, []string{"10.20.0.0/24"}) {
		t.Fatalf("peers = %v, want only the parseable one", g)
	}
	if len(violationsFor(got, "NetworkCIDR")) != 1 {
		t.Fatalf("the bad field must still be reported: %+v", got.Status.Violations)
	}
}

// Deliberately green: the pre-existing behaviour for a namespace that declares no
// CIDR. If this goes red, upgrading the operator starts dropping fronthaul traffic.
func TestSecurityReconcile_NoDeclaredCIDRsStaysUnrestricted(t *testing.T) {
	np, got := reconcileSecurity(t, isolationPolicy(),
		withPolicyRef(gnbWithCIDRs("cell-a", "", "")),
	)
	if !ingressAllowsPortFromAnySource(np.Spec, 44000) {
		t.Fatal("a namespace with no declared CIDR had its fronthaul narrowed")
	}
	if len(np.Spec.Ingress) != 2 || len(np.Spec.Egress) != 2 {
		t.Fatalf("rule count changed: %d ingress / %d egress", len(np.Spec.Ingress), len(np.Spec.Egress))
	}
	if !got.Status.Compliant {
		t.Errorf("no violation expected, got %+v", got.Status.Violations)
	}
	if c := npCondition(got); c == nil || !strings.Contains(c.Message, "unrestricted") {
		t.Errorf("status does not disclose that the fronthaul is unrestricted: %+v", c)
	}
}

// 0.0.0.0/0 is a valid ipBlock that restricts nothing. It is honoured (explicit
// intent) and warned about, so it cannot look like a restriction in a review.
func TestSecurityReconcile_AllAddressesCIDRIsHonouredAndWarned(t *testing.T) {
	np, got := reconcileSecurity(t, isolationPolicy(),
		withPolicyRef(gnbWithCIDRs("cell-a", "0.0.0.0/0", "")),
	)
	if g := ingressPeerCIDRs(np.Spec, 44000); !reflect.DeepEqual(g, []string{"0.0.0.0/0"}) {
		t.Fatalf("peers = %v, want the declared 0.0.0.0/0", g)
	}
	vs := violationsFor(got, "NetworkCIDR")
	if len(vs) != 1 || vs[0].Severity != "Warning" {
		t.Fatalf("want 1 Warning violation for an all-addresses CIDR, got %+v", vs)
	}
}

// The gate: with networkIsolation off no NetworkPolicy is created, the CIDRs feed
// nothing, and a violation about them would be noise about a field with no effect.
func TestAuditGNodeB_CIDRViolationsOnlyWhenNetworkIsolationRequested(t *testing.T) {
	gnb := withPolicyRef(gnbWithCIDRs("cell-a", "garbage", ""))
	r := &RANSecurityPolicyReconciler{}

	off := &ranv1alpha1.RANSecurityPolicy{Spec: ranv1alpha1.RANSecurityPolicySpec{NetworkIsolation: false}}
	if v := r.auditGNodeB(&gnb, off); len(v) != 0 {
		t.Errorf("networkIsolation off: want no violation about an unread field, got %+v", v)
	}

	on := &ranv1alpha1.RANSecurityPolicy{Spec: ranv1alpha1.RANSecurityPolicySpec{NetworkIsolation: true}}
	if v := r.auditGNodeB(&gnb, on); len(v) != 1 || v[0].Rule != "NetworkCIDR" {
		t.Errorf("networkIsolation on: want 1 NetworkCIDR violation, got %+v", v)
	}
}

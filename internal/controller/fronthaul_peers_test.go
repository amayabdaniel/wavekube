package controller

import (
	"reflect"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

func gnbWithCIDRs(name, midhaul, backhaul string) ranv1alpha1.GNodeB {
	return ranv1alpha1.GNodeB{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: ranv1alpha1.GNodeBSpec{
			Network: ranv1alpha1.NetworkConfig{
				FronthaulInterface: "eth1",
				MidhaulCIDR:        midhaul,
				BackhaulCIDR:       backhaul,
			},
		},
	}
}

func TestCollectFronthaulPeers_Modes(t *testing.T) {
	cases := []struct {
		name      string
		gnbs      []ranv1alpha1.GNodeB
		wantMode  peerMode
		wantCIDRs []string
	}{
		{
			name:     "no GNodeBs at all",
			gnbs:     nil,
			wantMode: peerModeUnrestricted,
		},
		{
			name:     "GNodeBs that declare nothing",
			gnbs:     []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "", ""), gnbWithCIDRs("b", "", "")},
			wantMode: peerModeUnrestricted,
		},
		{
			// Whitespace-only is "not declared", not "declared and broken": an
			// operator who leaves the field blank in YAML can leave a space behind.
			name:     "whitespace-only is not a declaration",
			gnbs:     []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "   ", "\t")},
			wantMode: peerModeUnrestricted,
		},
		{
			name:      "one usable CIDR",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "10.10.0.0/24", "")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.10.0.0/24"},
		},
		{
			name:      "both fields of one GNodeB",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "10.10.0.0/24", "10.20.0.0/24")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.10.0.0/24", "10.20.0.0/24"},
		},
		{
			// Canonicalisation: a host address with a prefix means its network.
			name:      "host address is masked to its network",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "10.10.0.5/24", "")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.10.0.0/24"},
		},
		{
			// Two GNodeBs on the same midhaul must not produce two identical peers,
			// and the output order must not depend on the GNodeB order, or every
			// reconcile would report DriftCorrected.
			name: "duplicates are collapsed and the order is stable",
			gnbs: []ranv1alpha1.GNodeB{
				gnbWithCIDRs("b", "10.20.0.0/24", "10.10.0.0/24"),
				gnbWithCIDRs("a", "10.10.0.0/24", "10.20.0.0/24"),
			},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.10.0.0/24", "10.20.0.0/24"},
		},
		{
			name:      "trailing whitespace around a usable value",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", " 10.10.0.0/24\n", "")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.10.0.0/24"},
		},
		{
			name:      "IPv6 is carried through",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "fd00::/64", "")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"fd00::/64"},
		},
		{
			// THE case this enum exists for: declared, none usable. An empty peer
			// list must not be reachable from here, because an empty peer list in a
			// rule means "all sources".
			name:     "declared but every value unparseable",
			gnbs:     []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "not-a-cidr", "10.20.0.0/99")},
			wantMode: peerModeDenied,
		},
		{
			// A bare address is NOT guessed at as /32.
			name:     "bare address without a prefix is unparseable",
			gnbs:     []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "10.10.0.5", "")},
			wantMode: peerModeDenied,
		},
		{
			name:      "one bad value does not discard its good sibling",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "not-a-cidr", "10.20.0.0/24")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"10.20.0.0/24"},
		},
		{
			// 0.0.0.0/0 parses, so it is a legitimate peer that restricts nothing.
			// It stays (explicit operator intent) and is warned about by the audit.
			name:      "all-addresses CIDR is kept, not refused",
			gnbs:      []ranv1alpha1.GNodeB{gnbWithCIDRs("a", "0.0.0.0/0", "")},
			wantMode:  peerModeRestricted,
			wantCIDRs: []string{"0.0.0.0/0"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectFronthaulPeers(tc.gnbs)
			if got.Mode != tc.wantMode {
				t.Fatalf("mode = %v, want %v (cidrs %v)", got.Mode, tc.wantMode, got.CIDRs)
			}
			// Both-empty is a match: a nil slice and an empty one are the same
			// "no peers" here, and reflect.DeepEqual says they differ.
			bothEmpty := len(got.CIDRs) == 0 && len(tc.wantCIDRs) == 0
			if !bothEmpty && !reflect.DeepEqual(got.CIDRs, tc.wantCIDRs) {
				t.Fatalf("cidrs = %v, want %v", got.CIDRs, tc.wantCIDRs)
			}
		})
	}
}

// networkCIDRFields is a hand-written list, so a CIDR field added to NetworkConfig
// would be served by the CRD and read by nobody -- which is the exact defect this
// change fixes. Walk the struct instead of trusting the list.
func TestNetworkCIDRFields_CoversEveryCIDRFieldOnNetworkConfig(t *testing.T) {
	gnb := &ranv1alpha1.GNodeB{}
	covered := map[string]bool{}
	for _, f := range networkCIDRFields(gnb) {
		covered[f.Field] = true
	}

	typ := reflect.TypeOf(ranv1alpha1.NetworkConfig{})
	var found int
	for i := 0; i < typ.NumField(); i++ {
		sf := typ.Field(i)
		if !strings.HasSuffix(sf.Name, "CIDR") {
			continue
		}
		found++
		jsonName := strings.Split(sf.Tag.Get("json"), ",")[0]
		if !covered[jsonName] {
			t.Errorf("NetworkConfig.%s (json %q) is a CIDR field with no entry in networkCIDRFields: it would be served by the CRD and feed no NetworkPolicy peer", sf.Name, jsonName)
		}
	}
	if found == 0 {
		t.Fatal("walked NetworkConfig and found no *CIDR field — the walker, not the struct, is probably wrong")
	}
	if found != len(covered) {
		t.Errorf("networkCIDRFields lists %d fields but NetworkConfig has %d *CIDR fields — a stale entry names a field that no longer exists", len(covered), found)
	}
}

// ingressAllowsPortFromAnySource is the predicate the deny mode exists to make
// false. A rule with the port and no `from` is the allow-all shape.
func ingressAllowsPortFromAnySource(spec networkingv1.NetworkPolicySpec, port int32) bool {
	for _, rule := range spec.Ingress {
		for _, p := range rule.Ports {
			if p.Port != nil && int32(p.Port.IntValue()) == port && len(rule.From) == 0 {
				return true
			}
		}
	}
	return false
}

func ingressPeerCIDRs(spec networkingv1.NetworkPolicySpec, port int32) []string {
	var out []string
	for _, rule := range spec.Ingress {
		for _, p := range rule.Ports {
			if p.Port == nil || int32(p.Port.IntValue()) != port {
				continue
			}
			for _, from := range rule.From {
				if from.IPBlock != nil {
					out = append(out, from.IPBlock.CIDR)
				}
			}
		}
	}
	return out
}

func egressPeerCIDRs(spec networkingv1.NetworkPolicySpec, port int32) []string {
	var out []string
	for _, rule := range spec.Egress {
		for _, p := range rule.Ports {
			if p.Port == nil || int32(p.Port.IntValue()) != port {
				continue
			}
			for _, to := range rule.To {
				if to.IPBlock != nil {
					out = append(out, to.IPBlock.CIDR)
				}
			}
		}
	}
	return out
}

func TestDesiredFronthaulPolicySpec_RestrictedNarrowsBothDirections(t *testing.T) {
	peers := fronthaulPeers{Mode: peerModeRestricted, CIDRs: []string{"10.10.0.0/24", "10.20.0.0/24"}}
	spec := desiredFronthaulPolicySpec(peers)

	if ingressAllowsPortFromAnySource(spec, 44000) {
		t.Fatal("44000/UDP is still reachable from every source despite declared CIDRs")
	}
	if got := ingressPeerCIDRs(spec, 44000); !reflect.DeepEqual(got, peers.CIDRs) {
		t.Fatalf("ingress peers = %v, want %v", got, peers.CIDRs)
	}
	// Egress matters as much as ingress: a compromised gNodeB pod reaching an
	// arbitrary host on the fronthaul port is the exfiltration half.
	if got := egressPeerCIDRs(spec, 44000); !reflect.DeepEqual(got, peers.CIDRs) {
		t.Fatalf("egress peers = %v, want %v", got, peers.CIDRs)
	}
	// Each CIDR is its own peer: peer fields are ANDed, peers are ORed.
	for _, rule := range spec.Ingress {
		if len(rule.From) > 0 && len(rule.From) != len(peers.CIDRs) {
			t.Fatalf("want one peer per CIDR, got %d peers for %d CIDRs", len(rule.From), len(peers.CIDRs))
		}
	}
	// The unrelated rules must survive untouched.
	if ingressAllowsPortFromAnySource(spec, 9090) == false {
		t.Error("metrics ingress on 9090 was changed by the fronthaul peer wiring")
	}
	if len(spec.PodSelector.MatchLabels) == 0 {
		t.Error("pod selector lost — the policy would apply to every pod in the namespace")
	}
}

// The invariant the whole change turns on: "declared and unusable" must never be
// the widest policy. If this test ever passes while reporting allow-all, the
// three-state enum has collapsed back into a bare emptiness check.
func TestDesiredFronthaulPolicySpec_DeniedNeverWidensToAllSources(t *testing.T) {
	spec := desiredFronthaulPolicySpec(fronthaulPeers{Mode: peerModeDenied})

	if ingressAllowsPortFromAnySource(spec, 44000) {
		t.Fatal("deny mode produced an allow-all rule on 44000/UDP — the exact failure the mode exists to prevent")
	}
	for _, rule := range spec.Ingress {
		for _, p := range rule.Ports {
			if p.Port != nil && p.Port.IntValue() == 44000 {
				t.Fatalf("deny mode still carries a 44000 ingress rule: %+v", rule)
			}
		}
	}
	for _, rule := range spec.Egress {
		for _, p := range rule.Ports {
			if p.Port != nil && p.Port.IntValue() == 44000 {
				t.Fatalf("deny mode still carries a 44000 egress rule: %+v", rule)
			}
		}
	}
	// DNS egress survives: denying name resolution would turn a fronthaul
	// misconfiguration into a total outage of the pod, including its ability to
	// report why it is unhealthy.
	var dns bool
	for _, rule := range spec.Egress {
		for _, p := range rule.Ports {
			if p.Port != nil && p.Port.IntValue() == 53 {
				dns = true
			}
		}
	}
	if !dns {
		t.Error("deny mode dropped DNS egress as well")
	}
}

// The deliberately-green sibling. A cluster that declares no CIDR keeps exactly
// the policy it had before this change; if this test goes red, the change is not
// backward compatible and would start dropping live eCPRI traffic on upgrade.
func TestDesiredFronthaulPolicySpec_UnrestrictedKeepsThePreExistingShape(t *testing.T) {
	spec := desiredFronthaulPolicySpec(fronthaulPeers{Mode: peerModeUnrestricted})

	if len(spec.Ingress) != 2 || len(spec.Egress) != 2 {
		t.Fatalf("want 2 ingress / 2 egress rules as before, got %d / %d", len(spec.Ingress), len(spec.Egress))
	}
	if spec.Ingress[0].Ports[0].Port.IntValue() != 44000 {
		t.Errorf("rule order changed: ingress[0] is no longer the eCPRI rule (%+v)", spec.Ingress[0])
	}
	if spec.Egress[0].Ports[0].Port.IntValue() != 53 {
		t.Errorf("rule order changed: egress[0] is no longer the DNS rule (%+v)", spec.Egress[0])
	}
	if !ingressAllowsPortFromAnySource(spec, 44000) {
		t.Error("unrestricted mode narrowed 44000/UDP — an upgrade would drop fronthaul traffic from an O-RU that never declared a CIDR")
	}
	for _, rule := range spec.Ingress {
		if len(rule.From) != 0 {
			t.Errorf("unrestricted mode emitted peers: %+v", rule.From)
		}
	}
}

func TestFronthaulPeers_DescribeNamesTheConsequence(t *testing.T) {
	cases := map[peerMode]string{
		peerModeUnrestricted: "all sources",
		peerModeDenied:       "denied",
		peerModeRestricted:   "10.10.0.0/24",
	}
	for mode, want := range cases {
		got := fronthaulPeers{Mode: mode, CIDRs: []string{"10.10.0.0/24"}}.Describe()
		if !strings.Contains(got, want) {
			t.Errorf("Describe() for %v = %q, missing %q", mode, got, want)
		}
	}
	// A status message that says only "unrestricted" tells an operator a mode name,
	// not what it costs them.
	if d := (fronthaulPeers{Mode: peerModeUnrestricted}).Describe(); !strings.Contains(d, "44000/UDP") {
		t.Errorf("unrestricted description does not name the port it leaves open: %q", d)
	}
}

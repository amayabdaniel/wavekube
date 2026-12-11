package controller

import (
	"fmt"
	"net"
	"sort"
	"strings"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

// peerMode is the state the isolation NetworkPolicy's fronthaul rules are built
// in. It is an explicit three-state enum rather than "do we have a peer list?"
// because the two empty cases must not produce the same NetworkPolicy.
//
// In NetworkPolicy semantics a rule with ports but no `from`/`to` matches ALL
// sources/destinations on those ports. So if "the operator declared no CIDR" and
// "the operator declared CIDRs and none of them parsed" both resolved to an empty
// peer list, the second would silently become allow-all: the operator asked for a
// restriction, mistyped it, and got the widest policy the API can express, with
// the NetworkPolicy itself looking deliberate. The deny state exists to make that
// outcome impossible.
type peerMode int

const (
	// peerModeUnrestricted — no GNodeB in the namespace declares a midhaul or
	// backhaul CIDR. The fronthaul rules carry ports only, which is exactly the
	// behaviour before this file existed. It stays the default so that enabling
	// networkIsolation on a cluster that never declared CIDRs cannot start
	// dropping eCPRI from an external or hostNetwork O-RU.
	peerModeUnrestricted peerMode = iota

	// peerModeRestricted — at least one declared CIDR parsed. Fronthaul ingress
	// and egress are narrowed to those ipBlocks.
	peerModeRestricted

	// peerModeDenied — CIDRs were declared and none of them parsed. The fronthaul
	// rules are omitted entirely, so 44000/UDP is denied instead of opened to
	// everyone. This breaks loudly, which is the point: the operator's declared
	// intent was a restriction, and a visible outage is recoverable where a silent
	// allow-all is not.
	peerModeDenied
)

func (m peerMode) String() string {
	switch m {
	case peerModeRestricted:
		return "restricted"
	case peerModeDenied:
		return "denied"
	default:
		return "unrestricted"
	}
}

// fronthaulPeers is the resolved peer set for one namespace's isolation policy.
// CIDRs is canonical, deduplicated and sorted so that two reconciles over the
// same GNodeBs produce byte-identical specs — otherwise CreateOrUpdate would
// report DriftCorrected on every pass purely from map/slice ordering.
type fronthaulPeers struct {
	Mode  peerMode
	CIDRs []string
}

// cidrField names one declared CIDR on one GNodeB, so a diagnostic can say which
// field of which object was wrong instead of only quoting the bad value.
type cidrField struct {
	GNodeB string
	Field  string
	Raw    string
}

// networkCIDRFields lists the GNodeB spec fields that feed ipBlock peers. Adding
// a CIDR field to NetworkConfig without adding it here leaves the new field inert
// in exactly the way midhaulCIDR/backhaulCIDR were inert before this change, which
// is why TestNetworkCIDRFields_CoversEveryCIDRFieldOnNetworkConfig walks the struct.
func networkCIDRFields(gnb *ranv1alpha1.GNodeB) []cidrField {
	return []cidrField{
		{GNodeB: gnb.Name, Field: "midhaulCIDR", Raw: gnb.Spec.Network.MidhaulCIDR},
		{GNodeB: gnb.Name, Field: "backhaulCIDR", Raw: gnb.Spec.Network.BackhaulCIDR},
	}
}

// normalizeCIDR parses a declared CIDR and returns it in the canonical masked
// form that an ipBlock means.
//
// net.ParseCIDR masks the address, so a host address written with a prefix
// ("10.10.0.5/24") normalizes to its network ("10.10.0.0/24"). That is the same
// address set the operator wrote — the prefix length is theirs — and normalizing
// is what makes deduplication across GNodeBs work at all. A bare address with no
// prefix ("10.10.0.5") does NOT parse, and is reported rather than guessed at: a
// missing prefix could mean /32 or a typo'd /24, and picking one silently would be
// inventing the operator's intent.
func normalizeCIDR(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty value")
	}
	_, network, err := net.ParseCIDR(s)
	if err != nil {
		return "", err
	}
	return network.String(), nil
}

// isAllAddresses reports whether a canonical CIDR covers every address of its
// family. Such a value parses, so it reaches the policy as a legitimate ipBlock —
// and restricts nothing. It is the operator's explicit choice, so it is allowed
// through and reported as a Warning rather than refused.
func isAllAddresses(canonical string) bool {
	return canonical == "0.0.0.0/0" || canonical == "::/0"
}

// collectFronthaulPeers resolves the peer set for every GNodeB in the namespace.
//
// It reads ALL GNodeBs in the namespace rather than only those whose
// securityPolicyRef names this policy, because the NetworkPolicy it feeds selects
// pods by `app.kubernetes.io/name=gnodeb` with no per-policy label — the peer set
// has to cover every pod the policy will actually apply to, or a GNodeB that never
// referenced the policy would still be governed by it while its own fronthaul CIDR
// was left out of the allowed peers.
func collectFronthaulPeers(gnbs []ranv1alpha1.GNodeB) fronthaulPeers {
	seen := map[string]struct{}{}
	var out []string
	declared := false

	for i := range gnbs {
		for _, f := range networkCIDRFields(&gnbs[i]) {
			if strings.TrimSpace(f.Raw) == "" {
				continue
			}
			declared = true
			canonical, err := normalizeCIDR(f.Raw)
			if err != nil {
				// Reported as a violation by auditGNodeB; dropped here so one bad
				// value cannot make the whole policy unparseable at the API server.
				continue
			}
			if _, dup := seen[canonical]; dup {
				continue
			}
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}
	sort.Strings(out)

	switch {
	case len(out) > 0:
		return fronthaulPeers{Mode: peerModeRestricted, CIDRs: out}
	case declared:
		return fronthaulPeers{Mode: peerModeDenied}
	default:
		return fronthaulPeers{Mode: peerModeUnrestricted}
	}
}

// Describe is the operator-facing sentence for a status condition. It names the
// mode AND its consequence, because "unrestricted" on its own reads like a default
// rather than like "any source may reach the fronthaul port".
func (p fronthaulPeers) Describe() string {
	switch p.Mode {
	case peerModeRestricted:
		return "fronthaul peers restricted to " + strings.Join(p.CIDRs, ", ")
	case peerModeDenied:
		return "fronthaul rules omitted: every declared midhaul/backhaul CIDR was unparseable, so 44000/UDP is denied rather than opened to all sources"
	default:
		return "fronthaul peers unrestricted: no GNodeB declares a midhaul or backhaul CIDR, so 44000/UDP accepts all sources"
	}
}

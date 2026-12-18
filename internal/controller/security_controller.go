package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

type RANSecurityPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=ran.wavekube.io,resources=ransecuritypolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ran.wavekube.io,resources=ransecuritypolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete

func (r *RANSecurityPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	policy := &ranv1alpha1.RANSecurityPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("Reconciling RANSecurityPolicy", "name", policy.Name)

	var violations []ranv1alpha1.SecurityViolation

	// Audit all GNodeBs in this namespace against the policy
	gnbList := &ranv1alpha1.GNodeBList{}
	if err := r.List(ctx, gnbList, client.InNamespace(req.Namespace)); err != nil {
		return ctrl.Result{}, err
	}

	for _, gnb := range gnbList.Items {
		v := r.auditGNodeB(&gnb, policy)
		violations = append(violations, v...)
	}

	// The isolation NetworkPolicy's fronthaul peers are derived from the GNodeBs'
	// declared midhaul/backhaul CIDRs. Resolved once here, from the same list the
	// audit just walked, so the policy that gets applied and the violations that get
	// reported describe the same set of objects.
	peers := collectFronthaulPeers(gnbList.Items)

	// Reconcile the requested enforcement controls, collecting failures so status
	// reflects whether they were ACTUALLY applied — not just that we tried.
	var enforceErrs []string
	if policy.Spec.NetworkIsolation {
		op, err := r.reconcileNetworkPolicies(ctx, policy, peers)
		if err != nil {
			logger.Error(err, "Failed to reconcile network policies")
			enforceErrs = append(enforceErrs, "network isolation: "+err.Error())
		} else {
			// Surface what happened so a drift correction is visible, not silent —
			// someone edited the NetworkPolicy for a reason and should see it was reverted.
			reason, npMsg := "InSync", "NetworkPolicy matches the required isolation spec"
			switch op {
			case controllerutil.OperationResultCreated:
				reason, npMsg = "Created", "Created the isolation NetworkPolicy"
			case controllerutil.OperationResultUpdated:
				reason, npMsg = "DriftCorrected", "Reverted out-of-band changes to the isolation NetworkPolicy"
				logger.Info("corrected NetworkPolicy drift", "policy", policy.Name)
			}
			// The peer mode rides on this condition because the NetworkPolicy alone
			// cannot tell an operator WHY it looks the way it does: an absent `from`
			// list and an omitted rule are both silences, and only one of them means
			// "your CIDRs did not parse".
			setCondition(&policy.Status.Conditions, metav1.Condition{
				Type:               "NetworkPolicyReconciled",
				Status:             metav1.ConditionTrue,
				Reason:             reason,
				Message:            npMsg + " — " + peers.Describe(),
				LastTransitionTime: metav1.Now(),
			})
		}
	}

	// Reconcile the Falco rules ConfigMap by CONTENT, correcting drift like the NP path.
	if policy.Spec.RuntimeMonitoring {
		op, err := r.reconcileFalcoRules(ctx, policy)
		if err != nil {
			logger.Error(err, "Failed to reconcile Falco rules")
			enforceErrs = append(enforceErrs, "runtime monitoring: "+err.Error())
		} else {
			// Surface a drift correction so a weakened ruleset that was reverted is
			// visible, not silent — the same contract as NetworkPolicyReconciled.
			reason, fMsg := "InSync", "Falco rules match the required ruleset"
			switch op {
			case controllerutil.OperationResultCreated:
				reason, fMsg = "Created", "Created the Falco rules ConfigMap"
			case controllerutil.OperationResultUpdated:
				reason, fMsg = "DriftCorrected", "Reverted out-of-band changes to the Falco rules ConfigMap"
				logger.Info("corrected Falco rules drift", "policy", policy.Name)
			}
			setCondition(&policy.Status.Conditions, metav1.Condition{
				Type:               "FalcoRulesReconciled",
				Status:             metav1.ConditionTrue,
				Reason:             reason,
				Message:            fMsg,
				LastTransitionTime: metav1.Now(),
			})
		}
	}

	// Controls the operator asked for that this controller has no implementation
	// for. A permanent gap, not a transient failure — see unenforceableControls.
	unenforceable := unenforceableControls(policy.Spec)

	// Update status. Compliance can only be asserted over controls that were
	// actually evaluated: with an unenforceable control requested, the audit has no
	// basis to claim the policy is satisfied, so it must not claim it.
	policy.Status.Compliant = len(violations) == 0 && len(unenforceable) == 0
	policy.Status.Violations = violations
	setCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               "Audited",
		Status:             metav1.ConditionTrue,
		Reason:             "AuditComplete",
		Message:            fmt.Sprintf("Audited %d GNodeBs, found %d violations", len(gnbList.Items), len(violations)),
		LastTransitionTime: metav1.Now(),
	})

	// Enforced reflects whether the requested controls were actually applied.
	// A security policy that reports compliant/audited while its NetworkPolicy or
	// Falco rules failed to apply is the dangerous case — surface it.
	// A control this controller cannot enforce at all is the same lie told more
	// quietly, so it lands in the same condition rather than passing as applied.
	problems := append([]string(nil), enforceErrs...)
	if len(unenforceable) > 0 {
		problems = append(problems, "no implementation for: "+strings.Join(unenforceable, ", "))
	}
	enforced := len(problems) == 0
	enforcedStatus := metav1.ConditionTrue
	reason, msg := "ControlsApplied", "Requested security controls applied"
	if !enforced {
		enforcedStatus = metav1.ConditionFalse
		// An apply failure is the more urgent of the two and is retryable, so it
		// names the reason when both are present.
		reason = "ControlsUnimplemented"
		if len(enforceErrs) > 0 {
			reason = "EnforcementFailed"
		}
		msg = "Enforcement incomplete: " + strings.Join(problems, "; ")
	}
	setCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               "Enforced",
		Status:             enforcedStatus,
		Reason:             reason,
		Message:            msg,
		LastTransitionTime: metav1.Now(),
	})

	if err := r.Status().Update(ctx, policy); err != nil {
		return ctrl.Result{}, err
	}

	// A control that failed to APPLY is retryable: fail closed and requeue with
	// backoff rather than sitting green for 60s. A control with no implementation is
	// not retryable — no amount of backoff produces one — so it is reported in
	// status and left to the normal re-audit cadence instead of hot-looping.
	if len(enforceErrs) > 0 {
		return ctrl.Result{}, fmt.Errorf("enforcement incomplete: %s", strings.Join(enforceErrs, "; "))
	}

	// Re-audit every 60 seconds
	return ctrl.Result{RequeueAfter: 60e9}, nil
}

func (r *RANSecurityPolicyReconciler) auditGNodeB(gnb *ranv1alpha1.GNodeB, policy *ranv1alpha1.RANSecurityPolicy) []ranv1alpha1.SecurityViolation {
	var violations []ranv1alpha1.SecurityViolation

	// One detection instant for every violation this audit produces, in the RFC3339
	// form Kubernetes uses for string timestamps. SecurityViolation.Timestamp was
	// declared and served in the CRD (kubectl explain documents it) but no code set it,
	// so every violation reached operators with an empty timestamp -- undateable and
	// unsortable. The controller builds each violation synchronously here, so the audit
	// time is known without any external source; this is a dropped write, not a deferred
	// field like GPUStatus/Metrics (which need DCGM/KPM telemetry that does not exist yet).
	detectedAt := time.Now().UTC().Format(time.RFC3339)

	// Check image against allowed registries. Shares imageFromAllowedRegistry
	// with the GNodeB controller: this site used strings.HasPrefix and that one
	// used a manual slice compare, so the two disagreed about what "allowed"
	// meant. Both were prefix matches that ignored the path boundary, which let
	// "nvcr.io" admit "nvcr.io.attacker.example/..." -- see the helper.
	if len(policy.Spec.AllowedRegistries) > 0 {
		if !imageFromAllowedRegistry(gnb.Spec.Image, policy.Spec.AllowedRegistries) {
			violations = append(violations, ranv1alpha1.SecurityViolation{
				GNodeBName: gnb.Name,
				Rule:       "AllowedRegistries",
				Severity:   "Critical",
				Message:    fmt.Sprintf("Image %q not from allowed registry", gnb.Spec.Image),
				Timestamp:  detectedAt,
			})
		}
	}

	// Check if security policy is referenced
	if gnb.Spec.SecurityPolicyRef == "" {
		violations = append(violations, ranv1alpha1.SecurityViolation{
			GNodeBName: gnb.Name,
			Rule:       "SecurityPolicyRef",
			Severity:   "Warning",
			Message:    "GNodeB has no security policy reference",
			Timestamp:  detectedAt,
		})
	}

	// midhaulCIDR / backhaulCIDR became load-bearing when reconcileNetworkPolicies
	// started turning them into ipBlock peers. A value that does not parse is
	// therefore no longer cosmetic: collectFronthaulPeers drops it, and dropping it
	// narrows the policy -- so the only place an operator can learn their CIDR was
	// discarded is here.
	//
	// Gated on NetworkIsolation deliberately. Without it no NetworkPolicy is
	// created, the CIDRs feed nothing, and reporting a violation against a value
	// with no effect would be noise. The gate is also why this check is in the
	// audit rather than in a webhook: it fires exactly when the field is read.
	if policy.Spec.NetworkIsolation {
		for _, f := range networkCIDRFields(gnb) {
			if strings.TrimSpace(f.Raw) == "" {
				continue
			}
			canonical, err := normalizeCIDR(f.Raw)
			if err != nil {
				violations = append(violations, ranv1alpha1.SecurityViolation{
					GNodeBName: gnb.Name,
					Rule:       "NetworkCIDR",
					Severity:   "Critical",
					Message: fmt.Sprintf("%s %q is not a valid CIDR (%v); it is excluded from the fronthaul NetworkPolicy peers, so traffic from that network is denied",
						f.Field, f.Raw, err),
					Timestamp: detectedAt,
				})
				continue
			}
			if isAllAddresses(canonical) {
				violations = append(violations, ranv1alpha1.SecurityViolation{
					GNodeBName: gnb.Name,
					Rule:       "NetworkCIDR",
					Severity:   "Warning",
					Message: fmt.Sprintf("%s %q covers every address, so the fronthaul NetworkPolicy restricts nothing on 44000/UDP",
						f.Field, f.Raw),
					Timestamp: detectedAt,
				})
			}
		}
	}

	return violations
}

// unenforceableControls returns the controls a policy requests that this
// controller has no implementation for. Requesting one is not an operator error,
// it is a gap here — but it must never be reported as applied: an operator who
// sets seccompProfile, reads back Enforced=True/ControlsApplied and concludes a
// seccomp profile is in force has been told something untrue by this code.
//
// Unlike a failure to apply, a missing implementation is permanent, so callers
// report it WITHOUT returning an error; requeueing with backoff cannot close a
// gap that only new code closes.
//
// Every field of RANSecurityPolicySpec must be either implemented by this
// controller or listed here. TestRANSecurityPolicySpec_EveryFieldIsClassified
// fails if a new field is neither.
func unenforceableControls(spec ranv1alpha1.RANSecurityPolicySpec) []string {
	var out []string
	if spec.ImageScanningEnabled {
		out = append(out, "imageScanningEnabled")
	}
	// A CVSS ceiling is unenforceable at EVERY value, 0 included: there is no
	// scanner here to compare a score against. The predicate used to be
	// `spec.MaxCVSSScore > 0`, which excluded exactly one value — 0, the
	// strictest ceiling an operator can ask for ("admit nothing carrying a
	// scored vulnerability") — so the tightest setting the API accepts was the
	// one setting this list could not see, and a policy carrying it read back as
	// fully applied. The fix is the field's TYPE, not a wider comparison:
	// *float64 separates "no ceiling requested" (nil) from "a ceiling of 0"
	// (non-nil), which `>= 0` could not, since it would have made every
	// zero-valued struct request a ceiling. In a live cluster the CRD default
	// fills 7.0, so this fires for every policy that reaches the API server —
	// accurate, because this controller enforces networkIsolation and
	// runtimeMonitoring and nothing else.
	if spec.MaxCVSSScore != nil {
		out = append(out, "maxCVSSScore")
	}
	if spec.SeccompProfile != "" {
		out = append(out, "seccompProfile")
	}
	if spec.EncryptFronthaul {
		out = append(out, "encryptFronthaul")
	}
	return out
}

// desiredFronthaulPolicySpec is the single source of truth for the isolation
// NetworkPolicy. Both create and drift-correction reconcile against it, so an NP
// that was edited to be more permissive is restored, not just recreated when
// deleted.
//
// The fronthaul rules take their peers from the GNodeBs' declared midhaul/backhaul
// CIDRs (see collectFronthaulPeers). Before that wiring existed, these rules
// carried ports with no `from`/`to`, which in NetworkPolicy semantics means every
// source and destination -- the CR declared the CIDRs, the CRD served them, and
// nothing read them. The metrics-ingress and DNS-egress rules are independent of
// the peer set and are identical in all three modes.
func desiredFronthaulPolicySpec(peers fronthaulPeers) networkingv1.NetworkPolicySpec {
	fronthaulPort := intstr.FromInt(44000) // eCPRI default port
	proto := corev1.ProtocolUDP
	ecpriPorts := []networkingv1.NetworkPolicyPort{{Port: &fronthaulPort, Protocol: &proto}}

	metricsIngress := networkingv1.NetworkPolicyIngressRule{
		Ports: []networkingv1.NetworkPolicyPort{{Port: &intstr.IntOrString{Type: intstr.Int, IntVal: 9090}, Protocol: protocolPtr(corev1.ProtocolTCP)}},
	}
	dnsEgress := networkingv1.NetworkPolicyEgressRule{
		Ports: []networkingv1.NetworkPolicyPort{{Port: &intstr.IntOrString{Type: intstr.Int, IntVal: 53}, Protocol: protocolPtr(corev1.ProtocolUDP)}},
	}

	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{
			MatchLabels: map[string]string{"app.kubernetes.io/name": "gnodeb"},
		},
		PolicyTypes: []networkingv1.PolicyType{
			networkingv1.PolicyTypeIngress,
			networkingv1.PolicyTypeEgress,
		},
	}

	switch peers.Mode {
	case peerModeDenied:
		// Declared and unusable. Omitting the rules denies 44000/UDP; emitting them
		// with an empty peer list would ALLOW every source, which is the opposite of
		// what the operator asked for and indistinguishable from a deliberate choice
		// when read back with kubectl.
		spec.Ingress = []networkingv1.NetworkPolicyIngressRule{metricsIngress}
		spec.Egress = []networkingv1.NetworkPolicyEgressRule{dnsEgress}
	case peerModeRestricted:
		blocks := ipBlockPeers(peers.CIDRs)
		spec.Ingress = []networkingv1.NetworkPolicyIngressRule{
			{Ports: ecpriPorts, From: blocks}, // fronthaul eCPRI, declared peers only
			metricsIngress,
		}
		spec.Egress = []networkingv1.NetworkPolicyEgressRule{
			dnsEgress,
			{Ports: ecpriPorts, To: blocks}, // fronthaul eCPRI egress, declared peers only
		}
	default:
		spec.Ingress = []networkingv1.NetworkPolicyIngressRule{
			{Ports: ecpriPorts}, // fronthaul eCPRI, all sources (no CIDR declared)
			metricsIngress,
		}
		spec.Egress = []networkingv1.NetworkPolicyEgressRule{
			dnsEgress,
			{Ports: ecpriPorts}, // fronthaul eCPRI egress, all destinations
		}
	}
	return spec
}

// ipBlockPeers builds one peer per CIDR. Each peer is its own NetworkPolicyPeer:
// the fields of a single peer are ANDed, so folding several CIDRs into one object
// is not expressible, while separate peers in the list are ORed, which is what
// "any of these networks" means.
func ipBlockPeers(cidrs []string) []networkingv1.NetworkPolicyPeer {
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
	for _, c := range cidrs {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{CIDR: c},
		})
	}
	return peers
}

// reconcileNetworkPolicies enforces the isolation NetworkPolicy by reconciling
// its SPEC, not merely its existence. It returns the operation performed so the
// caller can surface a drift correction (an NP widened out-of-band is reverted).
func (r *RANSecurityPolicyReconciler) reconcileNetworkPolicies(ctx context.Context, policy *ranv1alpha1.RANSecurityPolicy, peers fronthaulPeers) (controllerutil.OperationResult, error) {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policy.Name + "-fronthaul-isolation",
			Namespace: policy.Namespace,
		},
	}
	return controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		if np.Labels == nil {
			np.Labels = map[string]string{}
		}
		np.Labels["app.kubernetes.io/managed-by"] = "wavekube"
		np.Labels["ran.wavekube.io/policy"] = policy.Name
		// Restore the required spec — this is what reverts any out-of-band widening.
		np.Spec = desiredFronthaulPolicySpec(peers)
		return ctrl.SetControllerReference(policy, np, r.Scheme)
	})
}

// desiredFalcoRules is the single source of truth for the Falco ruleset, mirroring
// desiredFronthaulPolicySpec. reconcileFalcoRules reconciles the ConfigMap's content
// against it, so a rule weakened or dropped out-of-band is restored to this set.
func desiredFalcoRules() string {
	return `- rule: Unauthorized GPU Memory Access in RAN
  desc: Detect unauthorized access to GPU device files from non-RAN containers
  condition: >
    open_write and container and
    fd.name startswith /dev/nvidia and
    not k8s.pod.label.app.kubernetes.io/managed-by = "wavekube"
  output: >
    Unauthorized GPU access in non-wavekube container
    (user=%user.name command=%proc.cmdline container=%container.name gpu_device=%fd.name)
  priority: CRITICAL

- rule: RAN Config Tampering
  desc: Detect modification of RAN configuration files at runtime
  condition: >
    open_write and container and
    k8s.pod.label.app.kubernetes.io/name = "gnodeb" and
    (fd.name contains "cuPHY" or fd.name contains "cuMAC" or fd.name contains "aerial")
  output: >
    RAN configuration modified at runtime
    (user=%user.name file=%fd.name container=%container.name)
  priority: WARNING

- rule: Unexpected Network Connection from RAN Pod
  desc: Detect outbound connections from RAN pods to unexpected destinations
  condition: >
    outbound and container and
    k8s.pod.label.app.kubernetes.io/name = "gnodeb" and
    not fd.sport in (44000, 9090, 53)
  output: >
    Unexpected outbound connection from RAN pod
    (command=%proc.cmdline connection=%fd.name container=%container.name)
  priority: WARNING

- rule: Shell Spawned in RAN Container
  desc: Detect interactive shell access to RAN containers
  condition: >
    spawned_process and container and
    k8s.pod.label.app.kubernetes.io/managed-by = "wavekube" and
    proc.name in (bash, sh, zsh, dash)
  output: >
    Shell spawned in wavekube-managed container
    (user=%user.name shell=%proc.name container=%container.name)
  priority: CRITICAL
`
}

// reconcileFalcoRules reconciles the Falco rules ConfigMap against desiredFalcoRules
// by its CONTENT, not merely its existence — like reconcileNetworkPolicies. A rules
// ConfigMap edited out-of-band to weaken or drop a rule is restored to the required
// set, and the operation is returned so the caller can surface a drift correction.
// CreateOrUpdate also surfaces a non-NotFound read error (fail closed) instead of
// reporting the control applied on a read that never completed.
func (r *RANSecurityPolicyReconciler) reconcileFalcoRules(ctx context.Context, policy *ranv1alpha1.RANSecurityPolicy) (controllerutil.OperationResult, error) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policy.Name + "-falco-rules",
			Namespace: policy.Namespace,
		},
	}
	return controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels["app.kubernetes.io/managed-by"] = "wavekube"
		cm.Labels["falco.org/rules"] = "true"
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		// Restore the required ruleset — this reverts any out-of-band weakening.
		cm.Data["wavekube_rules.yaml"] = desiredFalcoRules()
		return ctrl.SetControllerReference(policy, cm, r.Scheme)
	})
}

func protocolPtr(p corev1.Protocol) *corev1.Protocol { return &p }

func (r *RANSecurityPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&ranv1alpha1.RANSecurityPolicy{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}

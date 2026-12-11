package controller

import (
	"context"
	goerrors "errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ranv1alpha1 "github.com/amayabdaniel/wavekube/api/v1alpha1"
)

// policyRetryInterval is how long to wait before re-evaluating a GNodeB whose
// referenced RANSecurityPolicy does not exist yet. Nothing in this controller
// watches RANSecurityPolicy, so without a requeue a GNodeB applied before its
// policy would stall indefinitely.
const policyRetryInterval = 30 * time.Second

// GNodeBReconciler reconciles a GNodeB object.
type GNodeBReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=ran.wavekube.io,resources=gnodebs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ran.wavekube.io,resources=gnodebs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ran.wavekube.io,resources=gnodebs/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps,verbs=get;list;watch;create;update;patch;delete

func (r *GNodeBReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the GNodeB instance
	gnb := &ranv1alpha1.GNodeB{}
	if err := r.Get(ctx, req.NamespacedName, gnb); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("GNodeB resource not found, likely deleted")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("Reconciling GNodeB", "name", gnb.Name, "band", gnb.Spec.PHYConfig.Band)

	// Update phase to Initializing if Pending
	if gnb.Status.Phase == "" || gnb.Status.Phase == "Pending" {
		gnb.Status.Phase = "Initializing"
		if err := r.Status().Update(ctx, gnb); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Security policy BEFORE the workload, not after.
	//
	// This block used to sit below reconcileDeployment and reconcileService, and
	// its only action on failure was logger.Error. So an image from a registry
	// the operator's RANSecurityPolicy did not allow was deployed first and
	// complained about second: by the time the check ran, the Deployment existed
	// and the pod was being scheduled. checkSecurityPolicy itself was correct and
	// had a passing unit test; what was missing was any consumer acting on its
	// answer. docs/SECURITY_REVIEW_2026-09.md 5 recorded it as "log-only and
	// non-blocking -- a disallowed-registry image is still deployed".
	//
	// A violation and a failure to EVALUATE the policy are handled differently on
	// purpose:
	//
	//   - Violation: the spec is refused. No workload is created or updated, the
	//     phase and the Ready condition say why, and the reconcile does NOT
	//     requeue -- retrying cannot change the answer, only an operator editing
	//     the spec or the policy can, and either edit triggers a fresh reconcile.
	//   - Policy object not found: transient, and a normal GitOps apply ordering
	//     race (nothing here watches RANSecurityPolicy, so a plain return would
	//     stall until something else touched this GNodeB). Requeued.
	//
	// Residual, deliberately not taken here: a GNodeB that was already running
	// when the policy changed keeps its existing Deployment. This stops updating
	// it and reports NotReady; deleting a live cell because a policy was edited
	// is a bigger call than this fix, and belongs with the RAN topology review
	// that the same security doc defers NET_ADMIN/hostNetwork to.
	if gnb.Spec.SecurityPolicyRef != "" {
		if err := r.checkSecurityPolicy(ctx, gnb); err != nil {
			var violation *PolicyViolationError
			switch {
			case goerrors.As(err, &violation):
				logger.Error(err, "Refusing to reconcile workload: security policy violation",
					"rule", violation.Rule)
				gnb.Status.Phase = "Rejected"
				setCondition(&gnb.Status.Conditions, metav1.Condition{
					Type:    "Ready",
					Status:  metav1.ConditionFalse,
					Reason:  "SecurityPolicyViolation",
					Message: violation.Message,
				})
				if err := r.Status().Update(ctx, gnb); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			case errors.IsNotFound(err):
				logger.Info("Referenced RANSecurityPolicy not found yet; requeueing",
					"policy", gnb.Spec.SecurityPolicyRef)
				gnb.Status.Phase = "Pending"
				setCondition(&gnb.Status.Conditions, metav1.Condition{
					Type:   "Ready",
					Status: metav1.ConditionFalse,
					Reason: "SecurityPolicyNotFound",
					Message: fmt.Sprintf("RANSecurityPolicy %q does not exist yet; not deploying until it can be evaluated",
						gnb.Spec.SecurityPolicyRef),
				})
				if err := r.Status().Update(ctx, gnb); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: policyRetryInterval}, nil
			default:
				return ctrl.Result{}, err
			}
		}
	}

	// Reconcile the Deployment for this GNodeB
	deploy, err := r.reconcileDeployment(ctx, gnb)
	if err != nil {
		gnb.Status.Phase = "Failed"
		_ = r.Status().Update(ctx, gnb)
		return ctrl.Result{}, err
	}

	// Reconcile the metrics Service
	if err := r.reconcileService(ctx, gnb); err != nil {
		return ctrl.Result{}, err
	}

	// Reflect the Deployment's ACTUAL readiness rather than reporting Running the
	// moment the Deployment object exists (see gnodebPhaseFromDeployment).
	phase, progressing := gnodebPhaseFromDeployment(deploy, gnb.Spec.Replicas)
	gnb.Status.Phase = phase
	// Surface the Deployment's observed ready count on the GNodeB's own status so the
	// readyReplicas printcolumn (the READY column of `kubectl get gnodeb`) reflects how
	// many cell replicas are actually ready. This is the same value
	// gnodebPhaseFromDeployment reads to decide the phase, so READY and Phase can never
	// disagree. The field and its column previously stayed at 0 however many replicas were
	// running -- declared, surfaced to operators, and never written. It is the observed
	// count, not gnb.Spec.Replicas (the desired count), so it reads correctly mid-rollout.
	gnb.Status.ReadyReplicas = deploy.Status.ReadyReplicas
	// Publish a Ready condition. kubectl wait --for=condition=Ready and GitOps health
	// checks (Argo/Flux read .status.conditions) evaluate against this list; declared in
	// the CRD but never written, it makes every one of them block to timeout instead of
	// reading a state. This is the sibling of the ReadyReplicas fix (0c7da41) one field
	// up: the controller already computed readiness from the Deployment, it just never
	// published it as a condition. Derived from that same phase, and written through the
	// same setCondition helper ranpipeline_controller.go already uses for its own Ready
	// condition. A single Ready condition is the mechanical population of a computable
	// field; which richer conditions (Progressing/Available) to also carry would be a
	// posture choice, and this does not take one.
	readyStatus := metav1.ConditionFalse
	reason := "RolloutInProgress"
	switch phase {
	case "Running":
		readyStatus = metav1.ConditionTrue
		reason = "AllReplicasReady"
	case "Failed":
		reason = "ProgressDeadlineExceeded"
	}
	setCondition(&gnb.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             readyStatus,
		Reason:             reason,
		Message:            fmt.Sprintf("%d/%d replicas ready", deploy.Status.ReadyReplicas, gnb.Spec.Replicas),
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, gnb); err != nil {
		return ctrl.Result{}, err
	}

	// Requeue while the rollout is still progressing so status converges rather
	// than freezing at the last reconcile (10s, matching ranpipeline_controller.go).
	if progressing {
		return ctrl.Result{RequeueAfter: 10e9}, nil
	}
	return ctrl.Result{}, nil
}

// reconcileDeployment ensures the RAN Deployment exists and returns it so the
// caller can derive the GNodeB phase from its actual status.
func (r *GNodeBReconciler) reconcileDeployment(ctx context.Context, gnb *ranv1alpha1.GNodeB) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{}
	deployName := types.NamespacedName{Name: gnb.Name + "-ran", Namespace: gnb.Namespace}

	err := r.Get(ctx, deployName, deploy)
	if errors.IsNotFound(err) {
		deploy = r.buildDeployment(gnb)
		if err := ctrl.SetControllerReference(gnb, deploy, r.Scheme); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, deploy); err != nil {
			return nil, err
		}
		return deploy, nil
	}
	if err != nil {
		return nil, err
	}

	// Update existing deployment if spec changed
	deploy.Spec.Replicas = &gnb.Spec.Replicas
	deploy.Spec.Template.Spec.Containers[0].Image = gnb.Spec.Image
	if err := r.Update(ctx, deploy); err != nil {
		return nil, err
	}
	return deploy, nil
}

// gnodebPhaseFromDeployment maps the owned Deployment's observed status to the
// GNodeB phase. A cell is Running only when its Deployment actually has all
// replicas ready — reporting Running just because the Deployment object exists
// (as this controller did before) is a status that asserts something nothing
// verified: an operator debugging a CrashLooping cell would start from a false
// "healthy". A rollout that blew its progress deadline is surfaced as Failed;
// otherwise it is still Progressing.
func gnodebPhaseFromDeployment(deploy *appsv1.Deployment, desired int32) (phase string, progressing bool) {
	for _, c := range deploy.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return "Failed", false
		}
	}
	if deploy.Status.ReadyReplicas >= desired {
		return "Running", false
	}
	return "Progressing", true
}

func (r *GNodeBReconciler) buildDeployment(gnb *ranv1alpha1.GNodeB) *appsv1.Deployment {
	labels := map[string]string{
		"app.kubernetes.io/name":       "gnodeb",
		"app.kubernetes.io/instance":   gnb.Name,
		"app.kubernetes.io/managed-by": "wavekube",
		"ran.wavekube.io/band":         gnb.Spec.PHYConfig.Band,
	}

	replicas := gnb.Spec.Replicas
	gpuQty := resource.MustParse(fmt.Sprintf("%d", gnb.Spec.GPUResources.Count))

	container := corev1.Container{
		Name:  "aerial-ran",
		Image: gnb.Spec.Image,
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"nvidia.com/gpu": gpuQty,
			},
			Requests: corev1.ResourceList{
				"nvidia.com/gpu": gpuQty,
			},
		},
		Env: []corev1.EnvVar{
			{Name: "AERIAL_PHY_BANDWIDTH", Value: fmt.Sprintf("%d", gnb.Spec.PHYConfig.Bandwidth)},
			{Name: "AERIAL_PHY_NUMEROLOGY", Value: fmt.Sprintf("%d", gnb.Spec.PHYConfig.Numerology)},
			{Name: "AERIAL_PHY_BAND", Value: gnb.Spec.PHYConfig.Band},
			{Name: "AERIAL_PHY_MAX_UES", Value: fmt.Sprintf("%d", gnb.Spec.PHYConfig.MaxUEs)},
			{Name: "AERIAL_FRONTHAUL_IFACE", Value: gnb.Spec.Network.FronthaulInterface},
		},
		SecurityContext: &corev1.SecurityContext{
			Privileged: boolPtr(false),
			Capabilities: &corev1.Capabilities{
				Add:  []corev1.Capability{"NET_ADMIN", "IPC_LOCK", "SYS_NICE"},
				Drop: []corev1.Capability{"ALL"},
			},
		},
	}

	// Add RDMA host network if enabled
	hostNetwork := gnb.Spec.GPUResources.EnableRDMA

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gnb.Name + "-ran",
			Namespace: gnb.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers:  []corev1.Container{container},
					HostNetwork: hostNetwork,
					Tolerations: []corev1.Toleration{
						{
							Key:      "nvidia.com/gpu",
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
					NodeSelector: r.buildNodeSelector(gnb),
				},
			},
		},
	}

	return deploy
}

func (r *GNodeBReconciler) buildNodeSelector(gnb *ranv1alpha1.GNodeB) map[string]string {
	selector := map[string]string{
		"nvidia.com/gpu.present": "true",
	}
	if gnb.Spec.GPUResources.Type != "" {
		selector["nvidia.com/gpu.product"] = gnb.Spec.GPUResources.Type
	}
	return selector
}

// reconcileService reconciles the metrics Service by its SPEC, not merely its
// existence — like reconcileNetworkPolicies and reconcileFalcoRules in the
// security controller. A Service whose selector, ports or scrape annotations were
// edited out-of-band is corrected back to the required shape, so Prometheus keeps
// discovering and scraping the cell; previously an existing Service was never
// touched, so such drift stood uncorrected. CreateOrUpdate also surfaces a
// non-NotFound read error (fail closed), preserving the guarantee ff8f789 added:
// a reconcile that could not verify the Service does not report the cell healthy.
func (r *GNodeBReconciler) reconcileService(ctx context.Context, gnb *ranv1alpha1.GNodeB) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gnb.Name + "-metrics",
			Namespace: gnb.Namespace,
		},
	}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if svc.Labels == nil {
			svc.Labels = map[string]string{}
		}
		svc.Labels["app.kubernetes.io/name"] = "gnodeb"
		svc.Labels["app.kubernetes.io/instance"] = gnb.Name
		svc.Labels["app.kubernetes.io/managed-by"] = "wavekube"
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		svc.Annotations["prometheus.io/scrape"] = "true"
		svc.Annotations["prometheus.io/port"] = "9090"
		// Restore the required selector/ports — this reverts any out-of-band edit
		// that would stop Prometheus discovering the cell. TargetPort is set
		// explicitly (not left to default) so a reconciled Service does not read as
		// perpetually drifted against the server-defaulted value. ClusterIP and
		// other server-populated fields are preserved: CreateOrUpdate mutates the
		// fetched object and only these fields are set.
		svc.Spec.Selector = map[string]string{"app.kubernetes.io/instance": gnb.Name}
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       "metrics",
			Port:       9090,
			Protocol:   corev1.ProtocolTCP,
			TargetPort: intstr.FromInt(9090),
		}}
		return ctrl.SetControllerReference(gnb, svc, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("gnodeb metrics service: %w", err)
	}
	if op == controllerutil.OperationResultUpdated {
		log.FromContext(ctx).Info("corrected metrics Service drift", "gnodeb", gnb.Name)
	}
	return nil
}

func (r *GNodeBReconciler) checkSecurityPolicy(ctx context.Context, gnb *ranv1alpha1.GNodeB) error {
	policy := &ranv1alpha1.RANSecurityPolicy{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      gnb.Spec.SecurityPolicyRef,
		Namespace: gnb.Namespace,
	}, policy); err != nil {
		return err
	}

	// Validate image against allowed registries. The violation is returned as a
	// *PolicyViolationError so Reconcile can tell it apart from a failure to
	// EVALUATE the policy (missing object, apiserver error), which needs the
	// opposite handling -- see the call site.
	if len(policy.Spec.AllowedRegistries) > 0 {
		if !imageFromAllowedRegistry(gnb.Spec.Image, policy.Spec.AllowedRegistries) {
			return &PolicyViolationError{
				Rule: "AllowedRegistries",
				Message: fmt.Sprintf("image %q is not from an allowed registry (policy %q allows %v)",
					gnb.Spec.Image, gnb.Spec.SecurityPolicyRef, policy.Spec.AllowedRegistries),
			}
		}
	}

	return nil
}

func boolPtr(b bool) *bool { return &b }

func (r *GNodeBReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&ranv1alpha1.GNodeB{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Complete(r)
}

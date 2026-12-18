# Security review — 2026-09-19

First security pass over the wavekube operator (controller-runtime manager for
the GNodeB / RANPipeline / RANSecurityPolicy CRDs). Eight-vector enumeration with
exposure verdicts; fixed items cite the commit, deferred items say why.

## Summary

| # | Vector | Verdict | Action |
|---|--------|---------|--------|
| 1 | AuthN/AuthZ | **EXPOSED** (metrics) | **FIXED** `b823d17` — metrics bound to loopback |
| 2 | Injection | not exposed | none needed |
| 3 | Transport & secrets | not exposed | none needed (clean) |
| 4 | Input handling & DoS | not exposed | none needed |
| 5 | Supply chain | **EXPOSED** | **FIXED** `ecaddfc` — x/text→v0.39.0, go 1.22→1.26.1 |
| 6 | Data exposure | not exposed | none needed |
| 7 | Concurrency & state | not exposed | none needed |
| 8 | Infra & config | **EXPOSED** | **FIXED** `781a5f5` — RBAC least-privilege; workload hardening documented |

## 1 — AuthN/AuthZ — FIXED (`b823d17`)

The manager's **metrics endpoint bound `0.0.0.0:8080` as plaintext HTTP with no
authn/authz**, so any pod or host that could reach the pod IP scraped operator
metrics anonymously. **Fixed by binding it to `127.0.0.1`** (code default +
Helm `--metrics-bind-address=127.0.0.1:8080`, metrics containerPort unpublished),
which restricts it to the pod's own network namespace — remote anonymous access
closed with zero new dependencies and no functional loss, since nothing scrapes
it today (no Service/ServiceMonitor is wired).

**Deliberately chose loopback over the controller-runtime FilterProvider**
(`filters.WithAuthenticationAndAuthorization` + `SecureServing`): that path pulls
~15 transitive modules (`k8s.io/apiserver`, `component-base`, `cel-go`, otel,
grpc, apiserver-network-proxy) and adds `tokenreviews`/`subjectaccessreviews`
RBAC, all to authenticate scrapes that nothing performs yet — a supply-chain
surface increase for an unused capability, which cuts against the rest of this
pass. **Follow-up when Prometheus is wired:** front metrics with a kube-rbac-proxy
sidecar, or enable the FilterProvider + its RBAC then. Health/readiness on `:8081`
are anonymous by design (probe endpoints). No admission webhooks, no pprof. CRD
reconciliation is cluster-scoped, normal for an operator.

## 2 — Injection — NOT EXPOSED

No SQL/Mongo. No `os/exec`, no shell. Falco rule bodies are static string
literals; the only CR field reaching a created object's identity is `policy.Name`
in a ConfigMap name (k8s-validated) — no CR field is interpolated into rule
content, so no rule-injection vector (confirmed in prior work too).

## 3 — Transport & secrets — NOT EXPOSED (clean)

No controller reads, creates, or mounts `Secret` objects; the ClusterRole has no
`secrets` verb; no credential/token/key is logged. `RANSecurityPolicySpec` carries
only policy flags/paths. Caveat, not a leak: `EncryptFronthaul bool` is declared
but inert — no key material or key management exists behind it (documented so it
is not mistaken for a working control).

## 4 — Input handling & DoS — NOT EXPOSED

Inputs are Kubernetes CRs, validated/bounded by the apiserver and the CRD schema
before the controller sees them. No HTTP request body parsing. No unbounded
client-driven allocation path.

## 5 — Supply chain — FIXED (`ecaddfc`)

`golang.org/x/text` was **v0.14.0 — 25 minor versions behind**, below the v0.39.0
fix for **GO-2026-5970**; bumped to v0.39.0. The `go` directive was `1.22.0`
(four minor versions behind aerial's 1.26.1), which can silently miss toolchain-
level hardening — raised to `1.26.1`. Both verified: build + controller tests
green, x/text is indirect so no API surface change.

**The registry check — FIXED 2026-12-11.** This section read: the
allowed-registry check is "prefix-match, log-only and non-blocking
(`gnodeb_controller.go`) — a disallowed-registry image is still deployed".
Both halves were accurate, and worth separating because they had different
causes:

- *Non-blocking.* `checkSecurityPolicy` was never wrong — it returned an
  error, and a unit test
  (`TestGNodeB_checkSecurityPolicy_EnforcesAllowedRegistries`) asserted that it
  did. The caller was the defect: `if err := ...; err != nil { logger.Error(...) }`
  and nothing else. Worse, that block sat BELOW `reconcileDeployment` and
  `reconcileService`, so the refused image was deployed first and complained
  about second. A unit test on the predicate cannot see either half.
  The check now runs before any workload is created, and a violation refuses
  the reconcile: no Deployment, `Phase=Rejected`, `Ready=False` with reason
  `SecurityPolicyViolation` naming the image, and **no requeue** — retrying
  cannot change the answer, only an operator edit can, and that triggers a
  fresh reconcile anyway. A *missing* policy object is handled as the opposite
  case: transient (a GitOps apply-ordering race, and nothing here watches
  RANSecurityPolicy), so it requeues — but still does not deploy, because a
  policy that cannot be evaluated is not a policy that passed.
- *Prefix-match.* The two call sites spelled the prefix differently — the
  GNodeB controller used `image[:len(reg)] == reg`, the security controller
  `strings.HasPrefix` — and neither respected the structure of an image
  reference. Allowing `nvcr.io` also allowed
  `nvcr.io.attacker.example/aerial:latest`, a domain anyone can register;
  allowing `nvcr.io/nvidia` also allowed `nvcr.io/nvidia-evil/payload`. A
  trailing slash in the policy value closed the second case **by accident**, so
  `nvcr.io/nvidia/` was safe and `nvcr.io/nvidia` was not — an undocumented
  difference between two spellings of one intention. Both sites now share
  `imageFromAllowedRegistry`, which anchors the match at a path boundary and
  refuses a blank allowlist entry (an empty string is a prefix of every image).

Red-verified by five isolated mutations: the violation swallowed back into a
log line, the check moved back below the deployment, the boundary match
reverted to `HasPrefix`, a blank allowlist entry treated as a wildcard, and the
missing-policy path failing open.

**Residual, deliberately not taken.** A GNodeB that was already running when
the policy changed keeps its existing Deployment: this stops updating it and
reports NotReady, but does not delete it. Deleting a live cell because a policy
was edited is a bigger call and belongs with the RAN topology review that
NET_ADMIN/hostNetwork is deferred to in 8.

**Still open (documented):** the manager image is `:latest` (`values.yaml`) —
floating, not digest-pinned; recommend a pinned tag/digest, resolved against
the registry's manifest *list* rather than a per-arch manifest. CR-supplied
workload images are still used verbatim once their registry is allowed;
requiring digests on `gnb.Spec.Image` / `pipeline.Spec.Image` remains
recommended and is a separate change from allowing the registry at all.

## 6 — Data exposure — NOT EXPOSED

No secrets handled or logged (see #3). Status/condition messages carry only
resource names and phases.

## 7 — Concurrency & state — NOT EXPOSED

Reconcilers are the standard controller-runtime single-worker-per-object model;
state lives in the apiserver and is mutated via `CreateOrUpdate`/status updates
with optimistic concurrency. Prior work already made terminal phases non-
requeuing (no hot loop) and the NetworkPolicy drift correction spec-based
(idempotent). No shared mutable in-process state.

## 8 — Infra & config — FIXED (`781a5f5`, partial)

**Fixed:** the operator ClusterRole carried unused grants — cluster-wide `pods`
full CRUD (never used; the PodTemplateSpecs live inside the Deployments/Jobs whose
own controllers create the pods), `events` create/patch (no EventRecorder), and
`delete` on services/configmaps (only ever Created/CreateOrUpdated). All removed;
least privilege verified via `helm template`.

**Fronthaul NetworkPolicy peers — FIXED**.
The rules specified only `Ports` with no `From`/`To`, which in NetworkPolicy
semantics means **all sources/destinations** on those ports, while the CR's
`midhaulCIDR`/`backhaulCIDR` fields were served by the CRD, set in the sample, and
read by **no production code** — a declared control with no call site.

`collectFronthaulPeers` now resolves those fields across every GNodeB in the
namespace (the NP selects `app.kubernetes.io/name=gnodeb` with no per-policy label,
so the peer set must cover every pod the policy governs) and
`desiredFronthaulPolicySpec` turns them into `ipBlock` peers on both the 44000/UDP
ingress and egress rules.

The reason this was not a one-line change is the empty case. An empty peer list is
*not* "deny" in NetworkPolicy — a rule with ports and no peers allows everyone — so
"no CIDR declared" and "CIDRs declared, none parseable" had to stop being the same
state, or a typo in `midhaulCIDR` would have produced the widest policy the API can
express while looking deliberate in `kubectl get netpol -o yaml`. Three explicit
modes:

| mode | when | 44000/UDP |
| --- | --- | --- |
| unrestricted | no GNodeB declares a CIDR | all sources — unchanged pre-existing behaviour, so an upgrade cannot start dropping eCPRI from an O-RU that never declared one |
| restricted | ≥1 CIDR parses | the declared `ipBlock`s only, ingress and egress |
| denied | CIDRs declared, none parse | rule omitted entirely — denied, never widened; DNS egress survives so the pod can still report why it is unhealthy |

Supporting decisions: CIDRs are canonicalised through `net.ParseCIDR` (so a host
address written with a prefix is masked to its network and duplicates across
GNodeBs collapse) and sorted, because an order that follows the GNodeB list would
make `CreateOrUpdate` report `DriftCorrected` on every reconcile. A bare address
with no prefix is **not** guessed at as `/32`; it is reported. An unparseable value
raises a `Critical` `NetworkCIDR` violation naming the field and the raw value —
without it the only symptom of a typo is a network that silently stopped working.
`0.0.0.0/0` parses and restricts nothing, so it is honoured as explicit intent and
raises a `Warning`. The audit is gated on `networkIsolation`: the fields feed
nothing without it, and a violation about an unread field is noise.

The peer mode rides on the `NetworkPolicyReconciled` condition message, because the
NetworkPolicy alone cannot distinguish an absent `from` list from an omitted rule —
both are silences and only one means "your CIDRs did not parse".

Restricting 9090/TCP metrics ingress to the monitoring namespace is **still open**:
it needs a namespace selector the CRD has no field for, and wiring it to a
hardcoded `monitoring` label would be a guess about the operator's cluster.

**Still open (documented):**
- **Created GNodeB workload adds `NET_ADMIN` + sets `hostNetwork` from
  `GPUResources.EnableRDMA`** (the sample enables it), a real node-network
  escalation surface. `NET_ADMIN`/hostNetwork are plausibly required for RDMA
  fronthaul, so this is a functional trade-off to review with the RAN topology,
  not a safe blind removal. Neither created workload sets `seccompProfile:
  RuntimeDefault` — a safe hardening to add. The manager Deployment sets
  `runAsNonRoot`/`drop ALL`/`no-privilege-escalation` but lacks
  `readOnlyRootFilesystem` and `seccompProfile`.

**Fronts fixed: 1 (metrics loopback `b823d17`), 5 (supply chain `ecaddfc`), 8
(RBAC least-privilege `781a5f5`, fronthaul NetworkPolicy peers — see above).
Deferred with reasons: the workload securityContext items under 8 (`NET_ADMIN` /
`hostNetwork` are a functional trade-off against RDMA fronthaul and must be
validated against the RAN topology rather than removed blind; `seccompProfile` and
`readOnlyRootFilesystem` are safe additions and remain the next item here),
9090/TCP metrics-ingress scoping (no CRD field for the monitoring namespace), and
scrape-time metrics authz, which waits on Prometheus actually being wired (see
vector 1).**

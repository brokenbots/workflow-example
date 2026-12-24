package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
)

// CriteriaRunPhase describes the lifecycle phase of a run.
type CriteriaRunPhase string

const (
	PhasePending   CriteriaRunPhase = "Pending"
	PhaseRunning   CriteriaRunPhase = "Running"
	PhaseSucceeded CriteriaRunPhase = "Succeeded"
	PhaseFailed    CriteriaRunPhase = "Failed"
	PhaseUnknown   CriteriaRunPhase = "Unknown"
)

// Admission queue classes (CRI-242). The class partitions the admission
// queue: dev-class runs serialize per repoURL (concurrency 1), while
// triage-class runs are read-only against the repo and may run
// concurrently with any run on the same repoURL (per-ticket PVC clones
// isolate state). The class is declared on the routes workflow-library
// object and stamped onto the run by the watcher;
// runs without a stamped workflow behave as dev.
const (
	RunClassDev    = "dev"
	RunClassTriage = "triage"
)

// InterfaceLockKeyRepoURL is the interface's declared admission-lock key
// (KB-319, dev-class serialization): "repoUrl" declares that the tree's
// runs serialize per repository URL — the admission queue's derivation
// becomes interface-DECLARED rather than derived from the operator's
// defaults, while producing the same per-repo key as before (no behavior
// change). This is the only value the vocabulary admits; an absent
// lockKey keeps the pre-KB-319 derivation.
const InterfaceLockKeyRepoURL = "repoUrl"

// CriteriaRunSpec defines the desired state of a CriteriaRun.
type CriteriaRunSpec struct {
	// TicketID is the intake ticket identifier (e.g. CRI-104).
	TicketID string `json:"ticketId"`

	// RepoURL is the GitHub repository to clone and work on (e.g. brokenbots/workflow-example).
	RepoURL string `json:"repoUrl"`

	// Image is the Criteria workflow image to run. Defaults to the operator-wide default.
	Image string `json:"image,omitempty"`

	// BuildCmd is an optional command used to build the repository under test.
	BuildCmd string `json:"buildCmd,omitempty"`

	// TestCmd is an optional command used to run the repository test suite.
	TestCmd string `json:"testCmd,omitempty"`

	// CIGateCmd is the command used as the implementation CI gate.
	CIGateCmd string `json:"ciGateCmd,omitempty"`

	// BaseBranch (KB-154) is the release-branch slice of the per-repo
	// config: the branch the run forks from, validates against, and
	// opens its PR against ("main" when empty, the jobbuilder default).
	// The watcher stamps it from the selected configLibrary entry, and
	// the operator renders the pinned ConfigMap's baseBranch data key
	// over it exactly like the command fields.
	BaseBranch string `json:"baseBranch,omitempty"`

	// AdapterMemoryLimit (KB-431) is the per-repo/per-run slice of the
	// per-repo config governing the memory LIMIT of the pod containers
	// that carry the run-adaptive 8Gi burst headroom: the runner container
	// (image and source mode), the run-duration adapter containers, and
	// the per-scope adapter/peer pods (KB-421: the claude-agent peer
	// container was OOMKilled at the hardcoded 8Gi; heavy repos need 12Gi).
	// Must be a Kubernetes resource quantity (e.g. "12Gi"). The watcher
	// stamps it from the selected configLibrary entry, and the operator
	// renders the pinned ConfigMap's adapterMemoryLimit data key over it
	// exactly like the command fields (cutover projects carry it through
	// the binding's adapterMemoryLimit config slot). Empty keeps the
	// jobbuilder's built-in 8Gi default; memory REQUESTS are untouched, so
	// scheduling is unchanged — the limit is burst headroom only.
	AdapterMemoryLimit string `json:"adapterMemoryLimit,omitempty"`

	// MaxAgentVisits limits how many times each agent gate may be visited.
	MaxAgentVisits int `json:"maxAgentVisits,omitempty"`

	// ProviderBaseURL is the Ollama-compatible provider endpoint for adapters.
	ProviderBaseURL string `json:"providerBaseUrl,omitempty"`

	// PerScopeSessions opts into per-subworkflow adapter pods instead of
	// run-duration adapter pods. When true, the operator creates adapter pods
	// at subworkflow scope entry and deletes them at scope exit based on the
	// engine's provision-wanted / release lifecycle events.
	PerScopeSessions bool `json:"perScopeSessions,omitempty"`

	// Workflow is the resolved workflow-library object stamped onto the
	// run by the kanboard-watcher (CRI-217) from the criteria-routes
	// ConfigMap.
	// Nil means no workflow was assigned and the operator defaults apply.
	// Consumed by the jobbuilder (CRI-222).
	Workflow *RunWorkflow `json:"workflow,omitempty"`

	// WorkflowSource selects source mode (CRI-231, ADR-0005 D1): the run
	// executes on a base/provided image and the runner fetches and applies
	// the declared workflow source at run time. Nil keeps image mode: the
	// baked-tree path with the repo-clone init container. Non-nil requires
	// Type "url" (declared, never inferred); URL is the fetched source and
	// Ref the fail-closed expected pin (CRI-226). Run provenance (resolved
	// source, ref, cache path) is recorded by the criteria binary's
	// run-metadata publisher (CRI-225) at run admission.
	WorkflowSource *RunWorkflowSource `json:"workflowSource,omitempty"`

	// ConfigRef (KB-103) pins the per-repo config ConfigMap the run
	// executes under: the watcher resolves it from the routes payload's
	// configLibrary and stamps the ConfigMap's resourceVersion at stamping
	// time. The operator renders the run's build/test/ci-gate commands
	// from that ConfigMap and re-verifies the pin on every reconcile
	// pass: a ConfigMap replaced under an admitted run fails it with a
	// ConfigRenderDrift condition (the workflowSource ref-pin symmetry,
	// CRI-226). Nil keeps the pre-KB-103 behavior: commands come from the
	// spec fields alone (watcher-level fallback defaults).
	ConfigRef *CriteriaRunConfigRef `json:"configRef,omitempty"`

	// ProjectBindingRef (KB-311, ADR 307) references the project's binding
	// ConfigMap (criteria-binding) in the run's namespace: the resource
	// pinning the project's COMPLETE execution config (images, env,
	// volumes, secrets, config slots). The watcher stamps it for projects
	// marked cutover:done in the routes projectRegistry, with the
	// resourceVersion observed at stamping time; the operator admits
	// through that binding and re-verifies the pin, fail closed. Nil keeps
	// the pre-KB-311 behavior: the workflow entry's inline config is the
	// whole contract.
	ProjectBindingRef *CriteriaRunProjectBindingRef `json:"projectBindingRef,omitempty"`
}

// CriteriaRunProjectBindingRef pins the project binding ConfigMap (KB-311)
// by namespace-local name plus the resourceVersion observed when it was
// read at stamping time. Namespace-local by construction: the registry
// routes the run into the project's own namespace, so no cross-namespace
// reference is expressible.
type CriteriaRunProjectBindingRef struct {
	// Name is the binding ConfigMap name in the run's namespace
	// (always "criteria-binding").
	Name string `json:"name"`

	// ResourceVersion is the binding ConfigMap RV observed at stamping
	// time; the operator fail-closes on a mismatch (the binding changed
	// under an admitted run).
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// CriteriaRunConfigRef pins a per-repo config ConfigMap (KB-103) by
// namespace-local name plus the resourceVersion observed when it was read
// at stamping time. An omitted resourceVersion is a name-only pin: the
// operator renders it only when the ConfigMap exists at the admission
// pass, and the recorded render is never re-derived afterward (no
// mid-flight adoption).
type CriteriaRunConfigRef struct {
	// Name is the ConfigMap name (a configLibrary entry name in routes).
	Name string `json:"name"`

	// ResourceVersion is the ConfigMap RV observed at stamping time; the
	// operator fail-closes on a mismatch (ConfigRenderDrift). Empty means
	// no RV was observable when the watcher stamped the run.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// RunWorkflowSource declares a run's workflow source for source mode
// (CRI-231). It mirrors the url/ref fields of the workflow-library object in
// k8s/routes.schema.json; the routes workflow type "image" never produces
// one (that is the baked-tree image mode).
type RunWorkflowSource struct {
	// Type is the workflow source type (ADR-0005 D1): "url" (fetched at
	// run time). Declared, never inferred.
	Type string `json:"type"`

	// URL is the workflow source URL fetched and applied at run time. The
	// URL is content: provenance records it via the criteria run-metadata
	// publisher (CRI-225) with credentials redacted.
	URL string `json:"url"`

	// Ref is the operator-declared expected pin for the fetched content,
	// enforced fail-closed by the criteria binary (CRI-226). Empty means no
	// pin was declared.
	Ref string `json:"ref,omitempty"`
}

// RunConfigRender records the config a CriteriaRun executes on (KB-103):
// the admission-time render of the pinned config ConfigMap (or the spec
// fields alone when no ConfigMap exists). Stamped into status once and
// never re-derived — the config-provenance record, like status.baseImage.
type RunConfigRender struct {
	// ConfigMap is the pinned ConfigMap's name; empty when the run carried
	// no configRef or the ConfigMap did not exist at admission (the
	// rendered values then come from the spec fields alone).
	ConfigMap string `json:"configMap,omitempty"`

	// ResourceVersion is the ConfigMap RV observed at render time.
	ResourceVersion string `json:"resourceVersion,omitempty"`

	// BuildCmd is the rendered build command (ConfigMap value outranking
	// the spec field per non-empty key).
	BuildCmd string `json:"buildCmd,omitempty"`

	// TestCmd is the rendered test command.
	TestCmd string `json:"testCmd,omitempty"`

	// CIGateCmd is the rendered CI gate command.
	CIGateCmd string `json:"ciGateCmd,omitempty"`

	// BaseBranch (KB-154) is the rendered branch the run forks from,
	// validates against, and opens its PR against (ConfigMap value
	// outranking the spec field; empty remains "main" at consumption).
	BaseBranch string `json:"baseBranch,omitempty"`

	// AdapterMemoryLimit (KB-431) is the rendered memory limit for the
	// run's headroom containers (runner, run-duration adapters, per-scope
	// adapter/peer pods): ConfigMap/binding value outranking the spec
	// field; empty keeps the jobbuilder's built-in 8Gi default.
	AdapterMemoryLimit string `json:"adapterMemoryLimit,omitempty"`
}

// RunWorkflow is a workflow-library object resolved from the routes
// ConfigMap (k8s/routes.schema.json) and stamped onto a CriteriaRun spec.
type RunWorkflow struct {
	// Name is the workflow-library name routes resolved for this run.
	Name string `json:"name"`

	// Type is the workflow source type (ADR-0005 D1): "image" (workflow
	// baked into the image) or "url" (fetched at run admission). The
	// operator refuses a type "url" run whose spec carries no
	// workflowSource instead of falling back to the baked image (KB-6).
	Type string `json:"type"`

	// Namespace is the namespace the workflow's runs are admitted into.
	Namespace string `json:"namespace"`

	// Class is the admission queue class (CRI-242): "dev" runs serialize
	// per repoURL, "triage" runs (read-only against the repo) may run
	// concurrently with any run on the same repoURL. Defaults to "dev",
	// so routes without an explicit class keep the per-repo serialization
	// they had before classes existed.
	Class string `json:"class,omitempty"`

	// Image is the container image for type=image, or the process image for
	// url+image. Empty for url-only runs (minimal criteria/runtime base).
	Image string `json:"image,omitempty"`

	// URL is the workflow source URL fetched at admission (type=url).
	URL string `json:"url,omitempty"`

	// Ref is the operator-declared expected pin for fetched content,
	// enforced fail-closed at admission (ADR-0005 D7, criteria-side CRI-223).
	Ref string `json:"ref,omitempty"`

	// Volumes are storage volumes the workflow's runs mount.
	Volumes []RunWorkflowVolume `json:"volumes,omitempty"`

	// Secrets are secrets the workflow's runs consume, referenced by
	// SecretProviderClass name (OpenBao via the Secrets Store CSI driver).
	Secrets []RunWorkflowSecret `json:"secrets,omitempty"`

	// Env is the workflow's static environment mapping.
	Env map[string]string `json:"env,omitempty"`

	// AdapterImages is the per-adapter-kind image override (CRI-214 M14)
	// stamped from the routes workflow object: adapter kind to a full
	// image reference the jobbuilder prefers for this workflow's adapter
	// pods, ahead of the event's image_reference and the operator's
	// configured registry/tag defaults.
	AdapterImages map[string]string `json:"adapterImages,omitempty"`

	// ImageConflictPolicy is the KB-319 adapter-image conflict policy for
	// the run: what a reconcile does when the metadata lane
	// (spec.workflow.adapterImages — the route-declared pin pre-cutover,
	// or the materialized project binding's pin post-cutover, which share
	// the slot) and a digest-verified castle provision event carry
	// DIFFERENT pinned references for the same adapter kind. One of:
	// ImageConflictPolicyFailClosed (the default when empty), or
	// ImageConflictPolicyPreferEvent / ImageConflictPolicyPreferMetadata.
	// The policy arbitrates only the disagreement — it never displaces a
	// lane the other one is missing.
	ImageConflictPolicy string `json:"imageConflictPolicy,omitempty"`

	// Interface is the workflow tree's machine-readable interface
	// declaration (KB-310, ADR 307): what a run needs from a project
	// binding (adapter kinds, mount paths, secret env lanes, env names)
	// and the config slots the tree honors. Stamped from the routes
	// workflow object's embedded interface; routes validate it
	// structurally and the operator's admission validation fails a run
	// closed when its binding does not satisfy the contract. Nil for
	// type=image runs (pre-KB-310) — image-mode bindings skip admission
	// interface validation (the legacy carve-out).
	Interface *RunWorkflowInterface `json:"interface,omitempty"`
}

// RunWorkflowInterface is the workflow tree's machine-readable interface
// declaration (KB-310, ADR 307): the stamped copy of the tree's
// interface.json the operator validates bindings against before job
// creation. The declaration is the supported override surface: a binding
// may only carry what the tree honors.
type RunWorkflowInterface struct {
	// APIVersion is the declared apiVersion
	// (criteria.brokenbots.dev/v1).
	APIVersion string `json:"apiVersion"`

	// Kind is the declared kind: always WorkflowInterface.
	Kind string `json:"kind"`

	// Workflow is the workflow tree name the declaration belongs to.
	Workflow string `json:"workflow"`

	// Description is the tree's one-line description of the contract.
	Description string `json:"description,omitempty"`

	// Adapters are the required adapter kinds; every one must be present
	// in the binding's adapterImages at admission. Extra adapterImages are
	// tolerated (not every tree needs every possible kind).
	Adapters []string `json:"adapters,omitempty"`

	// Mounts are the required mount paths (name to mountPath, kind
	// pvc|tmp); each must be satisfied by a binding volume at the byte
	// exact mountPath.
	Mounts []RunWorkflowInterfaceMount `json:"mounts,omitempty"`

	// SecretEnv are the required secret env lanes (environment variable
	// names); each must be resolvable from the binding's secrets env
	// maps at admission, fail closed with the lane named.
	SecretEnv []string `json:"secretEnv,omitempty"`

	// Env are the environment names the tree reads on the workflow
	// binding itself; binding workflow env keys outside this set reject.
	Env []string `json:"env,omitempty"`

	// ConfigSlots are the config keys the tree honors: per slot, the
	// config key name (the platform config key or a declared slot), the
	// tree variable it lands in, and the step/agent that consumes it.
	// A binding config key outside this set (and outside the rendered
	// platform core the tree honors) rejects as unknown-slot.
	ConfigSlots []RunWorkflowInterfaceConfigSlot `json:"configSlots,omitempty"`

	// LockKey is the interface's declared admission-lock key (KB-319
	// dev-class serialization), stamped from the routes interface
	// declaration. The vocabulary admits exactly one value — repoUrl —
	// whose queue-key derivation is the per-repo URL the operator has
	// always used; an absent value keeps that derivation.
	LockKey string `json:"lockKey,omitempty"`
}

// RunWorkflowInterfaceMount is one required mount path of an interface
// declaration (KB-310).
type RunWorkflowInterfaceMount struct {
	// Name is the mount's logical name in the tree.
	Name string `json:"name"`

	// MountPath is the byte-exact container path the binding must satisfy.
	MountPath string `json:"mountPath"`

	// Kind is pvc (a bound claim) or tmp (an emptyDir scratch).
	Kind string `json:"kind"`
}

// RunWorkflowInterfaceConfigSlot is one config slot of an interface
// declaration (KB-310): a config key the tree honors, the tree variable it
// lands in, and the step/agent that consumes it.
type RunWorkflowInterfaceConfigSlot struct {
	// Slot is the config key name the binding may carry (camelCase,
	// lowercase first letter): either a platform core key
	// (buildCmd/testCmd/ciGateCmd/baseBranch/adapterMemoryLimit — KB-431
	// renders the adapter memory limit) or a declared tree slot.
	Slot string `json:"slot"`

	// Variable is the tree variable the slot's value renders as
	// (--var name=value).
	Variable string `json:"variable"`

	// Target is the step/agent within the tree that reads the variable.
	Target string `json:"target"`

	// Description describes the slot's purpose.
	Description string `json:"description,omitempty"`
}

// RunLaunchManifest is the launch manifest stamped into status at admission
// (KB-310): the reproducibility contract of exactly what a run was admitted
// with. Stamped once per run; never re-derived.
type RunLaunchManifest struct {
	// WorkflowRef is the resolved workflow source URL the run executes
	// (spec.workflow.url); empty for image-mode runs.
	WorkflowRef string `json:"workflowRef,omitempty"`

	// WorkflowDigest is the operator-declared pin the source fetch was
	// verified against (sha256:<hex> content digest or commit ref); empty
	// when the run carried no pin (the decision-demo follow-up convention).
	WorkflowDigest string `json:"workflowDigest,omitempty"`

	// InterfaceChecksum is the sha256 of the canonical JSON encoding of
	// spec.workflow.interface at admission; empty when the run carried no
	// interface.
	InterfaceChecksum string `json:"interfaceChecksum,omitempty"`

	// BindingChecksum is the sha256 of spec.workflow's canonical JSON
	// encoding (encoding/json sorts map keys, so the stamp is
	// deterministic): the hash of exactly what the binding carried.
	BindingChecksum string `json:"bindingChecksum"`

	// OperatorVersion is the operator binary version at admission
	// (OPERATOR_VERSION when set).
	OperatorVersion string `json:"operatorVersion,omitempty"`

	// Lanes are the resolved secret lanes the run was admitted with, each
	// "<ENV_NAME>@<secret entry name>" sorted; empty when the run carries
	// no secret lanes.
	Lanes []string `json:"lanes,omitempty"`
}

// DeepCopyInto for RunLaunchManifest.
func (in *RunLaunchManifest) DeepCopyInto(out *RunLaunchManifest) {
	*out = *in
	if in.Lanes != nil {
		in, out := &in.Lanes, &out.Lanes
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy creates a copy of RunLaunchManifest.
func (in *RunLaunchManifest) DeepCopy() *RunLaunchManifest {
	if in == nil {
		return nil
	}
	out := new(RunLaunchManifest)
	in.DeepCopyInto(out)
	return out
}

// RunWorkflowVolume is a storage volume stamped from the routes ConfigMap.
type RunWorkflowVolume struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	MountPath string `json:"mountPath"`
	SubPath   string `json:"subPath,omitempty"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
	Claim     string `json:"claim,omitempty"`
	Server    string `json:"server,omitempty"`
	Path      string `json:"path,omitempty"`
	SizeLimit string `json:"sizeLimit,omitempty"`
	// SecretName is the k8s-secret kind's backing Secret: the name of a
	// Secret in the run's namespace mounted as files at mountPath (KB-7).
	SecretName string            `json:"secretName,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
}

// RunWorkflowSecret is a secret reference stamped from the routes ConfigMap.
// Only names are carried: credential material lives in OpenBao behind the
// SecretProviderClass (plan CRI-214 section 3.8).
type RunWorkflowSecret struct {
	Name                string            `json:"name"`
	SecretProviderClass string            `json:"secretProviderClass"`
	MountPath           string            `json:"mountPath"`
	Env                 map[string]string `json:"env,omitempty"`
}

// CriteriaRunQueueStatus exposes the admission queue state for this run,
// keyed on (repoURL, class).
type CriteriaRunQueueStatus struct {
	// RepoURL is the repository this queue is keyed on.
	RepoURL string `json:"repoUrl,omitempty"`

	// Class is the admission queue class this queue is keyed on (CRI-242):
	// "dev" serializes per repoURL, "triage" admits concurrently. The
	// resolved class is always populated; runs without an explicit class
	// resolve to "dev".
	Class string `json:"class,omitempty"`

	// Position is this run's position in the pending queue. Zero means
	// admitted and currently running for the repo within this class.
	Position int `json:"position,omitempty"`

	// Length is the total number of runs currently queued for this
	// (repoURL, class) pair.
	Length int `json:"length,omitempty"`

	// Running is the name of the CriteriaRun currently admitted for this
	// (repoURL, class) pair.
	Running string `json:"running,omitempty"`

	// Pending lists the names of queued CriteriaRuns for this (repoURL,
	// class) pair, in FIFO order.
	Pending []string `json:"pending,omitempty"`
}

// CriteriaRunStatus defines the observed state of a CriteriaRun.
type CriteriaRunStatus struct {
	// Phase mirrors the lifecycle of the child Job.
	Phase CriteriaRunPhase `json:"phase,omitempty"`

	// JobName is the name of the reconciled child Job.
	JobName string `json:"jobName,omitempty"`

	// BaseImage records the runner image the child Jobs were pinned with
	// when this run was admitted (CRI-264). A later pass compares it
	// against the operator's currently resolved runner image: a mismatch
	// (the CRITERIA_BASE_IMAGE / DEFAULT_CRITERIA_IMAGE env changed while
	// the run was in flight, e.g. a run admitted mid-rollout) fails the
	// run fast with a BaseImageMismatch condition instead of letting the
	// runner Job replay a stale image through backoff.
	BaseImage string `json:"baseImage,omitempty"`

	// ConfigRender (KB-103) records the config the run executes on: the
	// pinned ConfigMap's name and resourceVersion plus the rendered
	// build/test/ci-gate commands (config ConfigMap values outrank the
	// spec fields). Rendered once at admission and never re-derived, so
	// post-hoc you can always see WHICH config a run executed on — config
	// provenance, the same reason status.baseImage is stamped. ConfigMap
	// patches never touch in-flight runs: the run keeps executing config X
	// (a pin mismatch instead fails it with a ConfigRenderDrift
	// condition); a later run picks up the patch. Nil with no configRef means
	// the run behaves exactly as before KB-103.
	ConfigRender *RunConfigRender `json:"configRender,omitempty"`

	// TicketState records the final ticket state (CRI-132 semantics).
	// The castle path leaves it unset: castle carries no ticket-state
	// source (the engine's RunCompleted.final_state is the workflow terminal
	// state name, not the ticket source's state), so this field is reserved
	// until a ticket-state producer exists. Not part of the terminal-completion gate.
	TicketState string `json:"ticketState,omitempty"`

	// EventsPath is the debug-only events.ndjson mirror path (CRI-136) the
	// runner was handed via EVENTS_FILE. Recorded for observability only:
	// the operator reads run lifecycle from castle, and the file exists just
	// when the operator was explicitly configured with a debug events path.
	EventsPath string `json:"eventsPath,omitempty"`

	// CastleRunID is the run id in the castle control plane backing this
	// run, resolved by castle agent/run discovery keyed off the runner
	// pod's registered agent, and persisted to short-circuit subsequent
	// observations.
	CastleRunID string `json:"castleRunId,omitempty"`

	// CastleTerminalObserved records that a castle observation delivered the
	// run's terminal outcome (the run record's terminal status and/or
	// RunCompleted/RunFailed envelopes). It is the completion signal for the
	// terminal requeue: castle does not supply ticketState today, so
	// completion is gated on this marker, not on that field.
	CastleTerminalObserved bool `json:"castleTerminalObserved,omitempty"`

	// ArchiveID is the castle run-archive id (castle's "run-archive/<key>"
	// form) this run's terminal record was stored under, stamped by the
	// terminal archive gate right before child-job reaping and finalizer
	// removal. Non-empty means the record landed (or an identical record is
	// already stored — the gate's idempotency check); empty on a terminal
	// run means not yet archived, so the reaping and finalizer-removal legs
	// must keep waiting.
	ArchiveID string `json:"archiveId,omitempty"`

	// ArchivePending marks the terminal archive gate's failure state: the
	// TerminalArchivePending condition carries the same signal with a
	// reason/message, this bool is the cheap watcher-facing flag.
	ArchivePending bool `json:"archivePending,omitempty"`

	// FinalState is the workflow's own verdict: the terminal state name the
	// workflow ended in (RunCompleted.final_state), stamped from the castle
	// terminal envelope. It is the only verdict carrier the phase can
	// disagree with: the engine exits 0 even when the workflow ended in its
	// failure terminal (KB-23), so a Job- or envelope-success-derived
	// Succeeded phase can mask a failed workflow verdict. "failed" is the
	// failure verdict, "handler_complete" delivered the work, and
	// "need_assistance" handed the ticket to a human with the bookkeeping
	// intact (the pre-KB-269 "awaiting_human" spelling stays valid while
	// old pinned trees still emit it). Empty when the terminal came from
	// the castle run record
	// (which carries no final_state column) or when castle observation is
	// disabled. Not part of the terminal-completion gate.
	FinalState string `json:"finalState,omitempty"`

	// LaunchManifest is the launch manifest stamped once at admission
	// (KB-310): workflow ref+digest, interface checksum, binding checksum,
	// operator version, and the resolved secret lanes — the
	// reproducibility contract of exactly what the run was admitted with.
	LaunchManifest *RunLaunchManifest `json:"launchManifest,omitempty"`

	// LastStepProgress is the timestamp of the newest step-progress event in
	// the run's castle event stream (lifecycle envelopes, plus the copilot
	// adapter's agent-activity AdapterEvents — agent.message deltas, tool
	// invocations/results, permission requests, the finalize receipt —;
	// heartbeats, terminal envelopes and non-activity adapter chatter never
	// count), stamped by the stall watchdog (KB-24). It is the watchdog's
	// baseline: when the operator observes no step progress for the stall
	// window (CRITERIA_STALL_WINDOW, default 30m) while the run's phase is
	// still Running, the run is failed with a StallWatchdog condition so
	// CriteriaRun reflects Failed instead of hanging in Running (the CRI-271
	// wedge signature: a reviewer-loop step stuck emitting only heartbeats
	// forever).
	LastStepProgress *metav1.Time `json:"lastStepProgress,omitempty"`

	// TerminalAt is the time the run went terminal (KB-309): stamped once,
	// when the phase first lands on a terminal value, before the status
	// write that carries the terminal phase. The stamp prefers the castle
	// terminal envelope's own timestamp (the truthful terminal time, stable
	// across reconciles and operator restarts) and falls back to the
	// reconcile clock when neither the envelope nor the run record carries
	// an ended-at. It is the retention sweep's aging clock: a terminal run
	// is only eligible for deletion once this is set and older than the
	// retention window; an unstamped terminal run (legacy, or archived-out
	// of band) is never a deletion candidate.
	TerminalAt *metav1.Time `json:"terminalAt,omitempty"`

	// ObservedGeneration tracks the last reconciled generation of the resource.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Queue exposes this run's position and (repoURL, class)-keyed queue state.
	Queue *CriteriaRunQueueStatus `json:"queue,omitempty"`

	// Conditions are optional status conditions for the run.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Condition types the controller stamps into CriteriaRun.Status.Conditions
// when it fails a run. They are part of the run's published surface — the
// watchers read them to explain a failed run to the ticket's card (KB-302)
// — so the names live here, next to the type they annotate, instead of
// being duplicated in the watcher.
const (
	// ConditionStallWatchdog is stamped when the stall watchdog fails a
	// run for no step progress on the castle event stream (KB-24).
	ConditionStallWatchdog = "StallWatchdog"
	// ConditionBaseImageMismatch is stamped when a run fails on a
	// runner-image mismatch against the cluster's rolling image (CRI-264).
	ConditionBaseImageMismatch = "BaseImageMismatch"
	// ConditionConfigRenderDrift is stamped when a run fails on a config
	// ConfigMap pin mismatch (KB-103).
	ConditionConfigRenderDrift = "ConfigRenderDrift"

	// ConditionInterfaceBindingMismatch is stamped when a run fails
	// admission because its project binding does not satisfy the workflow
	// tree's interface declaration (KB-310, ADR 307): a required adapter
	// kind missing, a required mount path unsatisfied, an interface secret
	// env lane unresolvable, or a binding key the interface does not
	// declare (fail closed — no silent ignore). The condition message
	// names both sides (tree + binding) for troubleshootability.
	ConditionInterfaceBindingMismatch = "InterfaceBindingMismatch"

	// ConditionTerminalArchivePending is stamped when the terminal archive
	// gate could NOT store the run's castle archive record yet ("archival
	// pending" on a terminal run — the run-archive write leg): the run is
	// requeued with backoff so reaping and finalizer removal wait until a
	// retry lands the record.
	ConditionTerminalArchivePending = "TerminalArchivePending"

	// ConditionAdapterImageConflict is stamped when a run is failed under
	// the KB-319 fail-closed conflict policy: the metadata lane
	// (spec.workflow.adapterImages) and a digest-verified castle provision
	// event name DIFFERENT pinned references for the same adapter kind,
	// and the run's stamped policy does not pick a side.
	ConditionAdapterImageConflict = "AdapterImageConflict"
)

// Adapter-image conflict policies (KB-319): how a run arbitrates a pinned
// metadata-vs-digest-verified-event disagreement on one adapter kind.
// The chain of record is target_metadata > digest-verified event > binding
// > operator defaults; the conflict exists only between the first two
// (the binding materialization REPLACES the workflow's adapterImages slot,
// KB-311, so it is never a third contender beside them), and the policy
// fires only when BOTH lanes are pinned and differ. An empty policy keeps
// the fail-closed default. The routes registry (workflow entries and
// project-registry entries) is where a project chooses the value; the
// watcher stamps the resolved value onto run ImageConflictPolicy.
const (
	// ImageConflictPolicyFailClosed refuses the run fast (parked failed
	// with ConditionAdapterImageConflict naming both pins): no side wins a
	// disagreement without the project saying so.
	ImageConflictPolicyFailClosed = "fail-closed"
	// ImageConflictPolicyPreferEvent gives the digest-verified event's pin
	// the precedence (the CRI-214/KB-306 pre-KB-319 behavior).
	ImageConflictPolicyPreferEvent = "prefer-event"
	// ImageConflictPolicyPreferMetadata gives the target metadata's pin
	// the precedence.
	ImageConflictPolicyPreferMetadata = "prefer-metadata"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=cri;crun,scope=Namespaced

// CriteriaRun is the Schema for the criteriaruns API.
type CriteriaRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CriteriaRunSpec   `json:"spec,omitempty"`
	Status CriteriaRunStatus `json:"status,omitempty"`
}

// DeepCopyInto creates a deep copy of the CriteriaRun.
func (in *CriteriaRun) DeepCopyInto(out *CriteriaRun) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy creates a typed clone.
func (in *CriteriaRun) DeepCopy() *CriteriaRun {
	if in == nil {
		return nil
	}
	out := new(CriteriaRun)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *CriteriaRun) DeepCopyObject() runtime.Object {
	return in.DeepCopy()
}

// DeepCopyInto for CriteriaRunSpec.
func (in *CriteriaRunSpec) DeepCopyInto(out *CriteriaRunSpec) {
	*out = *in
	if in.Workflow != nil {
		in, out := &in.Workflow, &out.Workflow
		*out = new(RunWorkflow)
		(*in).DeepCopyInto(*out)
	}
	if in.WorkflowSource != nil {
		in, out := &in.WorkflowSource, &out.WorkflowSource
		*out = new(RunWorkflowSource)
		**out = **in
	}
	if in.ConfigRef != nil {
		in, out := &in.ConfigRef, &out.ConfigRef
		*out = new(CriteriaRunConfigRef)
		**out = **in
	}
	if in.ProjectBindingRef != nil {
		in, out := &in.ProjectBindingRef, &out.ProjectBindingRef
		*out = new(CriteriaRunProjectBindingRef)
		**out = **in
	}
}

// DeepCopyInto for CriteriaRunProjectBindingRef.
func (in *CriteriaRunProjectBindingRef) DeepCopyInto(out *CriteriaRunProjectBindingRef) {
	*out = *in
}

// DeepCopy creates a copy of CriteriaRunProjectBindingRef.
func (in *CriteriaRunProjectBindingRef) DeepCopy() *CriteriaRunProjectBindingRef {
	if in == nil {
		return nil
	}
	out := new(CriteriaRunProjectBindingRef)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto for RunConfigRender.
func (in *RunConfigRender) DeepCopyInto(out *RunConfigRender) {
	*out = *in
}

// DeepCopyInto for RunWorkflowSource.
func (in *RunWorkflowSource) DeepCopyInto(out *RunWorkflowSource) {
	*out = *in
}

// DeepCopy creates a copy of RunWorkflowSource.
func (in *RunWorkflowSource) DeepCopy() *RunWorkflowSource {
	if in == nil {
		return nil
	}
	out := new(RunWorkflowSource)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto for RunWorkflow.
func (in *RunWorkflow) DeepCopyInto(out *RunWorkflow) {
	*out = *in
	if in.Volumes != nil {
		in, out := &in.Volumes, &out.Volumes
		*out = make([]RunWorkflowVolume, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
	if in.Secrets != nil {
		in, out := &in.Secrets, &out.Secrets
		*out = make([]RunWorkflowSecret, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
	if in.Env != nil {
		in, out := &in.Env, &out.Env
		*out = make(map[string]string, len(*in))
		for k, v := range *in {
			(*out)[k] = v
		}
	}
	if in.AdapterImages != nil {
		in, out := &in.AdapterImages, &out.AdapterImages
		*out = make(map[string]string, len(*in))
		for k, v := range *in {
			(*out)[k] = v
		}
	}
	if in.Interface != nil {
		in, out := &in.Interface, &out.Interface
		*out = new(RunWorkflowInterface)
		(*in).DeepCopyInto(*out)
	}
}

// DeepCopyInto for RunWorkflowInterface.
func (in *RunWorkflowInterface) DeepCopyInto(out *RunWorkflowInterface) {
	*out = *in
	if in.Adapters != nil {
		in, out := &in.Adapters, &out.Adapters
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
	if in.Mounts != nil {
		in, out := &in.Mounts, &out.Mounts
		*out = make([]RunWorkflowInterfaceMount, len(*in))
		copy(*out, *in)
	}
	if in.SecretEnv != nil {
		in, out := &in.SecretEnv, &out.SecretEnv
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
	if in.Env != nil {
		in, out := &in.Env, &out.Env
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
	if in.ConfigSlots != nil {
		in, out := &in.ConfigSlots, &out.ConfigSlots
		*out = make([]RunWorkflowInterfaceConfigSlot, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy creates a copy of RunWorkflowInterface.
func (in *RunWorkflowInterface) DeepCopy() *RunWorkflowInterface {
	if in == nil {
		return nil
	}
	out := new(RunWorkflowInterface)
	in.DeepCopyInto(out)
	return out
}

// DeepCopy creates a copy of RunWorkflow.
func (in *RunWorkflow) DeepCopy() *RunWorkflow {
	if in == nil {
		return nil
	}
	out := new(RunWorkflow)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto for RunWorkflowVolume.
func (in *RunWorkflowVolume) DeepCopyInto(out *RunWorkflowVolume) {
	*out = *in
	if in.Env != nil {
		in, out := &in.Env, &out.Env
		*out = make(map[string]string, len(*in))
		for k, v := range *in {
			(*out)[k] = v
		}
	}
}

// DeepCopy creates a copy of RunWorkflowVolume.
func (in *RunWorkflowVolume) DeepCopy() *RunWorkflowVolume {
	if in == nil {
		return nil
	}
	out := new(RunWorkflowVolume)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto for RunWorkflowSecret.
func (in *RunWorkflowSecret) DeepCopyInto(out *RunWorkflowSecret) {
	*out = *in
	if in.Env != nil {
		in, out := &in.Env, &out.Env
		*out = make(map[string]string, len(*in))
		for k, v := range *in {
			(*out)[k] = v
		}
	}
}

// DeepCopy creates a copy of RunWorkflowSecret.
func (in *RunWorkflowSecret) DeepCopy() *RunWorkflowSecret {
	if in == nil {
		return nil
	}
	out := new(RunWorkflowSecret)
	in.DeepCopyInto(out)
	return out
}

// DeepCopy creates a copy of CriteriaRunSpec.
func (in *CriteriaRunSpec) DeepCopy() *CriteriaRunSpec {
	if in == nil {
		return nil
	}
	out := new(CriteriaRunSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto for CriteriaRunStatus.
func (in *CriteriaRunStatus) DeepCopyInto(out *CriteriaRunStatus) {
	*out = *in
	if in.LastStepProgress != nil {
		in, out := &in.LastStepProgress, &out.LastStepProgress
		*out = new(metav1.Time)
		**out = **in
	}
	if in.TerminalAt != nil {
		in, out := &in.TerminalAt, &out.TerminalAt
		*out = new(metav1.Time)
		**out = **in
	}
	if in.Queue != nil {
		in, out := &in.Queue, &out.Queue
		*out = new(CriteriaRunQueueStatus)
		(*in).DeepCopyInto(*out)
	}
	if in.ConfigRender != nil {
		in, out := &in.ConfigRender, &out.ConfigRender
		*out = new(RunConfigRender)
		**out = **in
	}
	if in.LaunchManifest != nil {
		in, out := &in.LaunchManifest, &out.LaunchManifest
		*out = new(RunLaunchManifest)
		(*in).DeepCopyInto(*out)
	}
	if in.Conditions != nil {
		in, out := &in.Conditions, &out.Conditions
		*out = make([]metav1.Condition, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopyInto for CriteriaRunQueueStatus.
func (in *CriteriaRunQueueStatus) DeepCopyInto(out *CriteriaRunQueueStatus) {
	*out = *in
	if in.Pending != nil {
		in, out := &in.Pending, &out.Pending
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy creates a copy of CriteriaRunQueueStatus.
func (in *CriteriaRunQueueStatus) DeepCopy() *CriteriaRunQueueStatus {
	if in == nil {
		return nil
	}
	out := new(CriteriaRunQueueStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopy creates a copy of CriteriaRunStatus.
func (in *CriteriaRunStatus) DeepCopy() *CriteriaRunStatus {
	if in == nil {
		return nil
	}
	out := new(CriteriaRunStatus)
	in.DeepCopyInto(out)
	return out
}

// CriteriaRunList is a list of CriteriaRun resources.
type CriteriaRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CriteriaRun `json:"items"`
}

// DeepCopyInto creates a deep copy of the list.
func (in *CriteriaRunList) DeepCopyInto(out *CriteriaRunList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		in, out := &in.Items, &out.Items
		*out = make([]CriteriaRun, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopy creates a runtime.Object clone.
func (in *CriteriaRunList) DeepCopy() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(CriteriaRunList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *CriteriaRunList) DeepCopyObject() runtime.Object {
	return in.DeepCopy()
}

var SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

// KB310ConfigSlotVariables is the platform config slot surface (KB-310):
// the config keys a project binding may carry and the tree variable each
// is delivered as, exactly the KB-103 per-run config rendering shape (spec
// fields / pinned ConfigMap data keys rendered by the operator and threaded
// to the runner env). A tree may declare any subset honoring what its HCL
// reads; a slot outside this map has no delivery vehicle, so declaring one
// is a lie — both the routes validation and the operator admission reject
// it. Shared by internal/routes (workflow-interface parsing) and
// internal/controller (render-time slot validation).
var KB310ConfigSlotVariables = map[string]string{
	"buildCmd":           "build_cmd",
	"testCmd":            "test_cmd",
	"ciGateCmd":          "ci_gate_cmd",
	"baseBranch":         "base_branch",
	"adapterMemoryLimit": "adapter_memory_limit",
}

// AdapterMemoryLimitFloor is the lowest honor-able adapter memory limit
// (KB-431). The consuming containers keep FIXED memory requests of 2Gi (the
// image/source-mode runners, copilot adapters, and the peer per-member
// max), so a resolved limit below the floor renders requests > limits — a
// spec the API server refuses at every child Job/pod create, wedging the
// whole run. A set value below the floor is therefore not honored: the
// routes admission (validateConfigEntry) fails closed on it and the
// jobbuilder resolver falls back to its 8Gi default with a warning.
const AdapterMemoryLimitFloor = "2Gi"

// AdapterMemoryLimitFloorQuantity parses the floor once for limit-vs-floor
// comparisons; it panics only on the constant above being malformed (a
// build-time bug), never on run input.
func AdapterMemoryLimitFloorQuantity() resource.Quantity {
	return resource.MustParse(AdapterMemoryLimitFloor)
}

// AddToScheme adds the types in this group-version to the given scheme.
func AddToScheme(s *runtime.Scheme) error {
	return SchemeBuilder.AddToScheme(s)
}

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&CriteriaRun{},
		&CriteriaRunList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

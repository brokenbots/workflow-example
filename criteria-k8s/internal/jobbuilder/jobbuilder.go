// Package jobbuilder constructs the batch/v1 Jobs that reconcile a CriteriaRun.
package jobbuilder

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/events"
)

// Labels shared by every child object the operator reconciles. The
// per-scope reconcile, the finalize path, and the adapter sweeper key on
// the run/role pair, so the values must stay in one place.
const (
	// LabelRun carries the name of the owning CriteriaRun.
	LabelRun = "criteria.brokenbots.dev/run"
	// LabelRole distinguishes the runner from the adapter children.
	LabelRole = "criteria.brokenbots.dev/role"
	// LabelAdapterKind is the adapter implementation kind of a per-adapter
	// (environment-less) fallback pod. Peer pods host several adapters, so
	// their kind set lives on the AnnotationAdapterKinds annotation
	// instead: a comma-joined kind set is illegal as a label value
	// (CRI-234 R1).
	LabelAdapterKind = "criteria.brokenbots.dev/adapter-kind"
	// AnnotationAdapterKinds is the deduplicated, sorted set of adapter
	// kinds hosted by a (scope, environment) peer pod, comma-joined. It is
	// an annotation, not a label, because the comma separator is illegal in
	// a Kubernetes label value (CRI-234 R1).
	AnnotationAdapterKinds = "criteria.brokenbots.dev/adapter-kinds"
	// AnnotationProxyCastleRunID is the castle run id the operator's
	// run-event proxy minted for a CriteriaRun (KB-344 watcher lane): the
	// proxy creates the run under the run's owning agent identity when the
	// engine calls CreateRun, so the controller's castle observation rides
	// this annotation instead of the discovery pass — with the proxy in
	// place the runner never dials castle and no engine agent row exists
	// for castle to discover runs by.
	AnnotationProxyCastleRunID = "criteria.brokenbots.dev/proxy-castle-run-id"
	// AnnotationProxyEnrollToken is the per-run proxy enrollment token
	// (KB-344 review remediation): the operator's run-event proxy stamps
	// it on the CR (proxy.Enroll) before the runner Job renders, the
	// runner env hands it to the engine as its --server-bootstrap-token
	// bootstrap credential, and the proxy's Register binds identity
	// minting to it — a caller that names an existing CriteriaRun without
	// the token mints no identity. Proxy-scoped: it opens the operator's
	// run-event proxy for this run only and is worthless at castle, so
	// run pods still carry no castle credential.
	AnnotationProxyEnrollToken = "criteria.brokenbots.dev/proxy-enroll-token"
	// LabelScopeID is the scope instance id a per-scope adapter pod serves.
	// Peer pods serve exactly one scope, so the label stays single-valued
	// under the (scope, environment) grouping.
	LabelScopeID = "criteria.brokenbots.dev/scope-id"
	// LabelEnvironment is the environment identity a peer pod was built
	// from (CRI-234/KB-214). Absent on the per-adapter fallback pods.
	LabelEnvironment = "criteria.brokenbots.dev/environment"
	// LabelHostAffinityPrefix namespaces the per-volume same-host affinity
	// keys on the pod labels the affinity terms select (CRI-235): one
	// label per host-affinity volume declaration, valued by the run name.
	LabelHostAffinityPrefix = "criteria.brokenbots.dev/affinity-"
	// RoleRunner / RoleAdapter are the LabelRole values in use.
	RoleRunner  = "runner"
	RoleAdapter = "adapter"
)

// Runner container and image resolution names shared by the job builders
// and the reconciler (CRI-264): the reconciler reads the pinned image back
// off the runner container by name and compares it against the resolution
// the operator would perform today, so the two sides must agree on the
// container name and the fallback chain.
const (
	// RunnerContainerName is the workflow-runner container's name in the
	// runner Job pod template.
	RunnerContainerName = "workflow-runner"
	// DefaultWorkflowImage is the image-mode fallback when neither the run
	// spec nor the operator declares an image: the baked-tree workflow
	// image.
	DefaultWorkflowImage = "localhost:5000/linear-intake-remote:dev"
	// EnvCriteriaBaseImage is the operator env var the source-mode base
	// image is resolved from (CRI-230). cmd/operator mirrors it as the
	// --criteria-base-image flag default.
	EnvCriteriaBaseImage = "CRITERIA_BASE_IMAGE"
	// EnvDefaultImage is the operator env var the image-mode default image
	// is resolved from. cmd/operator mirrors it as the --default-image
	// flag default.
	EnvDefaultImage = "DEFAULT_CRITERIA_IMAGE"
	// EnvJobArch is the operator env var the child Job/pod node arch is
	// resolved from: cmd/operator mirrors it as the --job-arch flag
	// default. Arch is a cluster property (the nodes the child pods must
	// schedule on), so it is operator config, never a per-run or per-route
	// setting.
	EnvJobArch = "CRITERIA_JOB_ARCH"
	// JobArchDefault is the node arch child Job/pod templates select when
	// the operator declares none: the current cluster is amd64.
	JobArchDefault = "amd64"
	// EnvLegacySecretVolumes is the operator env var the built-in legacy
	// secret volumes are enabled from: cmd/operator mirrors it as the
	// --legacy-secret-volumes flag default (KB-3).
	EnvLegacySecretVolumes = "CRITERIA_LEGACY_SECRET_VOLUMES"
)

var nonDNS = regexp.MustCompile(`[^a-z0-9-]+`)
var nonLabel = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// safeObjectName returns a DNS-1123 subdomain-safe name derived from s.
func safeObjectName(s string) string {
	s = strings.ToLower(s)
	s = nonDNS.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 63 {
		s = s[:63]
	}
	s = strings.Trim(s, "-")
	if s == "" {
		s = "unknown"
	}
	return s
}

// safeLabelValue returns a Kubernetes label value derived from s.
func safeLabelValue(s string) string {
	s = nonLabel.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_.")
	if len(s) > 63 {
		s = s[:63]
	}
	s = strings.Trim(s, "-_.")
	if s == "" {
		s = "unknown"
	}
	return s
}

// Defaults carries operator-wide defaults used when the CriteriaRun spec omits a value.
type Defaults struct {
	Image           string
	DataPVC         string
	ProviderBaseURL string
	// CriteriaServerAddr is the run-events endpoint handed to runner
	// Jobs as CASTLE_ADDR: when set, runners execute criteria in server
	// mode and publish lifecycle envelopes to it (CRI-133/134), which is
	// the operator's only run observation surface. KB-344: the endpoint
	// is the OPERATOR's run-event proxy (its svc, serving the criteria
	// protocol), never castle itself — run pods learn no castle address
	// and carry no castle credential, and the operator re-emits envelopes
	// to castle under the run's owning agent identity. Empty keeps the
	// runner in local file mode.
	CriteriaServerAddr string
	// DebugEventsFile is the debug-only events.ndjson path handed to runner
	// Jobs via EVENTS_FILE (CRI-136). The events.ndjson dual-write is
	// retired: only an explicitly configured debug path makes criteria
	// additionally mirror lifecycle events to a file. Empty (default) runs
	// castle-only with no events.ndjson write anywhere in the run.
	DebugEventsFile string
	// CriteriaBaseImage is the source-mode base image (CRI-230): the
	// minimal image carrying the criteria binary, from which a
	// spec.workflowSource run fetches and applies the workflow source. It
	// is the image-mode Defaults.Image's counterpart for source mode and is
	// never used by the baked-tree path. Empty falls back to the built-in
	// criteria-base default.
	CriteriaBaseImage string
	// AdapterRegistry is the adapter registry host (CRI-214 M14): the
	// registry the operator composes fallback adapter image references
	// from, when neither the workflow object's adapterImages override nor
	// the event's digest-verified image_reference resolves one. Empty falls
	// back to the built-in default.
	AdapterRegistry string
	// AdapterTag is the default adapter image tag for references the
	// operator composes itself (CRI-214 M14). Empty falls back to the
	// built-in default.
	AdapterTag string
	// JobArch is the kubernetes.io/arch nodeSelector value stamped on every
	// child Job/pod template (runner, adapters, per-scope pods): the arch
	// of the nodes the cluster schedules workflow work on. It is operator
	// config (flag --job-arch / env CRITERIA_JOB_ARCH / Helm
	// operator.jobArch), not per-workflow state. Empty falls back to the
	// built-in amd64 default.
	JobArch string
	// LegacySecretVolumes opts workflow-less (legacy) runs back into the
	// built-in copilot-spc OpenBao CSI secret volume and its mounts
	// (KB-3). That volume hard-requires the Secrets Store CSI driver and
	// the copilot-spc SecretProviderClass, which a cluster without OpenBao
	// CSI cannot mount (FailedMount), so it is opt-in operator config
	// (flag --legacy-secret-volumes / env
	// CRITERIA_LEGACY_SECRET_VOLUMES / Helm operator.legacySecretVolumes):
	// default false keeps the legacy fallback mountable everywhere, and an
	// OpenBao-equipped cluster that still runs workflow-less runs sets it
	// to restore the pre-KB-3 delivery. Runs with a stamped workflow
	// declare their own secrets and are never affected. (KB-304: the
	// second built-in legacy volume went with its retired
	// SecretProviderClass.)
	LegacySecretVolumes bool
}

// defaultAdapterKinds is the built-in adapter kind set the legacy
// (run-duration) adapter Job fan-out provisions when the run's workflow
// record declares none (KB-5).
var defaultAdapterKinds = []string{"shell", "copilot"}

// legacyAdapterKinds derives the adapter kinds the legacy (run-duration)
// adapter Job fan-out provisions for one run (KB-5). A stamped workflow
// object records its kinds as the keys of adapterImages (CRI-214 M14, the
// same routes surface that overrides each kind's image), so the fan-out
// provisions one Job per recorded kind — sorted, for deterministic
// ordering — and a new kind reaches the legacy path without an operator
// recompile. Runs without a stamped workflow, or with a workflow that
// records no adapterImages, keep the built-in {shell, copilot} default.
// Per-scope sessions never reach this fan-out (BuildAll returns the runner
// only), so the derivation shapes the legacy non-per-scope path alone.
func legacyAdapterKinds(run *criteriav1.CriteriaRun) []string {
	wf := run.Spec.Workflow
	if wf == nil || len(wf.AdapterImages) == 0 {
		return defaultAdapterKinds
	}
	kinds := make([]string, 0, len(wf.AdapterImages))
	for kind := range wf.AdapterImages {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// Build returns the runner Job for a CriteriaRun. It is retained for callers
// that only need the runner; new reconciler code should prefer BuildAll.
func Build(run *criteriav1.CriteriaRun, defaults Defaults) *batchv1.Job {
	return BuildRunnerJob(run, defaults)
}

// BuildAll returns the runner Job plus one adapter Job per adapter kind.
// The kinds derive from the run's workflow record (KB-5): a stamped
// workflow object fans out from its adapterImages keys, while every other
// run keeps the built-in {shell, copilot} default. All Jobs are
// owner-referenced to the CriteriaRun for orphan cleanup. When the run
// opts into per-scope sessions, only the runner Job is returned; adapter
// pods are reconciled independently from the engine's lifecycle events.
func BuildAll(run *criteriav1.CriteriaRun, defaults Defaults) []*batchv1.Job {
	jobs := []*batchv1.Job{BuildRunnerJob(run, defaults)}
	if run.Spec.PerScopeSessions {
		return jobs
	}
	for _, kind := range legacyAdapterKinds(run) {
		jobs = append(jobs, BuildAdapterJob(run, defaults, kind))
	}
	return jobs
}

// JobName derives the child runner Job name from the CriteriaRun.
func JobName(run *criteriav1.CriteriaRun) string {
	if run.Labels != nil {
		if name := run.Labels["criteria.brokenbots.dev/job-name"]; name != "" {
			return name
		}
	}
	if run.Name != "" {
		return run.Name
	}
	return fmt.Sprintf("criteria-run-%s", safeObjectName(run.Spec.TicketID))
}

// RunnerJobName returns the runner Job name for a CriteriaRun.
func RunnerJobName(run *criteriav1.CriteriaRun) string {
	return JobName(run)
}

// AdapterJobName returns the dedicated adapter Job name for a CriteriaRun.
func AdapterJobName(run *criteriav1.CriteriaRun, kind string) string {
	return fmt.Sprintf("%s-adapter-%s", JobName(run), kind)
}

func baseLabels(run *criteriav1.CriteriaRun) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "criteria-run",
		"app.kubernetes.io/managed-by": "criteria-k8s",
		LabelRun:                       run.Name,
		"ticket":                       safeLabelValue(run.Spec.TicketID),
	}
}

func ownerReference(run *criteriav1.CriteriaRun) metav1.OwnerReference {
	ref := metav1.OwnerReference{
		APIVersion:         run.APIVersion,
		Kind:               run.Kind,
		Name:               run.Name,
		UID:                run.UID,
		Controller:         boolPtr(true),
		BlockOwnerDeletion: boolPtr(true),
	}
	if ref.APIVersion == "" {
		ref.APIVersion = schema.GroupVersion{Group: "criteria.brokenbots.dev", Version: "v1"}.String()
	}
	if ref.Kind == "" {
		ref.Kind = "CriteriaRun"
	}
	return ref
}

// jobNodeArch resolves the kubernetes.io/arch nodeSelector value for child
// Job/pod templates: the operator-configured arch, else the built-in amd64
// default. Arch is a cluster property — every scheduling surface (runner
// Jobs, adapter Jobs, per-scope pods) must resolve it through this helper
// so the sites cannot drift.
func jobNodeArch(defaults Defaults) string {
	return firstNonEmpty(defaults.JobArch, JobArchDefault)
}

func buildJobBase(run *criteriav1.CriteriaRun, defaults Defaults, namespace, name string, labels map[string]string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{ownerReference(run)},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: intPtr(86400),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"kubernetes.io/arch": jobNodeArch(defaults),
					},
					Tolerations: []corev1.Toleration{
						{
							Key:      "catch",
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
					RestartPolicy: corev1.RestartPolicyOnFailure,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: boolPtr(true),
						RunAsUser:    int64Ptr(10001),
						RunAsGroup:   int64Ptr(10001),
						FSGroup:      int64Ptr(10001),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
				},
			},
		},
	}
}

// ResolveRunnerImage resolves the image the runner Job pins for this run
// under the given defaults (CRI-264): source mode resolves
// spec.image > defaults.CriteriaBaseImage > the built-in criteria-base
// default, image mode resolves spec.image > defaults.Image > the built-in
// workflow image. The reconciler compares this resolution against the image
// already pinned on the run's child Jobs and its status.baseImage stamp to
// detect a CRITERIA_BASE_IMAGE / DEFAULT_CRITERIA_IMAGE change while a run
// is in flight, so every image-producing path must resolve through this
// function.
//
// A run whose stamped workflow is type url but that carries no
// spec.workflowSource never reaches this resolution: admission refuses it
// fail-closed (KB-6), so the image-mode fallback applies only to genuinely
// legacy (non-url) runs.
func ResolveRunnerImage(run *criteriav1.CriteriaRun, defaults Defaults) string {
	if run.Spec.WorkflowSource != nil {
		return sourceModeImage(run, defaults)
	}
	return firstNonEmpty(run.Spec.Image, defaults.Image, DefaultWorkflowImage)
}

// RunnerJobImage returns the image pinned on a runner Job's workflow-runner
// container, or "" when the container is absent (the job builders always
// emit the container, so "" means "no pinned image to compare"). Exported
// for the reconciler's base-image mismatch check (CRI-264) — the reconciler
// must read the runner container back by the same name the builders pin.
func RunnerJobImage(runnerJob *batchv1.Job) string {
	for i := range runnerJob.Spec.Template.Spec.Containers {
		if runnerJob.Spec.Template.Spec.Containers[i].Name == RunnerContainerName {
			return runnerJob.Spec.Template.Spec.Containers[i].Image
		}
	}
	return ""
}

// BuildRunnerJob constructs the runner Job: repo-clone init container + workflow-runner.
// The workflow object stamped on the run (CRI-222) supplies the target
// namespace, the declared volumes, and the CSI secret delivery; the image
// resolves from the run spec and the operator default.
//
// Two modes branch here (CRI-231):
//   - Image mode (spec.workflowSource nil): the baked-tree path — the
//     repo-clone init container plus the runner.sh workflow image, unchanged.
//   - Source mode (spec.workflowSource set): the runner executes on the
//     base/provided image and fetches/applies the declared workflow source
//     at run time. The per-ticket repo-clone init container rides along
//     only when the run declares a repo-under-test (spec.repoUrl set);
//     repo-less runs start with no init container (KB-7).
func BuildRunnerJob(run *criteriav1.CriteriaRun, defaults Defaults) *batchv1.Job {
	ticket := run.Spec.TicketID
	jobName := JobName(run)
	repoURL := run.Spec.RepoURL
	if run.Spec.WorkflowSource != nil {
		return buildSourceRunnerJob(run, defaults)
	}
	image := ResolveRunnerImage(run, defaults)
	dataPVC := firstNonEmpty(defaults.DataPVC, "criteria-data")
	providerBaseURL := firstNonEmpty(run.Spec.ProviderBaseURL, defaults.ProviderBaseURL, "http://192.168.17.116:11434/v1")
	maxVisits := run.Spec.MaxAgentVisits
	if maxVisits == 0 {
		maxVisits = 2
	}

	// Per-ticket repo clone on the data PVC to avoid concurrent runs
	// clobbering each other's git clone on the shared repo PVC.
	repoDir := fmt.Sprintf("/data/intake/%s/repo", ticket)
	intakeRoot := "/data/intake"
	triageRoot := "/data/triage"

	plan := newWorkflowPlan(run)

	labels := baseLabels(run)
	labels[LabelRole] = RoleRunner

	job := buildJobBase(run, defaults, TargetNamespace(run), jobName, labels)
	job.Spec.Template.Spec.ServiceAccountName = "criteria-runner"
	job.Spec.Template.Spec.InitContainers = []corev1.Container{
		repoCloneContainer(image, repoURL, repoDir, plan, defaults.LegacySecretVolumes),
	}
	job.Spec.Template.Spec.Containers = []corev1.Container{
		workflowRunnerContainer(run, image, repoDir, intakeRoot, triageRoot, providerBaseURL, maxVisits, defaults, plan),
	}
	job.Spec.Template.Spec.Volumes = plan.runnerVolumes(dataPVC, defaults.LegacySecretVolumes)
	plan.applyHostAffinity(job.Spec.Template.Labels, &job.Spec.Template.Spec)
	return job
}

// BuildAdapterJob constructs a dedicated adapter Job for the given kind.
func BuildAdapterJob(run *criteriav1.CriteriaRun, defaults Defaults, kind string) *batchv1.Job {
	jobName := AdapterJobName(run, kind)
	dataPVC := firstNonEmpty(defaults.DataPVC, "criteria-data")

	labels := baseLabels(run)
	labels[LabelRole] = RoleAdapter
	labels["criteria.brokenbots.dev/adapter-kind"] = kind

	plan := newWorkflowPlan(run)
	// Legacy run-duration adapter Jobs have no lifecycle event, so the
	// image resolves from the workflow object's override and the operator's
	// configured registry/tag defaults (CRI-214 M14).
	image := resolveAdapterImage(plan, events.LifecycleEvent{}, kind, defaults)

	hasSecrets := plan.hasSecrets()
	job := buildJobBase(run, defaults, TargetNamespace(run), jobName, labels)
	job.Spec.Template.Spec.AutomountServiceAccountToken = boolPtr(hasSecrets)
	if hasSecrets {
		// The OpenBao CSI provider authenticates the pod through its
		// service account token; adapter pods carrying declared secrets
		// therefore run under the criteria-runner service account.
		job.Spec.Template.Spec.ServiceAccountName = "criteria-runner"
	}
	job.Spec.Template.Spec.Containers = []corev1.Container{
		adapterContainer(kind, image, JobName(run), plan, adapterMemoryLimit(run)),
	}
	job.Spec.Template.Spec.Volumes = plan.adapterVolumes(dataPVC, true)
	plan.applyHostAffinity(job.Spec.Template.Labels, &job.Spec.Template.Spec)
	return job
}

func restrictedContainerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
}

func repoCloneContainer(image, repoURL, repoDir string, plan *workflowPlan, legacySecretVolumes bool) corev1.Container {
	return corev1.Container{
		Name:            "repo-clone",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: restrictedContainerSecurityContext(),
		Command: []string{
			"/bin/sh",
			"-c",
			`set -eu
WORKFLOW_GITHUB_TOKEN=""
if [ -r /home/criteria/secrets/workflow_github_token ]; then
    WORKFLOW_GITHUB_TOKEN=$(cat /home/criteria/secrets/workflow_github_token)
fi
if [ -z "$WORKFLOW_GITHUB_TOKEN" ]; then
    echo "WORKFLOW_GITHUB_TOKEN is required via /home/criteria/secrets/workflow_github_token" >&2
    exit 1
fi
if [ -z "$REPO_URL" ]; then
    echo "REPO_URL is required" >&2
    exit 1
fi
mkdir -p "$(dirname "$REPO_DIR")"
rm -rf "$REPO_DIR"
git config --global credential.https://github.helper '!gh auth git-credential'
# KB-219: wrap the clone in the shared bounded-backoff gh_retry whenever the
# workflow image ships a vendored copy (/workflows/<tree>/scripts/gh_retry.sh);
# images predating KB-219 keep the plain clone — honest fallback, nothing
# masked, and a TLS blip no longer kills the job pod at bootstrap.
_gh_retry_script=""
for _gh_retry_rel in workstream_handler_v1/scripts/gh_retry.sh.tftpl \
                     devops_triage_v1/scripts/gh_retry.sh.tftpl; do
    if [ -r "/workflows/${_gh_retry_rel}" ]; then
        _gh_retry_script="/workflows/${_gh_retry_rel}"
        break
    fi
done
if [ -n "$_gh_retry_script" ]; then
    . "${_gh_retry_script}"
    GH_TOKEN="$WORKFLOW_GITHUB_TOKEN" gh_retry gh repo clone "$REPO_URL" "$REPO_DIR"
    unset GH_TOKEN
else
    GH_TOKEN="$WORKFLOW_GITHUB_TOKEN" gh repo clone "$REPO_URL" "$REPO_DIR"
fi`,
		},
		Env: appendEnvDistinct([]corev1.EnvVar{
			{Name: "REPO_URL", Value: repoURL},
			{Name: "REPO_DIR", Value: repoDir},
		}, plan.volumeEnvs()),
		VolumeMounts: plan.cloneMounts(legacySecretVolumes),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resourceQuantity("512Mi"),
				corev1.ResourceCPU:    resourceQuantity("250m"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resourceQuantity("2Gi"),
				corev1.ResourceCPU:    resourceQuantity("1000m"),
			},
		},
	}
}

// baseBranchOrDefault resolves the env BASE_BRANCH: the run's (KB-154
// rendered) spec base-branch slice, or "main" — the jobbuilder default —
// when no config selected a branch.
func baseBranchOrDefault(spec string) string {
	if strings.TrimSpace(spec) != "" {
		return spec
	}
	return "main"
}

// operatorViewURL is the in-cluster boot-gate view endpoint the operator
// serves (cmd/operator --bootgate-view-addr). The service is created with
// the operator manifest (k8s/examples). The port follows the run-event
// proxy endpoint (KB-344 review remediation: both legs ride the same
// bootgate listener, so a non-default runEventsPort keeps the runner's
// boot-gate pre-check pointed at the real listener instead of the dangling
// hardcode); an empty proxy endpoint keeps the legacy 8082 default.
func operatorViewURL(ns, criteriaServerAddr string) string {
	port := "8082"
	if u, err := url.Parse(criteriaServerAddr); err == nil {
		if p := u.Port(); p != "" {
			port = p
		}
	}
	return "http://criteria-k8s-operator." + ns + ".svc.cluster.local:" + port + "/operator-view"
}

func workflowRunnerContainer(run *criteriav1.CriteriaRun, image, repoDir, intakeRoot, triageRoot, providerBaseURL string, maxVisits int, defaults Defaults, plan *workflowPlan) corev1.Container {
	env := []corev1.EnvVar{
		{Name: "TICKET_ID", Value: run.Spec.TicketID},
		// KB-234 operator leg: the boot gate's identity + operator-view URL.
		// The operator serves the view (cmd/operator bootgate-view-addr);
		// a runner whose CR turned terminal (or was deleted under it)
		// exits 0 before registering with castle.
		{Name: "CRITERIA_RUN_TICKET", Value: run.Spec.TicketID},
		{Name: "CRITERIA_RUN_JOB", Value: JobName(run)},
		// KB-234 operator leg: the boot gate's identity + operator-view URL.
		// The operator serves the view (cmd/operator bootgate-view-addr);
		// a runner whose CR turned terminal (or was deleted under it)
		// exits 0 before registering with castle. The port follows the
		// run-event proxy endpoint (KB-344 review remediation).
		{Name: "CRITERIA_OPERATOR_VIEW_URL", Value: operatorViewURL(run.Namespace, defaults.CriteriaServerAddr)},
		{Name: "REPO_URL", Value: run.Spec.RepoURL},
		{Name: "REPO_DIR", Value: repoDir},
		{Name: "INTAKE_ROOT", Value: intakeRoot},
		{Name: "TRIAGE_ROOT", Value: triageRoot},
		{Name: "BASE_BRANCH", Value: baseBranchOrDefault(run.Spec.BaseBranch)},
		{Name: "BUILD_CMD", Value: run.Spec.BuildCmd},
		{Name: "TEST_CMD", Value: run.Spec.TestCmd},
		{Name: "CI_GATE_CMD", Value: run.Spec.CIGateCmd},
		{Name: "TEST_REFS", Value: "both"},
		{Name: "MAIN_REF", Value: "origin/main"},
		{Name: "STABLE_REF", Value: ""},
		{Name: "DESIGN_INTENT_FILE", Value: ""},
		{Name: "REPRO_WORKFLOW_DIR", Value: ""},
		{Name: "ALLOW_DIRTY", Value: "false"},
		{Name: "MAX_AGENT_VISITS", Value: fmt.Sprintf("%d", maxVisits)},
		{Name: "PROVIDER_BASE_URL", Value: providerBaseURL},
		// CRITERIA_HOME on the shared data PVC: the engine's run state
		// (including rotated per-scope accept-token files) must be readable
		// by the per-scope adapter pods, which mount /data but have no other
		// view into the runner's container filesystem. The default
		// (~/.local/criteria) is container-local and the token_ref paths in
		// the lifecycle events would dangle for every adapter pod.
		//
		// Image-mode runners stay on the PVC (CRI-237): their engine is the
		// frozen pre-eae0181 workflow image, which emits token_ref without
		// accept_token, so the legacy file delivery — and a PVC-visible
		// CRITERIA_HOME — must survive until image mode is re-audited and
		// rolled. Source-mode runners (criteria-base >= eae0181) deliver
		// tokens on the wire and keep their engine state container-local.
		{Name: "CRITERIA_HOME", Value: "/data/criteria"},
		{Name: "JOB_NAME", Value: JobName(run)},
		{
			Name: "POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "status.podIP",
				},
			},
		},
	}
	// Debug-only events mirror (CRI-136): the env var is only injected when
	// the operator is explicitly configured with a debug events path, so the
	// default runner writes no events.ndjson anywhere.
	if defaults.DebugEventsFile != "" {
		env = append(env, corev1.EnvVar{Name: "EVENTS_FILE", Value: defaults.DebugEventsFile})
	}
	if defaults.CriteriaServerAddr != "" {
		env = append(env, corev1.EnvVar{Name: "CASTLE_ADDR", Value: defaults.CriteriaServerAddr})
	}
	// KB-344: the CR name rides with the run so the runner's engine
	// registers with the operator's run-event proxy under the identity the
	// proxy attributes envelopes by. The engine's criteria binary takes it
	// through --name (runner.sh).
	env = append(env, corev1.EnvVar{Name: "CRITERIA_RUN_NAME", Value: run.GetName()})
	// KB-344 review remediation: the per-run proxy enrollment token — the
	// engine's bootstrap credential for the operator's run-event proxy
	// (--server-bootstrap-token in the runner scripts), which binds the
	// proxy's Register to the pod serving this run. Proxy-scoped and
	// stamped on the CR by the proxy's Enroll; never a castle credential.
	if tok := run.GetAnnotations()[AnnotationProxyEnrollToken]; tok != "" {
		env = append(env, corev1.EnvVar{Name: "CRITERIA_PROXY_ENROLLMENT_TOKEN", Value: tok})
	}
	env = appendEnvDistinct(env, plan.runnerEnvs())
	// KB-431: the resolved adapter memory limit, so the session-side can
	// observe the headroom its adapters are scheduled with.
	env = appendEnvDistinct(env, adapterMemoryLimitEnv(run))

	return corev1.Container{
		Name:            RunnerContainerName,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: restrictedContainerSecurityContext(),
		Command:         []string{"/opt/criteria-pod-adapter/runner.sh"},
		Env:             env,
		VolumeMounts:    plan.runnerMounts(defaults.LegacySecretVolumes),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resourceQuantity("2Gi"),
				corev1.ResourceCPU:    resourceQuantity("1000m"),
			},
			Limits: corev1.ResourceList{
				// KB-431: the runner rides the run's resolved adapter memory
				// limit (default 8Gi); requests stay fixed so scheduling is
				// unchanged. Heavy repos (KB-421 claude-agent, OOMKilled at
				// 8Gi) need the headroom too.
				corev1.ResourceMemory: adapterMemoryLimit(run),
				corev1.ResourceCPU:    resourceQuantity("4000m"),
			},
		},
	}
}

func adapterContainer(kind, image, runnerJobName string, plan *workflowPlan, memLimit resource.Quantity) corev1.Container {
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceMemory: resourceQuantity("512Mi"),
			corev1.ResourceCPU:    resourceQuantity("250m"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resourceQuantity("2Gi"),
			corev1.ResourceCPU:    resourceQuantity("1000m"),
		},
	}
	if kind == "copilot" {
		resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resourceQuantity("2Gi"),
				corev1.ResourceCPU:    resourceQuantity("500m"),
			},
			Limits: corev1.ResourceList{
				// CRI-272: the 4Gi cap OOM-killed the adapter mid-tool on
				// memory-heavy workloads (npm ci + full test baseline + Go
				// builds in one sandbox), which surfaced as the copilot
				// session-death crash family. Base 8Gi; KB-431 lets the run
				// resolve it higher (KB-421 claude-agent needs 12Gi).
				corev1.ResourceMemory: memLimit.DeepCopy(),
				corev1.ResourceCPU:    resourceQuantity("2000m"),
			},
		}
	}
	if kind == "shell" {
		// KB-95 (2026-10-07): the per-repo ci gate (KB-103 ciGateCmd) runs the
		// full build/lint/validate/test baseline INSIDE the shell adapter's
		// session. The 2Gi limit OOM-killed the adapter 4.5 minutes into
		// `go build`+`golangci-lint` (run a3746db4: session EOF crash = the
		// CRI-272 family, the same reason copilot was raised to 8Gi).
		// Requests stay at 512Mi so scheduling is unchanged; the limit is
		// burst headroom only.
		resources.Limits = corev1.ResourceList{
			corev1.ResourceMemory: memLimit.DeepCopy(),
			corev1.ResourceCPU:    resourceQuantity("2000m"),
		}
	}

	return corev1.Container{
		Name:            fmt.Sprintf("adapter-%s", kind),
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: restrictedContainerSecurityContext(),
		Command:         []string{"/opt/criteria-pod-adapter/adapter.sh"},
		Env: appendEnvDistinct([]corev1.EnvVar{
			{Name: "ADAPTER_KIND", Value: kind},
			{Name: "CRITERIA_RUN_JOB_NAME", Value: runnerJobName},
		}, plan.adapterEnvs()),
		VolumeMounts: plan.adapterMounts(true),
		Resources:    resources,
	}
}

func dataVolume(pvc string) corev1.Volume {
	return corev1.Volume{
		Name: dataVolumeName,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc},
		},
	}
}

func csiVolume(name, spc string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			CSI: &corev1.CSIVolumeSource{
				Driver:   "secrets-store.csi.k8s.io",
				ReadOnly: boolPtr(true),
				VolumeAttributes: map[string]string{
					"secretProviderClass": spc,
				},
			},
		},
	}
}

func scriptsVolume() corev1.Volume {
	return corev1.Volume{
		Name: scriptsVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "pod-adapter-scripts"},
				DefaultMode:          int32Ptr(0755),
			},
		},
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func boolPtr(b bool) *bool    { return &b }
func intPtr(i int32) *int32   { return &i }
func int32Ptr(i int32) *int32 { return &i }
func int64Ptr(i int64) *int64 { return &i }
func resourceQuantity(q string) resource.Quantity {
	return resource.MustParse(q)
}

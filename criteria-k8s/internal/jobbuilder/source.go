// Source-mode job construction (CRI-231, ADR-0005 D1/D2). When the run's
// spec carries a workflowSource, the runner does not execute a baked
// /workflows tree: it executes on a base/provided image, fetches the
// declared workflow source at run time, and applies it — mirroring the
// criteria-base entrypoint contract (CRI-230). The URL is content; the
// image is the process. Run provenance is recorded at admission on both
// sides of the path (CRI-232): the criteria binary's run-metadata
// publisher (CRI-225) records the resolver's origin under
// CRITERIA_HOME/runs/<run-id>/ keyed by the run id it mints inside the
// apply, and the runner records the k8s-side origin — the declared source
// (redacted), the ref pin, and the url+image process image — under
// CRITERIA_HOME/runs/<job-name>/, so provenance survives runs that fail
// before the binary admits anything and carries what only the k8s path
// knows.

package jobbuilder

import (
	"encoding/json"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
)

// CriteriaBaseImageDefault is the source-mode fallback when neither the run
// spec nor the operator declares an image: the CRI-230 minimal criteria
// base image. The Makefile's CRITERIA_BASE_IMAGE variable mirrors the name.
const CriteriaBaseImageDefault = "localhost:5000/criteria-base:dev"

// sourceCriteriaHomeRoot is the data-PVC-scoped root of the source-mode
// engine state (CRI-303): the runner mounts the data PVC at /data, so run
// state placed here survives a runner-container restart, which a
// container-local path cannot. Image mode keeps its own /data/criteria root
// (frozen pre-eae0181 engine, legacy token-file delivery) untouched; the
// two roots never share state.
const sourceCriteriaHomeRoot = "/data/criteria-home"

// sourceCriteriaHome renders the per-run CRITERIA_HOME for a source-mode
// runner: the data PVC root scoped by the runner job name, mirroring the
// WORKFLOW_ORIGIN_METADATA runs/<JOB_NAME> layout so concurrent runs on the
// shared PVC never collide.
func sourceCriteriaHome(jobName string) string {
	return fmt.Sprintf("%s/%s", sourceCriteriaHomeRoot, jobName)
}

// sourceRunnerScript is the inline runner contract for source-mode runs. It
// implements the criteria-base entrypoint semantics (CRI-230) so url-only
// and url+image runs behave identically — the image only changes which
// binary serves the apply:
//
//   - fail fast when the image lacks the criteria binary (a provided
//     process image without it cannot run the fetched workflow);
//   - fail closed on an undeclared workflow source (D2: no baked tree to
//     fall back to);
//   - verify CRITERIA_HOME is a writable directory before any fetch;
//   - record the workflow origin into run metadata at admission (CRI-232),
//     degrading to a warning on failure: provenance recording must not
//     fail the run it describes;
//   - apply WORKFLOW_URL, pinning WORKFLOW_REF when declared (CRI-226).
//
// Discovery publishing is host-only: per-scope adapter pods learn the
// runner's dial address from the shared host file (CRITERIA_REMOTE_HOST is
// never set by the operator for legacy engines), while the digest and the
// accept token arrive through the operator's env (event digest; and the
// accept token itself once the runner emits it, CRI-237 — engine-rotated
// token files under CRITERIA_HOME remain the delivery channel only for
// pre-eae0181 engines). Source mode never substitutes image-mode token
// placeholders into a fetched tree.
const sourceRunnerScript = `set -eu

criteria_bin="${CRITERIA_BIN:-/usr/local/bin/criteria}"
if ! [ -x "$criteria_bin" ]; then
    echo "criteria binary $criteria_bin not found or not executable: source-mode runs require an image carrying the criteria binary" >&2
    exit 69
fi

workflow_url="${WORKFLOW_URL-}"
if [ "$(printf '%s' "$workflow_url" | tr -d '[:space:]')" = "" ]; then
    echo "WORKFLOW_URL is not set: source-mode runs require a declared workflow source (there is no baked /workflows tree to fall back to)" >&2
    exit 64
fi

criteria_home="${CRITERIA_HOME:-${HOME:-/tmp}/.local/criteria}"
if ! mkdir -p "$criteria_home" 2>/dev/null || [ ! -w "$criteria_home" ]; then
    echo "CRITERIA_HOME $criteria_home is not a directory writable by the runner uid" >&2
    exit 70
fi
# The engine keeps run state (CRI-125 step checkpoints, run metadata, the
# workflow cache) under CRITERIA_HOME. The operator points source-mode
# CRITERIA_HOME at a per-run directory on the shared data PVC, scoped by
# JOB_NAME (CRI-303), so the state survives a runner-container restart
# within the pod: the restarted entrypoint's resumeInFlightRuns finds the
# CRI-125 checkpoints and reattaches to the in-flight run instead of
# replaying fresh. Adapter tokens still ride the wire (CRI-237): the PVC
# copy is restart survivability, not token sharing. Export the verified
# path so criteria uses the same home even when the container env did not
# declare one.
export CRITERIA_HOME

# CRI-232: record the run's workflow origin into run metadata at admission,
# keyed by job name under the criteria state's runs/ layout. The criteria
# binary's CRI-225 publisher keys its own origin record (the resolver's
# source and ref) by the run id it mints inside the apply; this job-keyed
# record adds what only the k8s path knows — the declared origin (source
# pre-redacted by the operator, the ref pin) and the url+image process
# image — and survives runs that fail before the binary admits anything.
# WORKFLOW_ORIGIN_METADATA is operator-built JSON with the source already
# redacted; the raw URL is never echoed here.
if [ -n "${JOB_NAME:-}" ] && [ -n "${WORKFLOW_ORIGIN_METADATA:-}" ]; then
    origin_dir="$criteria_home/runs/${JOB_NAME}"
    if ! (umask 077 && mkdir -p "$origin_dir" && printf '%s' "$WORKFLOW_ORIGIN_METADATA" > "$origin_dir/run-metadata.json"); then
        echo "warning: could not record workflow origin metadata under $criteria_home/runs/$JOB_NAME" >&2
    fi
fi

# Publish the runner's routable dial address for per-scope adapter pods
# polling the shared discovery directory. Only the host is published: the
# digest is carried per pod by the operator's env, and accept-tokens are
# rotated by the engine into CRITERIA_HOME files. 7778 is the shim's
# conventional port for k8s-runs workflows (adapters.chcl listen default).
run_dir=""
run_dir_root="${CRITERIA_RUN_DIR_ROOT:-/data/.criteria/runs}"
if [ -n "${JOB_NAME:-}" ] && [ -n "${POD_IP:-}" ]; then
    run_dir="$run_dir_root/$JOB_NAME"
    mkdir -p "$run_dir"
    printf '%s' "${POD_IP}:7778" > "$run_dir/host"
    trap 'rm -rf "$run_dir"' EXIT
fi

# Workflow variables: source-mode runs get the operator-side runtime values
# as workflow vars via --var (raw strings; the engine applies each declared
# variable type later). Without this bridge a fetched workflow's required
# string variables (e.g. var.ticket_id in kanboard_develop_v1) are null at
# compile time and the first templatefile(... shellquote(var.ticket_id))
# step fails with "shellquote: invalid value; expected string" — every
# earlier URL-mode run died at the per-scope digest handshake before any
# step executed, which masked this layer. Secret variables stay out of
# env/argv: the workflow HCL keeps direct var.<name> bindings and the
# runner passes file: OriginRefs (--var below); the engine's
# resolveSecretVarOrigins reads them through the secrets provider stack
# (FileProvider) at run start and delivers the values to adapters over
# OpenSession (D69). No jq is required: --var takes raw key=value strings.
set -- apply "$workflow_url" \
    --var "ticket_id=${TICKET_ID-}" \
    --var "repo_dir=${REPO_DIR:-/data/intake/${TICKET_ID:-}/repo}" \
    --var "intake_root=${INTAKE_ROOT:-/data/intake}" \
    --var "triage_root=${TRIAGE_ROOT:-/data/triage}" \
    --var "base_branch=${BASE_BRANCH:-main}" \
    --var "build_cmd=${BUILD_CMD:-}" \
    --var "test_cmd=${TEST_CMD:-}" \
    --var "ci_gate_cmd=${CI_GATE_CMD:-}" \
    --var "adapter_memory_limit=${ADAPTER_MEMORY_LIMIT:-8Gi}" \
    --var "provider_base_url=${PROVIDER_BASE_URL:-}"
workflow_ref="${WORKFLOW_REF-}"
if [ "$(printf '%s' "$workflow_ref" | tr -d '[:space:]')" != "" ]; then
    set -- "$@" --workflow-ref "$workflow_ref"
fi

# Server mode (CRI-133/134): publish run lifecycle to castle when
# configured. KB-344: the endpoint is the operator's run-event proxy
# (CASTLE_ADDR names the operator's svc), so run pods dial the operator,
# never castle. CRITERIA_RUN_NAME carries the CriteriaRun CR name for the
# proxy's run attribution; present whenever server mode is configured.
# Castle dev mode serves plaintext; the engine refuses
# plaintext connections to non-loopback hosts unless TLS is explicitly
# disabled (CRI-138).
: "${CASTLE_ADDR:=}"
: "${CRITERIA_RUN_NAME:=}"
if [ -n "$CASTLE_ADDR" ]; then
    export CRITERIA_SERVER_TLS=disable
    set -- "$@" --server "$CASTLE_ADDR"
    if [ -n "$CRITERIA_RUN_NAME" ]; then
        set -- "$@" --name "$CRITERIA_RUN_NAME"
    fi
    # KB-344 review remediation: the proxy enforces per-run enrollment —
    # the engine presents the CR-stamped, proxy-scoped token as its
    # bootstrap credential (X-Server-Bootstrap on Register). Absent
    # (lane posture without enrollment) the flag is not passed at all.
    : "${CRITERIA_PROXY_ENROLLMENT_TOKEN:=}"
    if [ -n "$CRITERIA_PROXY_ENROLLMENT_TOKEN" ]; then
        set -- "$@" --server-bootstrap-token "$CRITERIA_PROXY_ENROLLMENT_TOKEN"
    fi
fi

# Debug-only events mirror (CRI-136): unset keeps the run castle-only.
: "${EVENTS_FILE:=}"
if [ -n "$EVENTS_FILE" ]; then
    set -- "$@" --events-file "$EVENTS_FILE"
fi

# Foreground (not exec) so the EXIT trap still cleans the discovery dir and
# the runtime vars file; set -e propagates the criteria exit status as the
# container exit code. Secret variables ride as file: OriginRefs per D69 —
# only mount paths appear in argv, values reach adapters over OpenSession.
# The pair set is derived from the declared secrets (CRITERIA_SECRET_VARS,
# newline-separated varname=absfile) so every workflow's secret vars arrive,
# not just the ones a maintained hardcoded list would cover. The loop runs in
# a subshell and appends into the vars file read back below: a piped while
# cannot mutate the parent's argv.
secret_vars="${CRITERIA_SECRET_VARS-}"
: > "$criteria_home/secret-vars.args"
printf '%s\n' "$secret_vars" | while IFS= read -r pair; do
    [ -n "$pair" ] || continue
    case "$pair" in
        *=file:/*)
            # KB-385: the varname must be the tree's lowercase secret var;
            # the engine binds --var by exact name, so a SCREAMING pair
            # never resolves. The builder derives lowercase names, but an
            # out-of-band producer would be silently ignored by the engine
            # — surface it instead of passing it down blind.
            pairname=${pair%%=*}
            case "$pairname" in
                *[A-Z]*)
                    echo "warning: CRITERIA_SECRET_VARS pair name is not lowercase: '$pairname' — the engine binds --var by exact name, so this SCREAMING pair never resolves into the tree's lowercase secret vars" >&2
                    ;;
            esac
            ;;
        *) echo "CRITERIA_SECRET_VARS entry is not a file: OriginRef: '$pair'" >&2; exit 66 ;;
    esac
    printf '%s\n' "$pair" >> "$criteria_home/secret-vars.args"
done
if [ -s "$criteria_home/secret-vars.args" ]; then
    while IFS= read -r pair; do
        set -- "$@" --var "$pair"
    done < "$criteria_home/secret-vars.args"
    rm -f "$criteria_home/secret-vars.args"
fi

set +e
"$criteria_bin" "$@" --output concise
engine_exit=$?
set -e
# KB-227/KB-251: the engine's stable awaiting-human exit (6) is a DELIBERATE
# park, not a failure — the pod's OnFailure restart policy must not replay a
# parked run. The verdict already lives on the CR/wire; exit 0 and stop.
if [ "$engine_exit" -eq 6 ]; then
    echo "run parked at awaiting_human; no restart (KB-227)"
    exit 0
fi
exit "$engine_exit"
`

// buildSourceRunnerJob constructs the runner Job for a spec.workflowSource
// run. Runs that declare a repo-under-test (spec.repoUrl set) get the
// per-ticket repo-clone init container; runs that declare none — a
// self-contained scan, a fan-out without a repo-under-test — start with no
// init container at all (KB-7): the clone script fails closed unless a
// workflow token file exists AND REPO_URL is set, so an unconditional clone
// blocked every repo-less run before its first step. The base image ships no
// gh and the workflow source is content, so a fetched workflow that needs
// the ticket repository clones it itself; the init container exists to
// pre-populate the /data/intake/<TICKET>/repo path the runner script bridges
// into var.repo_dir for repo-bearing workflows (e.g. kanboard_develop_v1).
// The
// workflow object's declared volumes, secrets, and env still render through
// the plan, so url+image runs of a workflow-library object carry the same
// storage surface as their image-mode counterparts.
func buildSourceRunnerJob(run *criteriav1.CriteriaRun, defaults Defaults) *batchv1.Job {
	jobName := JobName(run)
	dataPVC := firstNonEmpty(defaults.DataPVC, "criteria-data")
	providerBaseURL := firstNonEmpty(run.Spec.ProviderBaseURL, defaults.ProviderBaseURL, "http://192.168.17.116:11434/v1")
	maxVisits := run.Spec.MaxAgentVisits
	if maxVisits == 0 {
		maxVisits = 2
	}

	plan := newWorkflowPlan(run)

	labels := baseLabels(run)
	labels[LabelRole] = RoleRunner

	job := buildJobBase(run, defaults, TargetNamespace(run), jobName, labels)
	job.Spec.Template.Spec.ServiceAccountName = "criteria-runner"
	// Source-mode runs that need the ticket repository (e.g. the kanboard
	// develop tree drives git fetch/worktree/pr steps against var.repo_dir)
	// get the same
	// per-ticket clone the image-mode runner has always had: the per-ticket
	// /data/intake/<TICKET>/repo path, cloned by an init container before the
	// runner starts. Image-mode clones use the baked image (gh + git); source
	// mode clones on the base image, which carries git but no gh — clone with
	// plain git and a token-inited credential store instead of gh.
	// Workflows that never touch the repo (triage, intake, self-contained
	// scans) ignore repo_dir, and a run with no repoUrl declares exactly
	// that: skip the clone so the run can start at all (KB-7).
	var initContainers []corev1.Container
	if run.Spec.RepoURL != "" {
		initContainers = append(initContainers, sourceRepoCloneContainer(run, sourceModeImage(run, defaults), plan, defaults.LegacySecretVolumes))
	}
	job.Spec.Template.Spec.InitContainers = initContainers
	job.Spec.Template.Spec.Containers = []corev1.Container{
		sourceRunnerContainer(run, sourceModeImage(run, defaults), providerBaseURL, maxVisits, defaults, plan),
	}
	job.Spec.Template.Spec.Volumes = plan.runnerVolumes(dataPVC, defaults.LegacySecretVolumes)
	plan.applyHostAffinity(job.Spec.Template.Labels, &job.Spec.Template.Spec)
	return job
}

// sourceModeImage resolves the source-mode process image: spec.image is the
// url+image process image, the operator's CRITERIA_BASE_IMAGE the url-only
// default. Image-mode defaults.Image (the baked workflow image) is
// deliberately not consulted — it carries the baked tree, not the criteria
// binary contract (CRI-230).
func sourceModeImage(run *criteriav1.CriteriaRun, defaults Defaults) string {
	return firstNonEmpty(run.Spec.Image, defaults.CriteriaBaseImage, CriteriaBaseImageDefault)
}

// workflowOriginMetadata is the k8s-path run metadata record the source-mode
// runner writes at admission (CRI-232): runs/<job>/run-metadata.json under
// CRITERIA_HOME, alongside the criteria binary's own CRI-225 record under
// runs/<run-id>/. Every recorded field is credential-free: the source is
// stored through RedactWorkflowSource (the criteria binary's
// redactSourceForLog rules, pinned by tests).
type workflowOriginMetadata struct {
	// Job is the k8s runner job name keying the record.
	Job string `json:"job"`
	// Source is the declared workflow source with userinfo credentials
	// redacted.
	Source string `json:"source"`
	// ResolvedRef is the declared workflow ref pin (CRI-226): the resolver
	// must match it exactly or refuse to run, so for pinned runs it is the
	// resolved ref. Unpinned runs omit it; the criteria binary's
	// runs/<run-id>/ record carries the resolver's ref there.
	ResolvedRef string `json:"resolved_ref,omitempty"`
	// Image is the url+image process image reference (ADR-0005 D6): what
	// only the k8s path knows. Empty in url-only mode.
	Image string `json:"image,omitempty"`
}

// RedactWorkflowSource mirrors the criteria binary's redactSourceForLog
// (workflow.RedactSource at the pinned criteria commit, CRI-225): it masks
// URL userinfo credentials in the authority component so a
// credential-bearing workflow source never reaches the recorded origin or
// the logs. Sources without a "://" separator (local paths, scp-style git
// forms) are returned unchanged; an "@" later in the path or query is not
// mistaken for a userinfo delimiter.
func RedactWorkflowSource(source string) string {
	idx := strings.Index(source, "://")
	if idx == -1 {
		return source
	}
	rest := source[idx+3:]
	// The userinfo delimiter can only appear in the authority component,
	// which ends at the first "/", "?" or "#"; an "@" later in the path
	// must not be mistaken for one. Within the authority, the first "@"
	// is the delimiter (userinfo cannot contain a literal "@").
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end != -1 {
		authority = rest[:end]
	}
	at := strings.Index(authority, "@")
	if at == -1 {
		return source
	}
	return source[:idx+3] + "redacted@" + rest[at+1:]
}

// workflowOriginRecord builds the JSON origin record the source-mode runner
// records into run metadata at admission (CRI-232). The source is recorded
// redacted; the image reference is recorded only in url+image mode, where
// spec.image is the process image. The record is passed to the runner
// verbatim (WORKFLOW_ORIGIN_METADATA) so the shell never touches the raw
// source or builds JSON itself.
func workflowOriginRecord(run *criteriav1.CriteriaRun, jobName string, source *criteriav1.RunWorkflowSource) string {
	rec := workflowOriginMetadata{
		Job:         jobName,
		Source:      RedactWorkflowSource(source.URL),
		ResolvedRef: source.Ref,
		Image:       run.Spec.Image,
	}
	b, _ := json.Marshal(rec)
	return string(b)
}

// sourceRepoCloneContainer builds the per-ticket repo clone init container
// for source-mode runs (mirrors image-mode repoCloneContainer): the
// workflow's var.repo_dir contract expects a valid git clone with origin
// set, whether the run is image-mode or URL-mode. The base image carries
// git and ca-certificates but no gh, so authentication uses a plain git
// credential store seeded from the mounted workflow token instead of
// `gh auth git-credential`.
func sourceRepoCloneContainer(run *criteriav1.CriteriaRun, image string, plan *workflowPlan, legacySecretVolumes bool) corev1.Container {
	repoURL := run.Spec.RepoURL
	repoDir := fmt.Sprintf("/data/intake/%s/repo", run.Spec.TicketID)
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
# REUSE a valid existing clone for the same origin instead of rm -rf + clone:
# a refire while a previous run's adapter pods still hold the repo dir as
# their working directory turns rm -rf into a cross-run deletion race (the
# live session's getcwd fails and every git step of the still-running run
# dies with "not a git repository"). Refresh an existing clone with a fetch;
# clone only when the directory is missing or not a valid repository.
if git -C "$REPO_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1 \
    && [ "$(git -C "$REPO_DIR" config --get remote.origin.url)" = "https://github.com/$REPO_URL.git" ]; then
    git -C "$REPO_DIR" fetch --prune origin 2>&1 || true
    echo "reusing existing clone at $REPO_DIR"
    exit 0
fi
rm -rf "$REPO_DIR"
git config --global credential.helper 'store'
printf 'https://x-access-token:%s@github.com\n' "$WORKFLOW_GITHUB_TOKEN" > "$HOME/.git-credentials"
git clone "https://github.com/$REPO_URL.git" "$REPO_DIR"
rm -f "$HOME/.git-credentials"`,
		},
		Env: appendEnvDistinct([]corev1.EnvVar{
			{Name: "REPO_URL", Value: repoURL},
			{Name: "REPO_DIR", Value: repoDir},
			{Name: "HOME", Value: "/tmp"},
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

func sourceRunnerContainer(run *criteriav1.CriteriaRun, image, providerBaseURL string, maxVisits int, defaults Defaults, plan *workflowPlan) corev1.Container {
	source := run.Spec.WorkflowSource
	env := []corev1.EnvVar{
		{Name: "TICKET_ID", Value: run.Spec.TicketID},
		{Name: "REPO_URL", Value: run.Spec.RepoURL},
		{Name: "JOB_NAME", Value: JobName(run)},
		{Name: "PROVIDER_BASE_URL", Value: providerBaseURL},
		{Name: "MAX_AGENT_VISITS", Value: fmt.Sprintf("%d", maxVisits)},
		// CRITERIA_HOME on the shared data PVC, scoped to this run by
		// JOB_NAME (CRI-303): the engine's run state — CRI-125 step
		// checkpoints, run metadata, the workflow cache — must survive a
		// runner-container restart (the OnFailure restart policy wipes the
		// container writable layer), so the restarted entrypoint's
		// resumeInFlightRuns finds the checkpoints and reattaches to the
		// in-flight run (CRI-125) instead of replaying fresh. The JOB_NAME
		// subdirectory mirrors the WORKFLOW_ORIGIN_METADATA
		// runs/<JOB_NAME> layout and keeps concurrent runs on the shared
		// PVC from colliding. The path is fixed so the runner script's
		// writability check and the engine agree regardless of the image's
		// own HOME.
		//
		// Tokens still ride the wire (CRI-237): the operator delivers the
		// accept token to adapter pods over the shim channel, and no
		// adapter reads anything under this path — the token files the
		// engine keeps here are engine-internal legacy delivery, exercised
		// only by image-mode engines under /data/criteria.
		{Name: "CRITERIA_HOME", Value: sourceCriteriaHome(JobName(run))},
		// Triage workflows default triage_root to a container-local /tmp
		// path; agents bound to it run in per-scope adapter pods that share
		// only the data PVC, so the root must live on the PVC (CRI-264).
		{Name: "TRIAGE_ROOT", Value: "/data/triage"},
		// KB-103: the rendered per-repo command overrides reach the
		// entrypoint like the image mode's runner env does, and the
		// entrypoint bridges them into --var build_cmd/test_cmd/ci_gate_cmd
		// below (closes the stamped-but-unconsumed gap: these spec fields
		// were stamped but never consumed by a source-mode runner).
		// KB-154: the rendered release branch bridges the same way into
		// --var base_branch; "main" keeps the pre-config default.
		{Name: "BUILD_CMD", Value: run.Spec.BuildCmd},
		{Name: "TEST_CMD", Value: run.Spec.TestCmd},
		{Name: "CI_GATE_CMD", Value: run.Spec.CIGateCmd},
		{Name: "BASE_BRANCH", Value: baseBranchOrDefault(run.Spec.BaseBranch)},
		// KB-234 operator leg: the boot gate's identity + operator-view URL
		// (the CR's phase gate at every server-mode boot).
		{Name: "CRITERIA_RUN_TICKET", Value: run.Spec.TicketID},
		{Name: "CRITERIA_RUN_JOB", Value: JobName(run)},
		{Name: "CRITERIA_OPERATOR_VIEW_URL", Value: operatorViewURL(run.Namespace, defaults.CriteriaServerAddr)},
		{Name: "WORKFLOW_URL", Value: source.URL},
	}
	if source.Ref != "" {
		env = append(env, corev1.EnvVar{Name: "WORKFLOW_REF", Value: source.Ref})
	}
	// CRI-232: the runner records the workflow origin into run metadata at
	// admission; the operator supplies the record (source already redacted,
	// url+image process image included) so the shell only writes it.
	env = append(env, corev1.EnvVar{
		Name:  "WORKFLOW_ORIGIN_METADATA",
		Value: workflowOriginRecord(run, JobName(run), source),
	})
	env = append(env, corev1.EnvVar{
		Name: "POD_IP",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "status.podIP",
			},
		},
	})
	if defaults.DebugEventsFile != "" {
		env = append(env, corev1.EnvVar{Name: "EVENTS_FILE", Value: defaults.DebugEventsFile})
	}
	if defaults.CriteriaServerAddr != "" {
		env = append(env, corev1.EnvVar{Name: "CASTLE_ADDR", Value: defaults.CriteriaServerAddr})
	}
	// KB-344: the CR name rides with the run so the runner's engine
	// registers with the operator's run-event proxy under the identity the
	// proxy attributes envelopes by.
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
	// KB-431: the resolved adapter memory limit, same as image mode.
	env = appendEnvDistinct(env, adapterMemoryLimitEnv(run))
	// D69: the entrypoint derives its secret --var pairs from the declared
	// secrets (see secretVarBindings); newline-separated varname=absfile.
	env = append(env, corev1.EnvVar{Name: "CRITERIA_SECRET_VARS", Value: secretVarBindings(plan)})
	// KB-369: the engine's file provider confines reads to the default secrets
	// dir plus the declared secret mounts. Both lists derive from the same
	// plan.secrets entries, so the declared roots and the file: origin set can
	// never drift apart.
	env = append(env, corev1.EnvVar{Name: "CRITERIA_SECRET_FILE_ROOTS", Value: trustedSecretFileRoots(plan)})

	return corev1.Container{
		Name:            RunnerContainerName,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: restrictedContainerSecurityContext(),
		Command:         []string{"/bin/sh", "-c", sourceRunnerScript},
		Env:             env,
		VolumeMounts:    plan.runnerMounts(defaults.LegacySecretVolumes),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resourceQuantity("2Gi"),
				corev1.ResourceCPU:    resourceQuantity("1000m"),
			},
			Limits: corev1.ResourceList{
				// KB-431: the source-mode runner rides the run's resolved
				// adapter memory limit (default 8Gi); requests stay fixed so
				// scheduling is unchanged.
				corev1.ResourceMemory: adapterMemoryLimit(run),
				corev1.ResourceCPU:    resourceQuantity("4000m"),
			},
		},
	}
}

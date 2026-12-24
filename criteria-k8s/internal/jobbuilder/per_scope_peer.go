package jobbuilder

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/events"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PerScopePeerContainerName is the single container hosted by every (scope,
// environment) peer pod. Co-location is resolved by the engine's multi-adapter
// manifest (KB-213), not by container membership, so the container name is
// constant: there is exactly one per pod, and it must never change for
// membership drift (pod container sets are immutable).
const PerScopePeerContainerName = "criteria-peer"

// PerScopePeerPodName is the deterministic pod name for the ONE pod
// co-locating the adapters of one (scope, environment) pair (KB-214): the
// pod runs a SINGLE container whose ENTRYPOINT is the criteria peer
// (Dockerfile.peer images), hosting every adapter kind of the pair behind
// the engine's multi-adapter manifest (KB-213). The name pins the owning
// job, the scope id, and the environment identity, so a re-provision of the
// same pair reconciles the same object. The -peer- middle segment keeps
// the name in its own family, away from both the retired CRI-234 group-pod
// names and the per-adapter fallback names, so a rollout evicts the old
// shapes by name without any spec comparison.
// EnvAdapters is the engine multi-adapter manifest env name
// (internal/peer/config.go EnvAdapters).
const EnvAdapters = "CRITERIA_REMOTE_ADAPTERS"

// perScopePodNameLimit is the Kubernetes object-name length limit.
const perScopePodNameLimit = 63

// peerPodNameSegment joins the job-name prefix and the scope hash in a
// per-scope peer pod name.
const peerPodNameSegment = "-peer-"

// perScopeJobPrefixMax caps the job-name prefix of every per-scope pod name
// when the assembled name would exceed the 63-character object-name limit
// (KB-346): 24 + len("-peer-") + 12 + 1 + 12 = 55, so BOTH discriminating
// hash suffixes survive no matter how long the job name is. Dispatch-lane
// CriteriaRun names are <ticket>-<timestamp>-<suffix> (54+ characters), and
// the old right-trim-at-63 dropped exactly the hashes — every (scope,
// environment) group of a long-named run desired the SAME truncated name,
// the desired map keyed by name let map order pick one winner, the create
// path saw the name existing and silently skipped the rest, and the
// kb-342-1793682106 develop run died scope_session_pending waiting for
// peer pods that never existed. The cap applies ONLY in the overflow case:
// names the pre-KB-346 derivation left untrimmed stay byte-identical, so no
// live pod is renamed (the reconcile deletes undesired pod names —
// KB-253 pod-identity churn).
const perScopeJobPrefixMax = 24

// perScopeJobPrefix sanitizes the owning job's name and caps it ONLY when
// the assembled per-scope pod name would exceed the 63-character
// object-name limit: reserve is the number of bytes that follow the prefix
// in the assembled name ("-peer-"+12+1+12 or "-adp-"+kind+1+12). Under the
// limit the FULL sanitized job name is used, so names the pre-KB-346
// derivation left untrimmed stay byte-identical; over it the prefix caps at
// perScopeJobPrefixMax so both hash suffixes always fit. JobName rides a
// label value or the run name, both unbounded.
func perScopeJobPrefix(run *criteriav1.CriteriaRun, reserve int) string {
	job := safeObjectName(JobName(run))
	if len(job)+reserve <= perScopePodNameLimit {
		return job
	}
	// The overflow branch is reachable with a job name SHORTER than the
	// cap: a long sanitized adapter kind can push the assembled name past
	// 63 on its own (the adapter path passes reserve = 5 +
	// len(sanitizedKind) + 1 + 12, unbounded by perScopeJobPrefixMax).
	// Clamp before slicing — a shorter job keeps its full name (the old
	// safeObjectName bounding).
	prefix := job
	if len(prefix) > perScopeJobPrefixMax {
		prefix = prefix[:perScopeJobPrefixMax]
	}
	// safeObjectName guarantees a non-empty, hyphen-free-edged DNS string,
	// so the capped prefix keeps its leading bytes and only interior
	// dangling hyphens need trimming.
	return strings.TrimRight(prefix, "-")
}

// keepSuffixBytes caps a per-scope pod name at 63 characters without ever
// right-trimming (KB-346): any residual overflow is cut from the LEFT, so
// the rightmost discriminating bytes — the hash suffixes — always survive.
// The capped job prefix keeps peer names at <= 55 characters, so this never
// fires for them; the per-adapter name only reaches it for a pathologically
// long adapter kind, where losing job-name bytes beats losing the scope
// hash.
func keepSuffixBytes(base string) string {
	if len(base) <= perScopePodNameLimit {
		return base
	}
	return trimHyphens(base[len(base)-perScopePodNameLimit:])
}

func PerScopePeerPodName(run *criteriav1.CriteriaRun, scopeID, environment string) string {
	// reserve = "-peer-" + scope hash + "-" + env hash (6 + 12 + 1 + 12 =
	// 31): a job name of <= 32 chars yields the full untrimmed prefix
	// (32 + 31 = 63 exactly); 33+ caps to 24 (24 + 31 = 55 <= 63, both
	// hashes intact).
	name := fmt.Sprintf("%s%s%s-%s",
		perScopeJobPrefix(run,
			len(peerPodNameSegment)+perScopePodHashLength+1+perScopePodHashLength),
		peerPodNameSegment,
		shortHash(scopeID),
		shortHash(environment),
	)
	return keepSuffixBytes(name)
}

// shortHash renders a 12-hex-character sha256 prefix of s, the same suffix
// scheme PerScopeAdapterPodName uses for scope ids.
func shortHash(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))[:perScopePodHashLength]
}

// BuildPerScopePeerPod constructs the ONE pod hosting every adapter of one
// (scope, environment) pair as a SINGLE container running the criteria peer
// (KB-214). The container's image is a Dockerfile.peer image whose
// ENTRYPOINT is `criteria peer` (ADR-0008): the pod spec sets no command
// override and never passes through adapter.sh — adapter supervision and
// cycling happen inside the peer container, so membership changes within a
// live scope's lifetime never touch the pod.
//
// The hosted member set rides the engine's multi-adapter manifest
// (KB-213, re-keyed per KB-242): CRITERIA_REMOTE_ADAPTERS carries the
// deduplicated, sorted adapter DEFINITION identities ("<type>.<name>") for
// the pair (the env-first resolution manifest), and
// CRITERIA_ADAPTER_<DEF>_DIGEST pins each definition's own lockfile digest,
// the same per-member digest env semantics the group-pod builder carried.
//
// Engine contract sources: repo brokenbots/criteria PR #517 (KB-213), merge
// commit 3a4bac57db1f7c3bd18c04afd7722389fd638836; the per-definition
// grammar re-key, criteria PR #527 (KB-242), squash
// 54a967698d2296818ef57a4f205fe3f79223e9a5 — ParseAdaptersEnv entries are
// definition identities (first-entry-wins dedup), applyAdapterSpecOverrides
// keys every override by adapterEnvName(definition identity), and the
// scope-token scan exposes tokens as "<type>.<name>.token" (hostedSpecs
// looks up by that identity). The manifest variable is
// CRITERIA_REMOTE_ADAPTERS, NOT the workstream card's literal
// CRITERIA_ADAPTERS: internal/peer/config.go:54 pins
// EnvAdapters = "CRITERIA_REMOTE_ADAPTERS", and its const-block comment
// explains the rename — the pre-existing CRITERIA_ADAPTERS name is the
// adapter install DIRECTORY consumed by adapterhost discovery, so the
// multi-adapter list moved under the CRITERIA_REMOTE_* family (also
// scrubbed from child environments). The rest of the grammar lives in
// internal/peer/adapterset.go (ParseAdaptersConfig, applyAdapterSpecOverrides,
// adapterEnvName, resolveSpecDigest) and is asserted against a pinned
// engine-contract fixture in per_scope_engine_contract_test.go.
//
// The pod dials the runner with the sorted-first member's identity
// (deterministic; the manifest's first child is the conn's dial child):
// per-scope token wiring semantics (CRI-236/237) are unchanged — a fully
// wire-shaped member set delivers the token on the wire
// (CRITERIA_REMOTE_TOKEN + CRITERIA_REMOTE_HOST), anything else keeps the
// legacy discovery-dir shape: the peer reads rotating per-(scope, adapter)
// token files from the runner's remote-tokens root on the shared data
// volume (CRITERIA_REMOTE_SCOPES_DIR) and dials the runner itself from the
// operator-baked CRITERIA_REMOTE_HOST.
// A mixed member set (wire plus legacy members) degrades to the legacy
// shape so no member loses its delivery channel.
//
// The image resolves from the dial member's kind (CRI-214 M14): the
// workflow object's adapterImages override, else the event's
// digest-verified image_reference, else the operator's registry/tag
// defaults.
//
// A multi-kind pair cannot boot from that one dial-kind image alone: a
// Dockerfile.peer engine image installs exactly ONE adapter binary
// (images/Dockerfile.peer puts the per-kind binary at
// /usr/local/bin/criteria-adapter-<ADAPTER_NAME>), and the engine's
// multi-adapter boot validates EVERY hosted child's binary and fails
// closed (internal/peer/adapterset.go, criteria PR #517, so a multi-kind
// manifest under a single-binary image is a pod that never boots).
//
// Binaries stage at the LOCKFILE DIGEST (KB-306): the tree's
// .criteria.lock.hcl digests are the single adapter-version authority,
// so a per-scope pod's init container stages every hosted kind's binary
// by digest instead of copying whatever the image was built with. The
// init container runs the criteria binary ALREADY in the pod's own
// image: it resolves the artifact binary in the runner's shared OCI
// cache (the runner's workflow boot already pulled and verified every
// lockfile digest onto the data volume's CRITERIA_HOME), and otherwise
// pulls the PLUGIN artifact itself with `criteria adapter pull
// <repo>@<digest>` (plugin artifacts are not container images — docker
// pull cannot fetch them — so this runs the engine's own pull path,
// sigstore-verified, always digest-addressed) and extracts the
// host-platform binary. The extracted binary is copied into a shared
// emptyDir (PerScopePeerBinVolumeName mounted at
// PerScopePeerBinVolumePath) and every hosted kind points the engine's
// per-adapter binary-override grammar at the staged copy
// (CRITERIA_ADAPTER_<KIND>_BINARY under the per-definition
// CRITERIA_ADAPTER_<DEF>_BINARY keys). The staged name keeps the
// conventional criteria-adapter-<kind> spelling, so the staged dir also
// stays scannable by the engine's directory fallback, and a dot-file
// marker (<kind>.staged-digest) records the staged digest and its
// source (runner-cache | pull | image-baked) for post-boot verification.
//
// The image-baked binary is the FALLBACK lane only: when the digest
// pull fails (no cache hit, registry unreachable, verification
// refused), the init container stages /usr/local/bin/criteria-adapter-
// <kind> out of its kind's image so the pod still boots — availability
// over digest trust — and says so LOUDLY: a "PEER STAGE DOWNGRADE"
// line on the init container's log (visible in `kubectl logs <pod> -c
// pull-<kind>`, greppable) plus source=image-baked in the marker file.
// Every other failure (staging write, engine invocation of an
// unpullable kind's missing binary) fails the init container and the
// pod, exactly like the engine's own boot validation.
//
// Kinds whose members carry no pullable pin keep the pre-KB-306
// image-stage mechanism: a kind with no digest or artifact repo has
// nothing to digest-verify, so its binary comes from its kind's own
// ALREADY-PINNED image (resolvePeerAdapterImage — the same resolution
// the digest-verified event lane and the workflow override lane ride,
// so the fleet's per-kind images and pins need no repin churn), copied
// by a copy-<kind> init container. A kind whose image lacks its binary
// fails closed at that init container, exactly like the engine's own
// boot validation.
//
// members are the provision events sharing the pair. Their order is
// normalized (adapter type, then adapter node name, then scope key) so
// repeated reconciles produce byte-identical pod specs. Returns nil for an
// empty member set (defensive; the reconcile never calls with one).
func BuildPerScopePeerPod(run *criteriav1.CriteriaRun, defaults Defaults, scopeID, environment string, members []events.LifecycleEvent, runnerIP string) *corev1.Pod {
	if len(members) == 0 {
		return nil
	}

	members = append([]events.LifecycleEvent(nil), members...)
	sort.Slice(members, func(i, j int) bool {
		a, b := members[i], members[j]
		if a.ScopeKey() != b.ScopeKey() {
			return a.ScopeKey() < b.ScopeKey()
		}
		if adapterKind(a) != adapterKind(b) {
			return adapterKind(a) < adapterKind(b)
		}
		return a.AdapterName < b.AdapterName
	})
	// dial member: the first member carrying real dial identity (token
	// material / shim address). KB-253 graph members contribute manifest
	// shape only — they must never set the pod's dial address or discovery
	// root (a synthetic's empty shim address degenerates to the static
	// runner port, which nothing listens on).
	dial := members[0]
	for _, m := range members {
		if m.TokenFile != "" || m.AcceptToken != "" || m.ShimAddress != "" {
			dial = m
			break
		}
	}

	dataPVC := firstNonEmpty(defaults.DataPVC, "criteria-data")
	plan := newWorkflowPlan(run)
	wireDelivery := peerWireDelivery(members, runnerIP)
	// Scope-set pods read every scope's rotated token from the shared data
	// volume (ScanRemoteScopes), so the volume mounts regardless of the
	// wire delivery shape — the wire lane never fires for them.
	scopeSet := len(members) > 1 || distinctScopes(members) > 1
	includeData := !wireDelivery || plan.declaresDataMount() || scopeSet

	labels := baseLabels(run)
	labels[LabelRole] = RoleAdapter
	labels[LabelScopeID] = safeLabelValue(scopeID)
	labels[LabelEnvironment] = safeLabelValue(environment)
	// The comma-joined kind set is an ANNOTATION value, not a label value:
	// a comma is illegal in a Kubernetes label value (CRI-234 R1).
	annotations := map[string]string{
		AnnotationAdapterKinds: adapterKindsLabel(members),
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            PerScopePeerPodName(run, scopeID, environment),
			Namespace:       TargetNamespace(run),
			Labels:          labels,
			Annotations:     annotations,
			OwnerReferences: []metav1.OwnerReference{ownerReference(run)},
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
			// OnFailure restarts the container in place after a child
			// crash inside the peer; the pod itself is never recreated
			// for membership drift (the manifest hosts the children).
			RestartPolicy:                corev1.RestartPolicyOnFailure,
			AutomountServiceAccountToken: boolPtr(plan.hasSecrets()),
			// The sequential per-kind init containers are the binary-staging
			// mechanism staged below (empty member set is defended above),
			// digest-addressed per KB-306; single-kind pods without a
			// pullable pin stay image-supplied. The staging fast path reads
			// the runner's shared OCI cache from the same per-mode home the
			// runner container itself pins (runnerStageCriteriaHome).
			InitContainers: peerBinCopyContainers(run, plan, defaults, includeData, members),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: boolPtr(true),
				RunAsUser:    int64Ptr(10001),
				RunAsGroup:   int64Ptr(10001),
				FSGroup:      int64Ptr(10001),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{
				perScopePeerContainer(run, defaults, plan, dial, members, runnerIP, includeData),
			},
			Volumes: peerPodVolumes(plan, dataPVC, includeData, members),
		},
	}
	if plan.hasSecrets() {
		// The OpenBao CSI provider authenticates the pod through its
		// service account token; pods carrying declared secrets therefore
		// run under the criteria-runner service account.
		pod.Spec.ServiceAccountName = "criteria-runner"
	}
	plan.applyHostAffinity(pod.Labels, &pod.Spec)
	return pod
}

// maxLabelValueLength is the Kubernetes label value limit.
const maxLabelValueLength = 63

// perScopePeerContainer builds the peer pod's single container: no command
// override (the Dockerfile.peer image's ENTRYPOINT runs `criteria peer`),
// the multi-adapter manifest env, per-kind digest pins, the dial member's
// scope/token handshake env, and the aggregate of the hosted kinds'
// resources. A multi-kind pair shares one container, so its resources take
// the per-resource maximum across the hosted members. A multi-kind pair
// additionally mounts the staged-binaries dir read-only and sets a
// CRITERIA_ADAPTER_<KIND>_BINARY override for every hosted kind (the
// peerBinCopyContainers staging contract); a single-kind pair stays
// image-supplied with no overrides.
func perScopePeerContainer(run *criteriav1.CriteriaRun, defaults Defaults, plan *workflowPlan, dial events.LifecycleEvent, members []events.LifecycleEvent, runnerIP string, includeData bool) corev1.Container {
	dialKind := adapterKind(dial)
	wireDelivery := peerWireDelivery(members, runnerIP)
	// A per-environment pod spans MANY scope instances (the engine rotates
	// one scope per adapter), so the scope/token identity cannot ride the
	// pod env: the peer's scope-set mode reads one (scope, adapter) token
	// per scanned file and each conn presents its own scope identity
	// (KB-213 scope-set dialing). Wire delivery would otherwise pin the
	// whole pod to ONE member's scope+token and the other scopes' sessions
	// would never be dialed.
	scopeSetDelivery := len(members) > 1 || distinctScopes(members) > 1

	env := []corev1.EnvVar{
		{Name: "CRITERIA_RUN_JOB_NAME", Value: JobName(run)},
		// The peer's scope-set rescan rides the shared heartbeat cadence
		// (tunables EnvHeartbeatInterval, default 30s). A per-environment
		// pod boots its children at the FIRST provision of the environment
		// while later scopes (subworkflow bodies provision after their
		// parent's) write their tokens afterward — a 30s rescan cadence
		// raced the adapter children's idle-exit and the handshake hit a
		// dead child (three canary deaths, KB-242: copilot child
		// idle-exit exit_code=0 idle_ms=34000 the instant the dial
		// arrived). 5s closes the window: new scopes dial within ~5s of
		// their token landing.
		{Name: "CRITERIA_HEARTBEAT_INTERVAL", Value: "5s"},
		// CRITERIA_REMOTE_ADAPTERS is the engine's env-first multi-adapter
		// manifest (KB-213; source-of-record citation in
		// BuildPerScopePeerPod's doc): the deduplicated, sorted adapter
		// DEFINITION identity set (KB-242, "<type>.<name>") hosted by this
		// peer container. The reverted engine (criteria PR #527) keys the
		// scope-token scan, the hosted-spec lookup (hostedSpecs), and every
		// child by definition identity — token files are minted as
		// "<type>.<name>.token" — so kind-only entries can never satisfy a
		// scanned conn ("peer refuses phone-home conn for an adapter it
		// does not host"). Per-definition CRITERIA_ADAPTER_<DEF>_DIGEST
		// pins below carry each member's own lockfile digest.
		// The k8s-display kind annotation stays kind-keyed
		// (adapterKindsLabel — see its own comment).
		{Name: "CRITERIA_REMOTE_ADAPTERS", Value: peerAdapterDefinitionsLabel(members)},
	}
	if scopeSetDelivery {
		// Scope-set mode: identity (scope + token) arrives per scanned
		// token file, not via env. The manifest declares the hosted child
		// set; every conn advertises the FULL set, satisfying the host's
		// declared-adapter coverage check for each scope it dials.
		env = append(env, corev1.EnvVar{Name: "CRITERIA_SCOPE_SET", Value: "1"})
	} else {
		// Single-scope pair: the remote-runner binary presents
		// CRITERIA_REMOTE_SCOPE in the identity handshake; the shim
		// registers scope tokens under <scopeName>/<scopeInstanceID> and
		// rejects an empty scope in per-scope mode. ScopeTag is the
		// human-readable tag (empty for the root scope) — the
		// registration key is the name/scopeID pair.
		env = append(env, corev1.EnvVar{Name: "CRITERIA_REMOTE_SCOPE", Value: dial.ScopeTag + "/" + dial.ScopeID})
		env = append(env, corev1.EnvVar{Name: "CRITERIA_SCOPE_ID", Value: dial.ScopeID})
		if dial.ScopeTag != "" {
			env = append(env, corev1.EnvVar{Name: "CRITERIA_SCOPE_TAG", Value: dial.ScopeTag})
		}
	}
	env = append(env, peerAdapterManifestEnv(members)...)
	if wireDelivery && !scopeSetDelivery {
		// Wire token delivery (CRI-237): the token reaches the peer pod on
		// the wire through its authenticated shim channel, so the pod
		// mounts no shared data volume and reads no rotated token file.
		// CRITERIA_REMOTE_HOST is the runner pod's routable dial address
		// (the event's shim_listen_address is the engine's bind address,
		// e.g. "[::]:7778" — only its port is usable; the host would not
		// route from a separate pod).
		env = append(env,
			corev1.EnvVar{Name: "CRITERIA_REMOTE_HOST", Value: runnerDialAddr(runnerIP, dial.ShimAddress)},
			corev1.EnvVar{Name: "CRITERIA_REMOTE_TOKEN", Value: dial.AcceptToken},
		)
	} else {
		// Legacy delivery (pre-eae0181 engines): no accept_token rode the
		// event, so the token cannot ride the wire either — and the peer
		// is a direct `criteria peer` ENTRYPOINT with no adapter.sh
		// wrapper to poll the per-run discovery files. The operator
		// therefore resolves the dial address itself and points the peer
		// at the runner's rotating-token root:
		//   - CRITERIA_REMOTE_HOST is baked from the runner pod's
		//     routable IP (the event's shim_listen_address supplies only
		//     the port); the peer's own config Resolve() requires it at
		//     boot, so the reconcile must defer pod creation while no
		//     runner pod carries an IP instead of baking a half-shaped
		//     env.
		//   - CRITERIA_REMOTE_SCOPES_DIR (internal/peer ScanRemoteScopes)
		//     makes the peer scan (scope, adapter) token files under the
		//     run discovery dir's remote-tokens root on the shared data
		//     volume and dial ONE conn per file, reading the rotated
		//     token material itself — the token never crosses the
		//     operator or the pod spec.
		// An unusable CRITERIA_REMOTE_SCOPES_DIR is not fatal at boot:
		// an empty scan leaves the peer waiting (a re-scan recovers on
		// the next rotation), while a missing host fails the boot loudly.
		if runnerIP != "" {
			env = append(env, corev1.EnvVar{
				Name:  "CRITERIA_REMOTE_HOST",
				Value: runnerDialAddr(runnerIP, dial.ShimAddress),
			})
		}
		if root := peerDiscoveryRoot(dial.TokenFile); root != "" {
			env = append(env, corev1.EnvVar{
				Name:  "CRITERIA_REMOTE_SCOPES_DIR",
				Value: root,
			})
		}
	}

	// A multi-kind pair stages every hosted kind's binary out of its own
	// per-kind engine image (peerBinCopyContainers) and points the engine's
	// per-adapter binary-override grammar at the staged copies: one
	// CRITERIA_ADAPTER_<DEF>_BINARY per DEFINITION (KB-242), each pointing
	// at its kind's staged copy, mounted read-only. Definitions and kinds
	// are deduplicated sorted sets, so the overrides and the mount land in
	// a deterministic order. A single-kind pair emits none — its image
	// supplies the (sole) binary conventionally, no emptyDir, no staging.
	env = append(env, peerAdapterBinariesEnv(members)...)

	return corev1.Container{
		Name:            PerScopePeerContainerName,
		Image:           resolvePeerAdapterImage(plan, dial, dialKind, defaults),
		ImagePullPolicy: corev1.PullIfNotPresent,
		// No Command: the criteria-adapter-<kind>-peer image's ENTRYPOINT
		// runs `criteria peer`, hosting the manifest's adapters directly
		// (ADR-0008). adapter.sh is never passed through in peer mode.
		SecurityContext: restrictedContainerSecurityContext(),
		Env:             appendEnvDistinct(env, plan.adapterEnvs()),
		VolumeMounts:    peerContainerMounts(plan, includeData, members),
		Resources:       peerContainerResources(members, adapterMemoryLimit(run)),
	}
}

// peerAdapterManifestEnv renders the peer container's multi-adapter
// manifest pins (KB-213 + the KB-242 per-definition re-key): the manifest
// CRITERIA_REMOTE_ADAPTERS already declares the sorted DEFINITION identity
// set, and this function returns the per-DEFINITION digest pins the engine
// keys each hosted member by — CRITERIA_ADAPTER_<DEF>_DIGEST, rendered with
// the definition identity uppercased and every non-alphanumeric character
// replaced by an underscore (copilot.coordinator ->
// CRITERIA_ADAPTER_COPILOT_COORDINATOR_DIGEST, shell.repo ->
// CRITERIA_ADAPTER_SHELL_REPO_DIGEST). The engine's applyAdapterSpecOverrides
// keys overrides by adapterEnvName(spec.Name) where spec.Name IS the
// definition identity, so per-definition pins are the only keys that land;
// the reverted engine resolves sibling definitions of one type independently
// (lockfileDigestVerifier splits "<type>.<name>" back into type+name), which
// is exactly what KB-242's per-definition child settings require.
// Identical definitions collapse first-entry-wins; definitions never share
// a lockfile entry, so no digest-pickling ambiguity remains.
//
// A kind with no digest gets NO digest env var at all, never an empty one:
// the engine's resolveSpecDigest (internal/peer/adapterset.go, criteria PR
// #517 commit 3a4bac5) short-circuits on an empty spec.Digest, and
// applyAdapterSpecOverrides trim-normalizes override values — so an absent
// variable and an empty-valued one are equally "no pinning". Emitting no
// variable for an unpinned member keeps the engine-facing manifest clean of
// pin placeholders that never pin anything.
func peerAdapterManifestEnv(members []events.LifecycleEvent) []corev1.EnvVar {
	envs := make([]corev1.EnvVar, 0, len(members))
	seen := make(map[string]struct{}, len(members))
	for _, member := range members {
		def := adapterKind(member) + "." + member.AdapterName
		if _, ok := seen[def]; ok {
			continue
		}
		seen[def] = struct{}{}
		if member.Digest == "" {
			continue
		}
		digest := member.Digest
		if !hasDigestPrefix(digest) {
			digest = "sha256:" + digest
		}
		envs = append(envs, corev1.EnvVar{
			Name:  peerAdapterEnvName(def) + "_DIGEST",
			Value: digest,
		})
	}
	return envs
}

// DefinitionEnvToken renders the engine's per-definition override token (the
// uppercased definition identity with non-alphanumerics as underscores, e.g.
// "copilot.coordinator" -> "COPILOT_COORDINATOR") for tests and callers that
// need to name the pin keys the builder emits. The builder itself uses the
// unexported peerAdapterEnvName; this wrapper exists for the contract tests.
func DefinitionEnvToken(def string) string {
	return strings.TrimPrefix(peerAdapterEnvName(def), "CRITERIA_ADAPTER_")
}

// peerAdapterEnvName renders the env name prefix the engine's multi-adapter
// resolution contract keys per adapter name (kind pre-KB-242, definition
// identity after).
func peerAdapterEnvName(kind string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(kind) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	return "CRITERIA_ADAPTER_" + b.String()
}

// PerScopePeerBinVolumeName is the shared emptyDir a peer pod stages the
// hosted adapter binaries into (the KB-214 review-remediation mechanism
// turned digest-addressed by KB-306: a Dockerfile.peer engine image
// installs exactly ONE adapter binary, so a multi-kind manifest cannot
// boot from the dial kind's image alone — every kind's binary is staged
// into this volume, by lockfile digest when the member carries a
// pullable pin, out of that kind's own pinned image otherwise).
// Single-kind pods carry it only when their one kind stages by digest;
// an image-complete single-kind pod needs no stage.
const PerScopePeerBinVolumeName = "peer-adapter-binaries"

// PerScopePeerBinVolumePath is the mount path of PerScopePeerBinVolumeName
// on both the staging init containers and the (read-only) peer container;
// each CRITERIA_ADAPTER_<KIND>_BINARY override points at a binary under
// this path.
const PerScopePeerBinVolumePath = "/usr/local/share/criteria-peer-adapters"

// engineImageAdapterBinaryPath prefixes the install path of an adapter
// binary inside the per-kind Dockerfile.peer engine images
// (images/Dockerfile.peer: /usr/local/bin/criteria-adapter-<ADAPTER_NAME>).
const engineImageAdapterBinaryPath = "/usr/local/bin/criteria-adapter-"

// imageRunnerCriteriaHomeOnData is where an IMAGE-mode runner container
// pins CRITERIA_HOME on the shared data volume (peerAdapterMounts mounts
// /data for every data-carrying provider; the runner's engine writes its
// run state — including the OCI artifact cache its workflow boot populated
// and sigstore-verified — under <volume>/criteria; the CRITERIA_HOME env in
// the image-mode runner container's env slice pins this exact path). This
// value only ever applies to image-mode runs (the frozen pre-eae0181
// workflow image); source-mode runs pin a per-run home.
const imageRunnerCriteriaHomeOnData = "/data/criteria"

// runnerStageCriteriaHome resolves the runner cache home the staging fast
// path reads, derived the SAME way the runner container's own CRITERIA_HOME
// is selected (buildSourceRunnerJob vs the image-mode runner env slice):
// source-mode runners (spec.workflowSource set — every criteria-base /
// develop run since eae0181) keep their sigstore-verified artifact cache
// under /data/criteria-home/<job> (sourceCriteriaHome), image-mode runners
// stay on /data/criteria. Gating on the same WorkflowSource predicate the
// env slices use cannot make the two paths drift when a mode's home moves.
func runnerStageCriteriaHome(run *criteriav1.CriteriaRun) string {
	if run.Spec.WorkflowSource != nil {
		return sourceCriteriaHome(JobName(run))
	}
	return imageRunnerCriteriaHomeOnData
}

// peerStageContainerCache is the staging init container's own writable
// CRITERIA_HOME: digest pulls that miss the runner's shared cache land in
// the init container's container-local cache so the shared
// runner-criteria home is read-only for every pod that mounts it.
const peerStageContainerCache = "/tmp/criteria-adapter-stage-cache"

// peerBinBinaryPath renders the staged path of one hosted kind's adapter
// binary. The staged name keeps the engine's conventional install spelling,
// so the staged dir stays scannable by the engine's directory fallback too.
func peerBinBinaryPath(kind string) string {
	return peerBinBinaryPathIn(PerScopePeerBinVolumePath, kind)
}

// peerStageMarkerPath renders the path of one hosted kind's staged-digest
// marker inside the stage dir. The dot keeps the engine's binary scan
// (criteria-adapter-*) away from the marker; the file records the staging
// provenance for post-boot verification fields:
//
//	kind=<kind>                the staged adapter kind
//	digest=<sha256:...>        the REQUESTED lockfile pin the lanes targeted
//	                           (not a claim about the staged file's content)
//	source=<runner-cache|pull|image-baked>
//	staged_sha256=<hash>       runner-cache/pull lanes only: the sha256 of
//	                           the staged binary — the basename of the
//	                           content-addressed OCI blob `criteria adapter
//	                           where <digest>` resolved (resolving that
//	                           blob and copying it IS the verification; no
//	                           cross-system equality is asserted against
//	                           the multi-platform index digest)
//	staged_digest=unknown      image-baked lane only: the baked binary is
//	                           unrelated to the lockfile pin, so no staged
//	                           digest is claimed (KB-306 source=image-baked
//	                           marks the availability-over-trust downgrade)
func peerStageMarkerPath(kind string) string {
	return peerStageMarkerPathIn(PerScopePeerBinVolumePath, kind)
}

// adapterStage is one hosted kind's binary-staging decision (KB-306): a
// kind whose (sorted-first) member carries a valid lockfile digest and a
// published artifact repo stages by digest pull (pullRef "<repo>@<digest>");
// a kind without a pullable pin stays on the image-stage lane (pullRef
// empty), resolved from that kind's own pinned image.
type adapterStage struct {
	kind    string
	pullRef string
}

// digestStaged reports whether the stage rides the lockfile digest.
func (s adapterStage) digestStaged() bool { return s.pullRef != "" }

// adapterStages maps every hosted kind (sorted) to its staging decision.
// Members must arrive sorted (BuildPerScopePeerPod normalizes them); the
// first member of a kind decides, so one lockfile pin represents the kind —
// identical digests in practice, since one lockfile entry pins one
// definition and one artifact publishes one kind's binary.
func adapterStages(members []events.LifecycleEvent) []adapterStage {
	stages := make([]adapterStage, 0, len(members))
	seen := make(map[string]struct{}, len(members))
	for _, member := range members {
		kind := adapterKind(member)
		if _, ok := seen[kind]; ok {
			continue
		}
		seen[kind] = struct{}{}
		stage := adapterStage{kind: kind}
		if ref, ok := digestPullRef(member); ok {
			stage.pullRef = ref
		}
		stages = append(stages, stage)
	}
	sort.Slice(stages, func(i, j int) bool { return stages[i].kind < stages[j].kind })
	return stages
}

// stagesAdapterBinaries reports whether a peer pod needs its staging
// machinery at all: the kind set spans multiple kinds (the KB-214
// image-stage lane), or any single kind rides the digest lane (KB-306 —
// single-kind pods included, which is what retires their ADAPTER_VERSION
// pin).
func stagesAdapterBinaries(stages []adapterStage) bool {
	if len(stages) > 1 {
		return true
	}
	for _, stage := range stages {
		if stage.digestStaged() {
			return true
		}
	}
	return false
}

// digestPullRef derives the digest-pinned pull reference for one member's
// binary staging (KB-306): "<repo>@<sha256:...>". The repo comes from the
// reference the provision event or the compiled workflow graph publishes
// (live engines emit an empty image_reference on provision_wanted; the
// controller fills it from the graph's lockfile source — plugin adapters
// are OCI artifacts, not container images). Anything pin-shaped on the
// reference (a tag or digest suffix) is stripped: the pull is always
// digest-addressed, so the returned ref cannot resolve a different version.
// ok=false keeps the kind on the image-stage lane when no pullable pin
// exists, or when a component fails the shell-safety validation — the
// values are interpolated into a shell script, so anything outside the
// registry-reference grammar must never reach it.
func digestPullRef(member events.LifecycleEvent) (string, bool) {
	if member.Digest == "" || member.ImageReference == "" {
		return "", false
	}
	digest := member.Digest
	if !hasDigestPrefix(digest) {
		digest = "sha256:" + digest
	}
	if !validArtifactDigest(digest) {
		return "", false
	}
	repo := artifactPullRepo(member.ImageReference)
	if !safePullRepo(repo) {
		return "", false
	}
	return repo + "@" + digest, true
}

// validArtifactDigest validates a fully-qualified sha256 artifact digest
// (the algorithm the criteria toolchain publishes): sha256: + 64 lowercase
// hex digits. Uppercase or shorter forms stay invalid — the digest rides a
// shell script and must be a byte-exact registry reference.
func validArtifactDigest(digest string) bool {
	const algo = "sha256:"
	if !hasDigestPrefix(digest) || len(digest) != len(algo)+64 {
		return false
	}
	for i := len(algo); i < len(digest); i++ {
		c := digest[i]
		if c < '0' || c > 'f' || (c > '9' && c < 'a') {
			return false
		}
	}
	return true
}

// artifactPullRepo strips the pin suffix off a reference (a digest after
// the last '/', a tag after the last '/', or nothing) and returns the bare
// registry/repo path for the digest pull.
func artifactPullRepo(ref string) string {
	lastSlash := strings.LastIndex(ref, "/")
	if at := strings.LastIndex(ref, "@"); at > lastSlash {
		return ref[:at]
	}
	if colon := strings.LastIndex(ref, ":"); colon > lastSlash {
		return ref[:colon]
	}
	return ref
}

// safePullRepo validates a bare registry/repo path for interpolation into
// the staging init container's shell script: registry-qualified (at least
// one slash) and within the OCI reference grammar's character set (host,
// port, repository path, and separators) — no whitespace, quotes, or shell
// metacharacters ever reach the script. A short name without a registry is
// not a fully-qualified pull reference, so it stays on the image-stage lane.
func safePullRepo(repo string) bool {
	return len(repo) > 0 && len(repo) <= 300 && strings.Contains(repo, "/") &&
		safeShellToken(repo, ":/._-")
}

// safeStagedKind validates the adapter kind the staging families interpolate
// into paths and the shell script (adapter install names are alphanumeric,
// with dots and dashes for spelling variants).
func safeStagedKind(kind string) bool {
	return len(kind) > 0 && len(kind) <= 64 && safeShellToken(kind, ".-")
}

// safeShellToken reports whether s contains only [A-Za-z0-9_] plus the
// given extra characters. Anything else would either break the shell
// script or the staged path; fail toward the image-stage lane instead.
func safeShellToken(s string, extra string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			if !strings.ContainsRune(extra, r) {
				return false
			}
		}
	}
	return true
}

// stageScriptPaths parameterizes where the staging script points: the
// production builders always render with the canonical constants, and
// behavior tests override every destination so the REAL script runs
// against t.TempDir()-owned paths.
type stageScriptPaths struct {
	stageDir   string // empty: PerScopePeerBinVolumePath
	runnerHome string // empty: runnerStageCriteriaHome(run)
	pullHome   string // empty: peerStageContainerCache
	imageBin   string // empty: engineImageAdapterBinaryPath+kind
}

// peerStageScript renders one hosted kind's staging script (the digest
// lane) at the canonical production paths.
func peerStageScript(run *criteriav1.CriteriaRun, stage adapterStage) string {
	return stageScriptWithPaths(run, stage, stageScriptPaths{})
}

// stageScriptWithPaths renders the staging script at the given paths (see
// stageScriptPaths). Every interpolated value (kind, digest, pull ref) is
// validated by digestPullRef before it reaches here; the script tries, in
// order:
// the runner's shared, sigstore-verified artifact cache under the run's
// own CRITERIA_HOME (read-only data mount; the home is runnerStageCriteriaHome
// — per-run for source-mode, /data/criteria for image-mode), an explicit
// `criteria adapter pull <repo>@<digest>` into the init container's own
// cache, and finally the image-baked binary with a loud PEER STAGE
// DOWNGRADE — availability over digest trust, per KB-306.
//
// Every lane's final step chmods the staged copy 0755: `criteria adapter
// where` resolves to the READ-ONLY, content-addressed OCI blob
// ($CRITERIA_HOME/cache/oci/blobs/sha256/<hex>, mode 0444), and `cp --`
// preserves that mode — the engine execs CRITERIA_ADAPTER_<KIND>_BINARY
// and never repairs it, so an unstaged-mode copy would leave every pod
// whose member carries a digest unable to boot (exec: 126 EACCES) with cp
// having exited 0 and the fallback never reached. A failing chmod fails
// its lane (the && chain), routing the runner-cache lane to the pull lane
// and the pull lane to the loud image-baked fallback; a failing chmod on
// the fallback lane itself fails the init container under set -e.
//
// Credentials: the digest lane assumes the artifact registry is
// anonymously readable (verified empirically: `criteria adapter pull
// ghcr.io/brokenbots/criteria-adapter-shell@sha256:d9f306c2…` succeeds
// without any docker config and still verifies the sigstore keyless
// signer). The staging init container carries no registry credentials —
// the peer pod has no pull-credential lane — so a PRIVATE artifact
// registry would fail the pull lane and degrade every staged kind to
// image-baked; adding that credential lane is a prerequisite for private
// registries, not part of this mechanism.
func stageScriptWithPaths(run *criteriav1.CriteriaRun, stage adapterStage, paths stageScriptPaths) string {
	var digest string
	if refParts := strings.SplitN(stage.pullRef, "@", 2); len(refParts) == 2 {
		digest = refParts[1]
	}
	if !validArtifactDigest(digest) {
		// Unreachable through the builders: only digestPullRef constructs
		// pullRef and it always emits "<repo>@<sha256:...>". Guarded anyway
		// so contract drift degrades to the honest image-baked stage below
		// instead of rendering a pull ref the script cannot use.
		return peerStageImageFallbackScript(stage.kind, paths)
	}
	runnerCacheHome := runnerStageCriteriaHome(run)
	return fmt.Sprintf(`set -eu
kind=%s
digest=%s
pull_ref=%s
stage_dir=%s
staged=%s
marker=%s
image_bin=%s
criteria=$(command -v criteria 2>/dev/null || echo /usr/local/bin/criteria)

stage_from_runner_cache() {
    where=$(CRITERIA_HOME=%s "$criteria" adapter where "$digest" 2>/dev/null) && cp -- "$where" "$staged" && chmod 0755 "$staged"
}
stage_by_pull() {
    CRITERIA_HOME=%s "$criteria" adapter pull "$pull_ref" &&
        where=$(CRITERIA_HOME=%s "$criteria" adapter where "$digest") &&
        cp -- "$where" "$staged" &&
        chmod 0755 "$staged"
}

staged_from=runner-cache
if stage_from_runner_cache; then
    :
elif stage_by_pull; then
    staged_from=pull
else
    cp -- "$image_bin" "$staged" && chmod 0755 "$staged"
    echo "PEER STAGE DOWNGRADE: kind=$kind staged the image-baked binary; digest pull of $pull_ref failed (no runner-cache hit, failure above) - availability over digest trust" >&2
    printf 'kind=%%s\ndigest=%%s\nsource=image-baked\nstaged_digest=unknown\n' "$kind" "$digest" > "$marker"
    exit 0
fi
printf 'kind=%%s\ndigest=%%s\nsource=%%s\nstaged_sha256=%%s\n' "$kind" "$digest" "$staged_from" "${where##*/}" > "$marker"
echo "peer-stage: kind=$kind digest=$digest source=$staged_from staged_sha256=${where##*/}"
`,
		shellQuote(stage.kind), shellQuote(digest), shellQuote(stage.pullRef),
		shellQuote(orDefaultPath(paths.stageDir, PerScopePeerBinVolumePath)),
		shellQuote(peerBinBinaryPathIn(orDefaultPath(paths.stageDir, PerScopePeerBinVolumePath), stage.kind)),
		shellQuote(peerStageMarkerPathIn(orDefaultPath(paths.stageDir, PerScopePeerBinVolumePath), stage.kind)),
		shellQuote(orDefaultPath(paths.imageBin, engineImageAdapterBinaryPath+stage.kind)),
		shellQuote(orDefaultPath(paths.runnerHome, runnerCacheHome)),
		shellQuote(orDefaultPath(paths.pullHome, peerStageContainerCache)), shellQuote(orDefaultPath(paths.pullHome, peerStageContainerCache)),
	)
}

// orDefaultPath resolves a stageScriptPaths override: empty means the
// production constant.
func orDefaultPath(override, def string) string {
	if override == "" {
		return def
	}
	return override
}

// peerBinBinaryPathIn renders the staged binary path inside an arbitrary
// stage dir (peerBinBinaryPath pins the production stage dir).
func peerBinBinaryPathIn(stageDir, kind string) string {
	return filepath.Join(stageDir, "criteria-adapter-"+kind)
}

// peerStageMarkerPathIn renders the staged-digest marker path inside an
// arbitrary stage dir (peerStageMarkerPath pins the production stage dir).
func peerStageMarkerPathIn(stageDir, kind string) string {
	return filepath.Join(stageDir, "."+kind+".staged-digest")
}

// peerStageImageFallbackScript renders the degraded-only staging script:
// copy the image-baked binary, record honestly that it carries NO lockfile
// digest (staged_digest=unknown), and say so loudly. Only reached through
// stageScriptWithPaths' pullRef guard — the builders never stage this
// shape — and kept as a full script so the marker can never claim a digest
// the staged binary does not carry. paths.stageDir/imageBin are the
// production constants unless a behavior test overrides them.
func peerStageImageFallbackScript(kind string, paths stageScriptPaths) string {
	stageDir := orDefaultPath(paths.stageDir, PerScopePeerBinVolumePath)
	return fmt.Sprintf(`set -eu
kind=%s
stage_dir=%s
staged=%s
marker=%s
image_bin=%s

cp -- "$image_bin" "$staged" && chmod 0755 "$staged"
echo "PEER STAGE DOWNGRADE: kind=$kind staged the image-baked binary (no pullable pin resolved for the stage) - availability over digest trust" >&2
printf 'kind=%%s\nsource=image-baked\nstaged_digest=unknown\n' "$kind" > "$marker"
echo "peer-stage: kind=$kind source=image-baked staged_digest=unknown"
`,
		shellQuote(kind), shellQuote(stageDir),
		shellQuote(peerBinBinaryPathIn(stageDir, kind)), shellQuote(peerStageMarkerPathIn(stageDir, kind)),
		shellQuote(orDefaultPath(paths.imageBin, engineImageAdapterBinaryPath+kind)),
	)
}

// shellQuote single-quotes a validated shell token. digestPullRef already
// guarantees the values carry no metacharacters; quoting keeps the script
// literal against future grammar drift.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "") + "'"
}

// distinctScopes counts the distinct scope identities in a member set. The
// engine provisions one scope instance per adapter, so a member set that
// carries more than one scope identity spans multiple scope instances of
// one environment — the per-environment pod shape whose token identity
// arrives per scanned token file rather than pod env.
func distinctScopes(members []events.LifecycleEvent) int {
	seen := make(map[string]struct{}, len(members))
	for _, member := range members {
		seen[member.ScopeTag+"/"+member.ScopeID] = struct{}{}
	}
	return len(seen)
}

// peerAdapterDefinitions returns the deduplicated, sorted, adapter DEFINITION
// identities (KB-242: "<type>.<name>") hosted by a peer pod's member set — the
// set behind the definition-keyed manifest env value. The engine's
// scope-token scan names each conn's adapter by its DEFINITION identity
// (writeRotatedToken labels token files "<type>.<name>.token"), and
// hostedSpecs keys the manifest by exactly those names, so any residual
// kind-only value ("copilot") can never satisfy the lookup — the manifest
// must speak definitions. Duplicate members of one definition (the same
// definition provisioned in several scopes of the environment) collapse
// first-entry-wins exactly like the engine's ParseAdaptersEnv dedup; the
// member's own lockfile digest is per definition identical in practice
// (one lockfile entry pins one definition).
func peerAdapterDefinitions(members []events.LifecycleEvent) []string {
	seen := make(map[string]struct{}, len(members))
	defs := make([]string, 0, len(members))
	for _, member := range members {
		def := adapterKind(member) + "." + member.AdapterName
		if _, ok := seen[def]; ok {
			continue
		}
		seen[def] = struct{}{}
		defs = append(defs, def)
	}
	sort.Strings(defs)
	return defs
}

// peerAdapterDefinitionsLabel renders the deduplicated, sorted set of adapter
// DEFINITION identities (peerAdapterDefinitions) comma-joined for the
// engine-facing manifest env value (CRITERIA_REMOTE_ADAPTERS). Deliberately
// distinct from adapterKindsLabel (the k8s-display kind annotation): the
// annotation stays kind-keyed for triage readability, while the manifest
// speaks the engine's per-definition grammar (KB-242). Definition labels are
// NOT k8s-label-safe (the dot), which is exactly why they ride env only.
func peerAdapterDefinitionsLabel(members []events.LifecycleEvent) string {
	return strings.Join(peerAdapterDefinitions(members), ",")
}

// peerAdapterKinds returns the deduplicated, sorted, raw adapter kinds
// hosted by a peer pod's member set - the set behind the kind annotation
// (adapterKindsLabel), the staged-binary init containers, and the
// per-kind binary staging. Uses the raw kind, the same value the
// staged-binary families key off.
func peerAdapterKinds(members []events.LifecycleEvent) []string {
	seen := make(map[string]struct{}, len(members))
	kinds := make([]string, 0, len(members))
	for _, member := range members {
		kind := adapterKind(member)
		if _, ok := seen[kind]; ok {
			continue
		}
		seen[kind] = struct{}{}
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// peerBinCopyContainers builds a peer pod's staging init containers (one
// per hosted kind, sorted): each stages its kind's adapter binary into the
// shared staged-binaries emptyDir. Kinds riding the KB-306 digest lane run
// a pull-<kind> container (peerStageScript): the pod image's own criteria
// binary resolves the lockfile-pinned artifact — from the runner's shared
// sigstore-verified cache, else by `criteria adapter pull <repo>@<digest>`
// — and falls back to the image-baked binary, loudly, on failure. Kinds
// without a pullable pin keep the KB-214 image-stage lane (copy-<kind>):
// the same resolution the digest-verified event lane and the workflow
// override lane ride, so no new image shapes and no pin churn. Init
// containers run as the pod's criteria user (10001) before any container
// starts, mount the stage read-write (plus the runner's data volume
// read-only for the shared-cache lane), and get the same restricted
// container security context. Sequential per Kubernetes semantics; a
// missing binary fails the init container and the pod, mirroring the
// engine's fail-closed boot validation — except the digest pull fallback,
// which boots degraded on purpose (KB-306: availability over trust) and
// narrates the downgrade.
func peerBinCopyContainers(run *criteriav1.CriteriaRun, plan *workflowPlan, defaults Defaults, includeData bool, members []events.LifecycleEvent) []corev1.Container {
	stages := adapterStages(members)
	if !stagesAdapterBinaries(stages) {
		return nil
	}
	// Represent each kind's image resolution with the kind's first hosted
	// member (members arrive sorted): the same event resolvePeerAdapterImage
	// is evaluated against for the digest-verified image_reference lane.
	byKind := make(map[string]events.LifecycleEvent, len(stages))
	for _, member := range members {
		kind := adapterKind(member)
		if _, ok := byKind[kind]; !ok {
			byKind[kind] = member
		}
	}
	containers := make([]corev1.Container, 0, len(stages))
	for _, stage := range stages {
		mounts := []corev1.VolumeMount{
			{Name: PerScopePeerBinVolumeName, MountPath: PerScopePeerBinVolumePath},
		}
		if includeData {
			// The runner's shared OCI artifact cache rides the data volume;
			// the init container only reads it (pulls land in the
			// container-local peerStageContainerCache).
			mounts = append(mounts, corev1.VolumeMount{
				Name:      dataVolumeName,
				MountPath: dataMountPath,
				ReadOnly:  true,
			})
		}
		name, command := "copy", []string{
			"/bin/cp",
			engineImageAdapterBinaryPath + stage.kind,
			peerBinBinaryPath(stage.kind),
		}
		if stage.digestStaged() && safeStagedKind(stage.kind) {
			name, command = "pull", []string{"/bin/sh", "-ec", peerStageScript(run, stage)}
		}
		containers = append(containers, corev1.Container{
			Name:            peerBinInitContainerName(name, stage.kind),
			Image:           resolvePeerAdapterImage(plan, byKind[stage.kind], stage.kind, defaults),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         command,
			VolumeMounts:    mounts,
			SecurityContext: restrictedContainerSecurityContext(),
		})
	}
	return containers
}

// peerBinInitContainerName renders an RFC1123-safe init container name for
// one hosted kind; the lane prefix (pull- for the digest lane, copy- for
// the image stage) keeps each lane's names in their own family and
// guarantees a valid leading character.
func peerBinInitContainerName(prefix, kind string) string {
	var b strings.Builder
	b.WriteString(prefix + "-")
	for _, r := range strings.ToLower(kind) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return trimHyphens(b.String())
}

// peerAdapterBinariesEnv renders the CRITERIA_ADAPTER_<DEF>_BINARY
// overrides for EVERY hosted DEFINITION (the engine's per-adapter
// binary-override grammar, the same keys the digest pins ride):
//   - multi-kind pairs point each definition at its KIND's staged copy
//     under PerScopePeerBinVolumePath (binaries are per kind; overrides are
//     per definition since the KB-242 re-key — N definitions of one kind
//     each point at that kind's single staged binary);
//   - single-kind pairs point each definition at the image's conventional
//     install path /usr/local/bin/criteria-adapter-<kind> — the SAME file
//     the legacy (type-keyed) grammar would have resolved, named explicitly.
//     This is KB-246's live lesson (refires 1791757465/1791757945/1791758425):
//     the peer's locateSpecBinary derives defaultBinaryPath from the FULL
//     definition identity ("criteria-adapter-shell.develop"), a path no
//     image carries, so the name-only fallback misses and the pod fails
//     closed at boot. Binaries install BY TYPE; until the engine derives the
//     binary name from the type half (its #528 discovery.go precedent),
//     the operator names the type-keyed path explicitly for every child.
func peerAdapterBinariesEnv(members []events.LifecycleEvent) []corev1.EnvVar {
	stages := adapterStages(members)
	staged := make(map[string]bool, len(stages))
	for _, stage := range stages {
		staged[stage.kind] = stage.digestStaged()
	}
	multiKind := len(stages) > 1
	envs := make([]corev1.EnvVar, 0, len(members))
	seen := make(map[string]struct{}, len(members))
	for _, member := range members {
		def := adapterKind(member) + "." + member.AdapterName
		if _, ok := seen[def]; ok {
			continue
		}
		seen[def] = struct{}{}
		kind := adapterKind(member)
		// KB-306: kinds staged by digest (single-kind pods included) point
		// at the digest-addressed staged copy — the ADAPTER_VERSION pin the
		// image bakes stops being consulted for them. Kinds on the
		// image-stage lane resolve as before.
		value := engineImageAdapterBinaryPath + kind
		if staged[kind] || multiKind {
			value = peerBinBinaryPath(kind)
		}
		envs = append(envs, corev1.EnvVar{
			Name:  peerAdapterEnvName(def) + "_BINARY",
			Value: value,
		})
	}
	return envs
}

// peerPodVolumes is the peer pod's volume set: the declared volumes (pod
// re-sourcing rules kept) plus the staged-binaries emptyDir whenever the
// pair actually stages binaries — multiple kinds (the KB-214 image-stage
// lane) or any digest-staged kind (KB-306, single-kind pods included).
func peerPodVolumes(plan *workflowPlan, dataPVC string, includeData bool, members []events.LifecycleEvent) []corev1.Volume {
	volumes := plan.podVolumes(dataPVC, includeData)
	if !stagesAdapterBinaries(adapterStages(members)) {
		return volumes
	}
	return append(volumes, corev1.Volume{
		Name:         PerScopePeerBinVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
}

// peerContainerMounts is the peer container's volume-mount set: the
// adapter mounts plus a READ-ONLY staged-binaries mount whenever the pair
// stages binaries (the init containers stage them; the peer container only
// reads them).
func peerContainerMounts(plan *workflowPlan, includeData bool, members []events.LifecycleEvent) []corev1.VolumeMount {
	mounts := plan.peerAdapterMounts(includeData)
	if !stagesAdapterBinaries(adapterStages(members)) {
		return mounts
	}
	return append(mounts, corev1.VolumeMount{
		Name:      PerScopePeerBinVolumeName,
		MountPath: PerScopePeerBinVolumePath,
		ReadOnly:  true,
	})
}

// peerContainerResources takes the per-resource maximum across the hosted
// members: a multi-kind pair hosts every kind's children in one container,
// so the container must fit the hungriest member's declaration. All member
// adapters ride the same run-resolved memory limit (KB-431), unless a base
// kind sits in the pair — a max() across 2Gi/copilot keeps the base kinds
// fixed while the copilot/shell members carry the resolved limit.
func peerContainerResources(members []events.LifecycleEvent, memLimit resource.Quantity) corev1.ResourceRequirements {
	res := adapterResources(adapterKind(members[0]), memLimit)
	for _, member := range members[1:] {
		other := adapterResources(adapterKind(member), memLimit)
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			resMax(res.Requests, other.Requests, name)
			resMax(res.Limits, other.Limits, name)
		}
	}
	return res
}

// peerWireDelivery reports whether every member of the pair delivers its
// token on the wire (CRI-237). A mixed member set — impossible in practice,
// since one engine emits one event shape — degrades to the legacy
// token-file shape so no member loses its delivery channel.
func peerWireDelivery(members []events.LifecycleEvent, runnerIP string) bool {
	if runnerIP == "" {
		return false
	}
	for _, member := range members {
		if member.AcceptToken == "" {
			return false
		}
	}
	return len(members) > 0
}

// peerDiscoveryRoot derives the run discovery dir's rotating-token root a
// peer scan consumes (internal/peer ScanRemoteScopes) from a provision
// event's token_ref. Two live shapes exist and both derive the SAME run
// root:
//   - the rotating layout itself: a token_ref inside the run's
//     "<...>/remote-tokens" tree derives its nearest "remote-tokens"
//     ancestor;
//   - the fc95449/CRI-234 shape: token_ref = "<run>/tokens/<name>.token",
//     the static per-adapter sibling directory "<run>/tokens" — its
//     rotation root is the sibling "<run>/remote-tokens".
//
// Empty when neither shape matches: the peer then boots with no scopes
// dir and its host handshake fails loudly on the missing token instead of
// silently scanning an unrelated directory.
func peerDiscoveryRoot(tokenRef string) string {
	if tokenRef == "" {
		return ""
	}
	clean := filepath.Clean(tokenRef)
	if filepath.Base(filepath.Dir(clean)) == "tokens" {
		runDir := filepath.Dir(filepath.Dir(clean))
		return filepath.Join(runDir, "remote-tokens")
	}
	dir := filepath.Dir(clean)
	for hops := 0; hops < 4; hops++ {
		if filepath.Base(dir) == "remote-tokens" {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// resMax keeps the larger of the two per-resource quantities in `into`.
func resMax(into, other corev1.ResourceList, name corev1.ResourceName) {
	otherQ, ok := other[name]
	if !ok || otherQ.IsZero() {
		return
	}
	if intoQ, exists := into[name]; !exists || otherQ.Cmp(intoQ) > 0 {
		into[name] = otherQ
	}
}

// adapterKindsLabel renders the deduplicated, sorted set of adapter kinds
// hosted by a peer pod, comma-joined, for `kubectl` triage, the manifest
// env value, and the reconcile create-log. The value is an ANNOTATION value
// (AnnotationAdapterKinds), not a label value: the comma separator is
// illegal in a Kubernetes label value (CRI-234 R1), while annotations
// accept any string. Each kind is sanitized individually (peerAdapterKinds
// supplies the raw set) so the dedup stays stable across engine kind
// spellings.
func adapterKindsLabel(members []events.LifecycleEvent) string {
	kinds := peerAdapterKinds(members)
	for i, kind := range kinds {
		kinds[i] = safeLabelValue(kind)
	}
	return strings.Join(kinds, ",")
}

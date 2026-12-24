#!/bin/sh
set -eu

# KB-281: pod-adapter image-mode running is dormant-path compatibility for
# prebuilt workflow images; the linear_* example trees are retired and the
# runner ships only with the operator prerequisites ConfigMap (and the Helm
# chart's copy). It stays functional for any prebuilt image that mounts one
# workflow tree under /workflows and the linear-spc-backed secrets; the
# chart's linear-spc retirement-header note covers why the mount survives.

# Read the Linear API key from the CSI mount. The workflow-runner container is
# intentionally not given any GitHub token mounts.
LINEAR_API_KEY=""
if [ -r /secrets/linear_api_key ]; then
    LINEAR_API_KEY=$(cat /secrets/linear_api_key)
fi
if [ -z "$LINEAR_API_KEY" ]; then
    echo "LINEAR_API_KEY is required via /secrets/linear_api_key" >&2
    exit 1
fi

if [ -z "${TICKET_ID:-}" ]; then
    echo "TICKET_ID is required" >&2
    exit 1
fi
if [ -z "${REPO_URL:-}" ]; then
    echo "REPO_URL is required" >&2
    exit 1
fi
if [ -z "${JOB_NAME:-}" ]; then
    echo "JOB_NAME is required" >&2
    exit 1
fi
if [ -z "${POD_IP:-}" ]; then
    echo "POD_IP is required" >&2
    exit 1
fi

case "$ALLOW_DIRTY" in
    true|false) ;;
    *) echo "ALLOW_DIRTY must be true or false" >&2; exit 2 ;;
esac
case "$MAX_AGENT_VISITS" in
    ''|*[!0-9]*) echo "MAX_AGENT_VISITS must be a positive integer" >&2; exit 2 ;;
    0) echo "MAX_AGENT_VISITS must be a positive integer" >&2; exit 2 ;;
esac

mkdir -p "$INTAKE_ROOT/$TICKET_ID" "$TRIAGE_ROOT"

# Git refuses repositories whose on-disk owner differs from the current user
# (the emptyDir/PV clone runs under a different effective ownership view).
git config --global --add safe.directory "$REPO_DIR"
git config --global --add safe.directory "$REPO_DIR/**"

# Per-run discovery directory. Adapters poll this path by convention to learn
# the runner's dial address, the per-run bearer token, and the pinned adapter
# digests. The directory is removed on exit so a subsequent run cannot reuse
# the token.
run_dir="/data/.criteria/runs/$JOB_NAME"
mkdir -p "$run_dir"

# Generate a per-run bearer token and publish it for the adapters.
token=$(head -c 48 /dev/urandom | base64 | tr -cd 'a-zA-Z0-9' | head -c 32)
printf '%s' "$token" > "$run_dir/token"

# Resolve the workflow tree and bind $lockfile BEFORE any digest is read
# (KB-281: the tree is no longer hardcoded to the retired linear intake tree).
# Under `set -eu` the digest functions below dereference $lockfile as soon as
# they are called, and a resolution block placed after this point would hit an
# unbound variable: the digest files get written as a bare "sha256:" while the
# publication pipeline masks the failure (review finding R1 on KB-281).
# Image-mode Jobs mount exactly one workflow tree directory under $workflow_src,
# located by its lockfile; mounting several trees, or none, is a loud error.
# The mounted copy in $workflow_tmp is only consumed further down by the token
# substitution and the apply step, so the early copy is safe.
workflow_src=/workflows
workflow_tmp=/tmp/workflows
rm -rf "$workflow_tmp"
cp -a "$workflow_src" "$workflow_tmp"
workflow_tree="$(find "$workflow_src" -mindepth 1 -maxdepth 1 -type d -exec sh -c 'test -f "$1/.criteria.lock.hcl" && basename "$1"' _ {} \;)"
tree_count=$(printf '%s' "$workflow_tree" | grep -c . || true)
if [ "$tree_count" -ne 1 ]; then
    echo "expected exactly one workflow tree (with a .criteria.lock.hcl) under $workflow_src, found $tree_count" >&2
    exit 1
fi
workflow_tree=$(printf '%s' "$workflow_tree" | head -1)
lockfile="$workflow_src/$workflow_tree/.criteria.lock.hcl"


adapter_digest() {
    kind="$1"
    digest=$(awk -v k="criteria-adapter-${kind}" '
        $0 ~ "reference.*"k { in_entry=1 }
        in_entry && /resolved_digest/ { gsub(/[" ]/, ""); sub(/^resolved_digest=sha256:/, ""); print; exit }
    ' "$lockfile")
    if [ -z "$digest" ]; then
        echo "criteria adapter $kind not found in $lockfile" >&2
        exit 1
    fi
    printf '%s' "$digest"
}

# Emit "<instance> sha256:<digest>" for every adapter entry in the lockfile.
# Entries are declared as `adapter "<kind>" "<instance>"`; instance keying is
# required because a lockfile may pin several instances of one kind to
# different versions.
adapter_entry_digests() {
    awk '
        /^[[:space:]]*adapter[[:space:]]+"/ && !in_entry {
            decl = $0
            sub(/^[[:space:]]*adapter[[:space:]]+"/, "", decl)
            split(decl, q, "\"")
            if (q[1] == "" || q[3] == "") { next }
            in_entry = 1
            entry_instance = q[3]
            next
        }
        in_entry && /^[[:space:]]*}/ { in_entry = 0; next }
        in_entry && /resolved_digest/ {
            digest = $0
            gsub(/[ "]/, "", digest)
            sub(/^resolved_digest=sha256:/, "", digest)
            if (digest != "") { print entry_instance, digest }
            in_entry = 0
            next
        }
    ' "$lockfile"
}

# Publish the digests keyed by kind, so the run-duration adapter Jobs
# (ADAPTER_KIND=shell/copilot) keep finding their pinned image digest...
for kind in shell copilot; do
    printf 'sha256:%s' "$(adapter_digest "$kind")" > "$run_dir/digest-$kind"
done

# ...and keyed by adapter instance name, so per-scope pods provisioned for a
# workflow adapter node (e.g. instance "intake") find their own pinned digest
# instead of polling forever for a file that never appears (CRI-140).
adapter_entry_digests | while read -r entry_instance entry_digest; do
    printf 'sha256:%s' "$entry_digest" > "$run_dir/digest-$entry_instance"
done

# Publish the runner dial address. The Kubernetes runtime widens the shim to
# 0.0.0.0:7778 so separate adapter pods can reach it; local Docker runs keep
# 127.0.0.1:7778 unchanged.
printf '%s' "${POD_IP}:7778" > "$run_dir/host"

# Substitute the placeholders in every subworkflow's remote environment block
# so each shim and the adapter pods share the generated bearer token. The
# legacy placeholder literal is assembled at runtime so the launcher template
# renderer does not try to replace it while rendering the manifest.
old_token_placeholder="_""_CRITERIA_REMOTE_TOKEN_""_"
find "$workflow_tmp" -name 'adapters.chcl' -exec sh -c '
    tok="$1"
    old="$2"
    shift 2
    for f; do
        sed -i \
            -e "s|CRITERIA_REMOTE_TOKEN_PLACEHOLDER|$tok|g" \
            -e "s|$old|$tok|g" \
            "$f"
    done
' sh "$token" "$old_token_placeholder" {} +

# The declarative workflow keeps 127.0.0.1:7778 as its portable default. Only
# the Kubernetes runtime widens the listen address so separate adapter pods can
# phone home. accept_token stays enabled because the engine requires it for
# non-loopback listen addresses.
find "$workflow_tmp" -name 'adapters.chcl' -exec sed -i \
    -e 's|listen_address = "127\.0\.0\.1:7778"|listen_address = "0.0.0.0:7778"|g' {} +

# The workflow HCL keeps its var.workflow_github_token / var.reviewer_github_token
# secret references untouched: the compiler requires direct var.<name> bindings.
# Instead the runner passes file: OriginRefs for those variables (--var below);
# the engine's resolveSecretVarOrigins reads them through the secrets provider
# stack (FileProvider) at run start and delivers the values to adapters over
# OpenSession - the SDK contract (D69: adapters never read their own process
# environment for workflow secrets). Tokens never appear as env vars or argv.

runtime_dir=$(mktemp -d)
runtime_vars="$runtime_dir/vars.json"
cleanup() {
    rm -rf "$run_dir" "$runtime_dir"
}
trap cleanup EXIT

jq -n \
    --arg ticket_id "$TICKET_ID" \
    --arg repo_dir "$REPO_DIR" \
    --arg intake_root "$INTAKE_ROOT" \
    --arg triage_root "$TRIAGE_ROOT" \
    --arg linear_review_state "$LINEAR_REVIEW_STATE" \
    --arg linear_triage_state "$LINEAR_TRIAGE_STATE" \
    --arg linear_work_state "$LINEAR_WORK_STATE" \
    --arg linear_done_state "$LINEAR_DONE_STATE" \
    --arg base_branch "$BASE_BRANCH" \
    --arg build_cmd "$BUILD_CMD" \
    --arg test_cmd "$TEST_CMD" \
    --arg ci_gate_cmd "$CI_GATE_CMD" \
    --arg adapter_memory_limit "${ADAPTER_MEMORY_LIMIT:-8Gi}" \
    --arg test_refs "$TEST_REFS" \
    --arg main_ref "$MAIN_REF" \
    --arg stable_ref "$STABLE_REF" \
    --arg design_intent_file "$DESIGN_INTENT_FILE" \
    --arg repro_workflow_dir "$REPRO_WORKFLOW_DIR" \
    --arg provider_base_url "$PROVIDER_BASE_URL" \
    --argjson allow_dirty "$ALLOW_DIRTY" \
    --argjson max_agent_visits "$MAX_AGENT_VISITS" \
    '{
        ticket_id: $ticket_id,
        repo_dir: $repo_dir,
        intake_root: $intake_root,
        triage_root: $triage_root,
        linear_review_state: $linear_review_state,
        linear_triage_state: $linear_triage_state,
        linear_work_state: $linear_work_state,
        linear_done_state: $linear_done_state,
        base_branch: $base_branch,
        build_cmd: $build_cmd,
        test_cmd: $test_cmd,
        ci_gate_cmd: $ci_gate_cmd,
        adapter_memory_limit: $adapter_memory_limit,
        test_refs: $test_refs,
        main_ref: $main_ref,
        stable_ref: $stable_ref,
        design_intent_file: $design_intent_file,
        repro_workflow_dir: $repro_workflow_dir,
        provider_base_url: $provider_base_url,
        allow_dirty: $allow_dirty,
        max_agent_visits: $max_agent_visits
    }' > "$runtime_vars"

# Server mode (CRI-133/134): when CASTLE_ADDR is set, criteria publishes run
# lifecycle to the castle control plane. Unset keeps the historical local
# file mode.
#
# Castle dev mode serves plaintext. The engine client refuses plaintext
# connections to non-loopback hosts unless TLS mode is explicitly disabled
# (CRI-138), so server mode opts out through the CRITERIA_SERVER_TLS env
# fallback of the --server-tls flag.
: "${CASTLE_ADDR:=}"
if [ -n "$CASTLE_ADDR" ]; then
    export CRITERIA_SERVER_TLS=disable
    set -- "$@" --server "$CASTLE_ADDR"
    # KB-344: CASTLE_ADDR is the operator's run-event proxy in the stamped
    # posture; --name carries the owning CriteriaRun so the proxy
    # attributes this engine's streams to the right run.
    : "${CRITERIA_RUN_NAME:=}"
    if [ -n "$CRITERIA_RUN_NAME" ]; then
        set -- "$@" --name "$CRITERIA_RUN_NAME"
    fi
    # KB-344 review remediation: the proxy enforces per-run enrollment —
    # the engine presents the CR-stamped, proxy-scoped token as its
    # bootstrap credential (X-Server-Bootstrap on Register). It opens
    # only the operator's run-event proxy for this run and is worthless
    # at castle; absent (e.g. lane posture without enrollment) the engine
    # registers tokenless and the proxy's documented gate decides.
    : "${CRITERIA_PROXY_ENROLLMENT_TOKEN:=}"
    if [ -n "$CRITERIA_PROXY_ENROLLMENT_TOKEN" ]; then
        set -- "$@" --server-bootstrap-token "$CRITERIA_PROXY_ENROLLMENT_TOKEN"
    fi
fi

# Debug-only events mirror (CRI-136): the events.ndjson dual-write is
# retired. Only an explicit EVENTS_FILE makes criteria additionally write
# the lifecycle stream to that path, for local debugging. Unset (default)
# runs castle-only: no events.ndjson is written anywhere in the run.
: "${EVENTS_FILE:=}"
if [ -n "$EVENTS_FILE" ]; then
    set -- "$@" --events-file "$EVENTS_FILE"
fi

# Secret variables are passed as file: OriginRefs: the engine resolves them
# through the FileProvider at run start (resolveSecretVarOrigins). Raw token
# values never appear in argv - only the mount paths.
/usr/local/bin/criteria apply "$workflow_tmp/$workflow_tree" \
    --var-file "$runtime_vars" \
    --var "linear_api_key=$LINEAR_API_KEY" \
    --var "workflow_github_token=file:/home/criteria/secrets/workflow_github_token" \
    --var "reviewer_github_token=file:/home/criteria/secrets/reviewer_github_token" \
    "$@" \
    --output concise

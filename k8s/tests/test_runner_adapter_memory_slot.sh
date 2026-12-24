#!/usr/bin/env bash
set -euo pipefail

# KB-431 review pin: the image-mode runner must DELIVER the declared
# adapterMemoryLimit tree slot (KB310ConfigSlotVariables) into vars.json as the
# adapter_memory_limit variable, defaulting to the operator's 8Gi when
# ADAPTER_MEMORY_LIMIT is unset. A tree that declares the slot (KB-310
# fail-closed) fails `criteria apply` when a declared slot is never populated,
# so silently dropping the delivery would wedge every adopting tree while
# docs/pod-topology.md keeps claiming delivery in both engine modes.
#
# The byte-identity cmp legs (test_criteria_k8s_chart.sh,
# test_operator_prereqs.sh) prove the copies agree with each other, but not
# that the contract exists at all: removing the two jq lines from all three
# copies in lockstep would leave every cmp green. The greps here pin the
# contract in each shipped copy: the canonical script, its generated chart
# copy, and the embedded pod-adapter-scripts ConfigMap.
#
# The Go engine never expands "${ADAPTER_MEMORY_LIMIT:-8Gi}" — the fallback
# literal must be pinned verbatim so a default change (or a rename of either
# side of the bridge) is caught. Source mode's equivalent is pinned in
# source_test.go (TestSourceRunnerScriptBehavior).

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

fail() {
    echo "FAIL: $1" >&2
    exit 1
}

TARGETS=(
    "$REPO_ROOT/k8s/pod-adapter-runner.sh"
    "$REPO_ROOT/charts/criteria-k8s/scripts/runner.sh"
    "$REPO_ROOT/k8s/operator-prereqs.yaml"
)

ARG_LINE='--arg adapter_memory_limit "${ADAPTER_MEMORY_LIMIT:-8Gi}"'
VAR_PAIR="adapter_memory_limit: \$adapter_memory_limit,"

for f in "${TARGETS[@]}"; do
    [ -f "$f" ] || fail "missing pinned runner copy: $f"

    count="$(grep -cF -- "$ARG_LINE" "$f" || true)"
    [ "$count" -eq 1 ] || \
        fail "$f carries --arg adapter_memory_limit (\"\"\${ADAPTER_MEMORY_LIMIT:-8Gi}\"\") $count times (expected exactly once — KB-431 image-mode slot delivery)"

    count="$(grep -cF -- "$VAR_PAIR" "$f" || true)"
    [ "$count" -eq 1 ] || \
        fail "$f carries the adapter_memory_limit vars.json pair $count times (expected exactly once — KB-431 image-mode slot delivery)"
done

echo "PASS: KB-431 adapter_memory_limit tree-slot delivery pinned in all three runner copies (canonical, chart, ConfigMap)"

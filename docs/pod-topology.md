# Pod topology & the network-only data contract

Scope: the k8s runner topology (criteria-k8s operator + per-scope adapter
pods) and the data-isolation contract it enforces. Normative for every
workflow executed on the cluster; the plan-of-record is CRI-214 (pod
topology section), CRI-237 (network-only data), CRI-236 (token handoff).

## Topology per run

    CriteriaRun (CR, watcher-stamped)
      └─ runner Job
           ├─ repo-clone (init container)   — per-ticket clone on the data PVC
           └─ workflow-runner                — criteria binary, fetches/applies
                                                the workflow source
                ├─ (per scope, per adapter) adp-<digest>-<scope> pods
                └─ remote shim on the runner (listen 0.0.0.0:7778)

- **Runner pod**: one per CriteriaRun. Mounts the data PVC (`/data`), the
  per-ticket repo clone, declared workflow volumes/secrets. Runs the engine
  in server mode (`CASTLE_ADDR`) streaming all lifecycle events to castle.
- **Adapter pods**: operator-spawned per **(subworkflow scope, adapter
  environment)** from `provision_wanted` events. A multi-scope run holds
  ~10 concurrent adapter pods by design — one per distinct (scope, adapter)
  pair; the same adapter name re-provisioned *inside one scope* is the leak
  class (fixed, CRI-253/302 era). Released at scope exit (`released` event →
  pod teardown). Adapter pods mount **no shared volumes by default** and
  receive no token files: they dial the runner over the network.

## Co-location rules (CRI-234/235)

- Adapters bound to the same **environment** within one scope share one pod
  (separate containers): one accept_token, one identity per environment
  instance.
- Pods holding mounts of the same **host-affinity PV** are scheduled onto the
  same host (NFS exempt — network-attached, no locality constraint).
- The engine **never shares volumes with adapters**: all engine↔adapter data
  flows over the network (shim channel), never a mounted PVC.

## Network-only data contract (CRI-237)

1. **Token handoff is on the wire.** The engine mints a per-scope
   `accept_token`, carried on the `provision_wanted` event wire; the operator
   injects it into the adapter pod env (`CRITERIA_REMOTE_TOKEN`), along with
   the routable `CRITERIA_REMOTE_HOST` (runner pod IP + shim port). Adapter
   pods hold no rotated-token files and read no discovery files — the shared
   PVC token-file surface exists only for pre-wire engines (legacy path).
2. **Adapter pod mounts.** A wire-shaped adapter pod mounts: the workflow
   object's declared volumes (re-sourcing `/data` when the workflow itself
   declares it — the declaration, not the delivery path, is what mounts
   data), declared CSI secrets (name references only; values ride
   OpenSession at identity handshake), and the pod-adapter scripts
   ConfigMap. It does not mount the run-state data volume implicitly.
3. **Working directory.** The engine injects the resolved environment
   working directory per session; per-scope shell adapters accept paths
   under `$HOME` or `CRITERIA_SHELL_ALLOWED_PATHS` — the k8s routes ship
   `CRITERIA_SHELL_ALLOWED_PATHS=/data` on every `/data` volume env map so
   the operator-injected `/data/...` working directories pass confinement.
4. **Secrets.** Declared `secrets` entries are SecretProviderClass
   name-references rendered to files by the CSI driver; the values reach the
   adapter over the OpenSession contract only — they are never in env vars,
   argv, or on the PVC.

## Identity & digest verification

Adapter pods present `CRITERIA_ADAPTER_NAME` (the adapter **type** — the
lockfile verifier keys by type, not node name) and the event's OCI
`digest`; the runner's lockfile check refuses a mismatching digest before
any session opens. The scope handshake binds `<scope>/<scope_instance_id>`;
an empty scope in per-scope mode is rejected by the shim.

## Run state (CRI-303)

Source-mode engine state lives under `/data/criteria-home/<runner-job>/`
(per-run, on the data PVC) so a runner-container restart resumes from
CRI-125 checkpoints instead of replaying fresh. Image-mode keeps its own
`/data/criteria` root; the two roots never share state.

## Adapter memory headroom (KB-431)

Every run's **headroom containers** — the runner, the run-duration adapter
containers, and the per-scope adapter/peer pods that host adapter sessions —
share one configurable memory **limit**; memory **requests are untouched**, so
scheduling is unchanged and the limit is burst headroom only. The default is
**8Gi** (the CRI-272/KB-95 raise history: 4Gi → 8Gi after adapter OOMs), and
it resolves per run:

1. The **config lane**: a repo's `configLibrary` entry `adapterMemoryLimit`
   (routes, KB-103 — the pinned ConfigMap's `adapterMemoryLimit` data key
   outranks the inline value; a KB-311 project binding carries the same
   `config.adapterMemoryLimit` slot), or the run spec's own
   `spec.adapterMemoryLimit` field. The rendered value is recorded in
   `status.configRender.adapterMemoryLimit` with the rest of the KB-103
   config render, and KB-310 unknown-slot rules apply: for an
   interface-bearing run — whichever lane carried the value (binding,
   configLibrary entry, or the spec directly) — the run fails closed
   unless the tree declares the `adapterMemoryLimit` slot
   (`adapter_memory_limit` variable). When the tree declares the slot the
   value is delivered to the tree as that variable in both engine modes
   (the source-mode `--var` bridge and the image-mode `vars.json`).
2. The **jobbuilder** (criteria-k8s): the resolved limit feeds the
   `workflowRunnerContainer`/source-mode runner limits, the
   copilot/shell blocks of `adapterResources`/`adapterContainer`, and the
   peer container's per-member max (base kinds stay at their fixed 2Gi).
   The runner env carries it as `ADAPTER_MEMORY_LIMIT` (image and source
   mode) so the session-side can observe its headroom. The value sits
   behind a **2Gi floor** (`AdapterMemoryLimitFloor`): the consuming
   containers keep fixed **2Gi memory requests**, so any resolved limit
   below the floor would render requests > limits — a spec the API server
   refuses at every child Job/pod create. Admission (`validateConfigEntry`,
   KB-310 fail-closed) rejects such a value like the other bad-value
   shapes, and a hand-written CR below the floor falls back to the 8Gi
   default with a warning — a bad value never blocks a run from starting,
   because it is never rendered (unparseable and non-positive values fall
   back the same way).

Heavy repos opt up explicitly (e.g. `12Gi` for
criteria-typescript-adapter-claude-agent — KB-421 saw the claude-agent peer
OOMKilled at the 8Gi default, fixed live with an in-place pod resize before
the knob existed).

## Teardown

Operator-mediated: per-scope adapter pods are deleted when the engine emits
`released` for the (scope, environment) pair; finished-run children are
swept by the operator's retention loop; the runner Job is owned by the CR
(owner-ref cascade). The operator never sits inside the engine↔adapter
communication path — it actuates k8s objects only (castle is the control
plane; see CRI-133/134/237).
// KB-103: a CriteriaRun pinned to a per-repo config ConfigMap executes on
// that ConfigMap's values rendered ONCE at admission, with the render
// recorded into status.configRender (config provenance). Later passes
// re-verify the pin only; a ConfigMap replaced under an admitted run fails
// it fast with a ConfigRenderDrift condition instead of silently switching
// its config — the workflowSource ref-pin fail-closed symmetry (CRI-226).
package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/castle"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/controller"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/jobbuilder"
)

const (
	repoCM        = "workflow-example"
	repoCMStamped = "77"
	repoCMPatched = "99"
)

// newRepoCM builds the per-repo config ConfigMap as a routes configLibrary
// entry renders it: camelCase command keys in the execution namespace.
func newRepoCM(resourceVersion string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            repoCM,
			Namespace:       "default",
			ResourceVersion: resourceVersion,
		},
		Data: map[string]string{
			"testCmd":   "make ci-test",
			"ciGateCmd": "make ci && make vuln-scan",
		},
	}
}

// newConfigRun builds a run like the KB-103 watchers stamp them: fallback
// command fields plus the config pin.
func newConfigRun(name string, pin *criteriav1.CriteriaRunConfigRef) *criteriav1.CriteriaRun {
	run := newProbeRun(name)
	run.Spec.BuildCmd = "flag-build"
	run.Spec.TestCmd = "flag-test"
	run.Spec.CIGateCmd = "flag-gate"
	run.Spec.ConfigRef = pin
	return run
}

// runnerCommandEnv reads the run's runner-job env for BUILD_CMD /
// TEST_CMD / CI_GATE_CMD.
func runnerCommandEnv(t *testing.T, cl client.Client, run *criteriav1.CriteriaRun) map[string]string {
	t.Helper()
	var job batchv1.Job
	err := cl.Get(context.Background(), types.NamespacedName{
		Name: jobbuilder.RunnerJobName(run), Namespace: run.Namespace,
	}, &job)
	require.NoError(t, err, "runner Job must exist")
	for i := range job.Spec.Template.Spec.Containers {
		c := &job.Spec.Template.Spec.Containers[i]
		if c.Name != jobbuilder.RunnerContainerName {
			continue
		}
		env := make(map[string]string)
		for _, e := range c.Env {
			env[e.Name] = e.Value
		}
		return env
	}
	t.Fatal("runner job has no workflow-runner container")
	return nil
}

func configRunClient(t *testing.T, scheme *runtime.Scheme, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&criteriav1.CriteriaRun{}).
		WithObjects(objs...).
		Build()
}

// The admission pass renders the pinned ConfigMap: its data keys outrank
// the spec fields per key, the render is stamped into status with the CM's
// live resourceVersion, and the runner Job's env carries the rendered
// commands.
func TestReconcileStampsConfigRenderAtAdmission(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-render", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	// A key the CM does not carry keeps the spec field value.
	run.Spec.BuildCmd = "spec-kept-build"

	cl := configRunClient(t, scheme, run, newRepoCM(repoCMStamped))
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	require.NotNil(t, after.Status.ConfigRender, "the render must be recorded for provenance")
	render := *after.Status.ConfigRender
	assert.Equal(t, repoCM, render.ConfigMap)
	assert.Equal(t, repoCMStamped, render.ResourceVersion, "the render records the CM rv observed")
	assert.Equal(t, "make ci-test", render.TestCmd, "CM data outranks the spec field")
	assert.Equal(t, "make ci && make vuln-scan", render.CIGateCmd)
	assert.Equal(t, "spec-kept-build", render.BuildCmd, "a key the CM omits keeps the spec value")

	env := runnerCommandEnv(t, cl, run)
	assert.Equal(t, "make ci-test", env["TEST_CMD"], "the runner env carries the CM value")
	assert.Equal(t, "make ci && make vuln-scan", env["CI_GATE_CMD"])
	assert.Equal(t, "spec-kept-build", env["BUILD_CMD"])
}

// A verify-only pass rebuilds a deleted child Job on the RECORDED render,
// not the watcher's stamp: a run keeps executing its admitted config even
// when the reconcile falls into rebuild territory.
func TestReconcileRebuildsJobsOnRecordedRender(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-rebuild", &criteriav1.CriteriaRunConfigRef{Name: repoCM})
	cl := configRunClient(t, scheme, run, newRepoCM(repoCMStamped))
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)
	env := runnerCommandEnv(t, cl, run)
	require.Equal(t, "make ci && make vuln-scan", env["CI_GATE_CMD"], "the CM value outranks the watcher stamp")

	// A later pass re-verifies the pin (unchanged rv) and rebuilds whatever
	// child Job is missing — the rebuild must carry the recorded render.
	var job batchv1.Job
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{
		Name: jobbuilder.RunnerJobName(run), Namespace: run.Namespace,
	}, &job))
	require.NoError(t, cl.Delete(context.Background(), &job))

	reconcileOnce(t, r, run)

	rebuilt := runnerCommandEnv(t, cl, run)
	assert.Equal(t, "make ci && make vuln-scan", rebuilt["CI_GATE_CMD"], "the rebuild threads the recorded render, not the watcher stamp")
	assert.Equal(t, "make ci-test", rebuilt["TEST_CMD"])

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	require.NotNil(t, after.Status.ConfigRender)
	assert.Equal(t, repoCMStamped, after.Status.ConfigRender.ResourceVersion, "the verify-only pass never re-derives")
}

// A run without a config pin behaves exactly as before KB-103: the render
// (when anything is configured) records the spec fields alone, and the
// runner env threads them as before.
func TestReconcileConfigRenderWithoutPin(t *testing.T) {
	t.Run("spec commands only", func(t *testing.T) {
		scheme := newScheme(t)
		run := newConfigRun("kb103-nopin", nil)
		cl := configRunClient(t, scheme, run)
		r := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, r, run)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
		require.NotNil(t, after.Status.ConfigRender)
		render := *after.Status.ConfigRender
		assert.Empty(t, render.ConfigMap)
		assert.Equal(t, "flag-build", render.BuildCmd)
		assert.Equal(t, "flag-test", render.TestCmd)
		assert.Equal(t, "flag-gate", render.CIGateCmd)
	})

	t.Run("fully unconfigured run stays render-free", func(t *testing.T) {
		scheme := newScheme(t)
		run := newProbeRun("kb103-unconfigured")
		cl := configRunClient(t, scheme, run)
		r := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, r, run)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
		assert.Nil(t, after.Status.ConfigRender, "no pin and no commands: nil keeps the pre-KB-103 shape")
	})
}

// KB-154: the pinned ConfigMap's baseBranch key outranks the spec field
// (the release-branch slice renders like the command fields), the render
// records it for provenance, and the runner env carries the rendered
// value; a CM without the key keeps the watcher-stamped spec value.
func TestReconcileConfigRenderBaseBranch(t *testing.T) {
	cm := func(rv string, baseBranch string) *corev1.ConfigMap {
		data := map[string]string{"buildCmd": "make release-build"}
		if baseBranch != "" {
			data["baseBranch"] = baseBranch
		}
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "repo-a-v060",
				Namespace:       "default",
				ResourceVersion: rv,
			},
			Data: data,
		}
	}
	run := func(name, specBase string, rv string) *criteriav1.CriteriaRun {
		r := newProbeRun(name)
		r.Spec.BuildCmd = "flag-build"
		r.Spec.BaseBranch = specBase
		r.Spec.ConfigRef = &criteriav1.CriteriaRunConfigRef{Name: "repo-a-v060", ResourceVersion: rv}
		return r
	}
	t.Run("CM baseBranch outranks the spec field and lands in env", func(t *testing.T) {
		scheme := newScheme(t)
		r0 := run("kb154-render-cm-branch", "watcher-main", repoCMStamped)
		cl := configRunClient(t, scheme, r0, cm(repoCMStamped, "v0.6.0-release"))
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(r0), &after))
		require.NotNil(t, after.Status.ConfigRender)
		assert.Equal(t, "v0.6.0-release", after.Status.ConfigRender.BaseBranch, "the CM value records")
		assert.Equal(t, "make release-build", after.Status.ConfigRender.BuildCmd)
		assert.Equal(t, "watcher-main", after.Spec.BaseBranch, "the persisted spec keeps the watcher's stamp; only the render record and env carry the CM value")
		env := runnerCommandEnv(t, cl, r0)
		assert.Equal(t, "v0.6.0-release", env["BASE_BRANCH"], "the runner forks/PRs against the release branch")
		assert.Equal(t, "make release-build", env["BUILD_CMD"])
	})
	t.Run("CM without the key keeps the watcher stamp", func(t *testing.T) {
		scheme := newScheme(t)
		r0 := run("kb154-render-spec-branch", "watcher-main", repoCMStamped)
		cl := configRunClient(t, scheme, r0, cm(repoCMStamped, ""))
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(r0), &after))
		require.NotNil(t, after.Status.ConfigRender)
		assert.Equal(t, "watcher-main", after.Status.ConfigRender.BaseBranch, "the spec field records")
	})
	t.Run("a baseBranch alone never manufactures a render", func(t *testing.T) {
		// hasSpecRender stays command-gated (KB-103): the render-free shape
		// of an unconfigured run must not loosen for the new field.
		scheme := newScheme(t)
		r0 := newProbeRun("kb154-branch-only")
		r0.Spec.BaseBranch = "watcher-main"
		cl := configRunClient(t, scheme, r0)
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(r0), &after))
		assert.Nil(t, after.Status.ConfigRender, "no pin and no commands: still render-free")
	})
}

// KB-431: the pinned ConfigMap's adapterMemoryLimit key outranks the spec
// field like every KB-103 config slot; the render records it, the runner
// env carries the resolved value, and the generated runner container's
// memory LIMIT is the rendered quantity (requests untouched).
func TestReconcileConfigRenderAdapterMemoryLimit(t *testing.T) {
	cm := func(rv, memoryLimit string) *corev1.ConfigMap {
		data := map[string]string{"buildCmd": "make release-build"}
		if memoryLimit != "" {
			data["adapterMemoryLimit"] = memoryLimit
		}
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "repo-a-v060",
				Namespace:       "default",
				ResourceVersion: rv,
			},
			Data: data,
		}
	}
	newRun := func(name, specLimit string, rv string) *criteriav1.CriteriaRun {
		r := newProbeRun(name)
		r.Spec.BuildCmd = "flag-build"
		r.Spec.AdapterMemoryLimit = specLimit
		r.Spec.ConfigRef = &criteriav1.CriteriaRunConfigRef{Name: "repo-a-v060", ResourceVersion: rv}
		return r
	}
	runnerMemory := func(t *testing.T, cl client.Client, run *criteriav1.CriteriaRun) (limit, request string) {
		t.Helper()
		var job batchv1.Job
		require.NoError(t, cl.Get(context.Background(), types.NamespacedName{
			Name: jobbuilder.RunnerJobName(run), Namespace: run.Namespace,
		}, &job))
		for _, c := range job.Spec.Template.Spec.Containers {
			if c.Name != jobbuilder.RunnerContainerName {
				continue
			}
			limitQ := c.Resources.Limits[corev1.ResourceMemory]
			requestQ := c.Resources.Requests[corev1.ResourceMemory]
			return limitQ.String(), requestQ.String()
		}
		t.Fatal("runner container missing")
		return "", ""
	}

	t.Run("CM adapterMemoryLimit outranks the spec field and shapes the runner Job", func(t *testing.T) {
		scheme := newScheme(t)
		r0 := newRun("kb431-render-cm-limit", "8Gi", repoCMStamped)
		cl := configRunClient(t, scheme, r0, cm(repoCMStamped, "12Gi"))
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(r0), &after))
		require.NotNil(t, after.Status.ConfigRender)
		assert.Equal(t, "12Gi", after.Status.ConfigRender.AdapterMemoryLimit, "the CM value records")
		assert.Equal(t, "8Gi", after.Spec.AdapterMemoryLimit, "the persisted spec keeps the watcher's stamp; the render carries the CM value")
		env := runnerCommandEnv(t, cl, r0)
		assert.Equal(t, "12Gi", env["ADAPTER_MEMORY_LIMIT"], "the runner env carries the resolved headroom")
		limit, request := runnerMemory(t, cl, r0)
		assert.Equal(t, "12Gi", limit, "the runner container limits on the rendered value (KB-421 evidence: peer OOMKilled at 8Gi)")
		assert.Equal(t, "2Gi", request, "the memory request stays fixed — scheduling unchanged")
	})
	t.Run("CM without the key keeps the spec-stamped limit", func(t *testing.T) {
		scheme := newScheme(t)
		r0 := newRun("kb431-render-spec-limit", "12Gi", repoCMStamped)
		cl := configRunClient(t, scheme, r0, cm(repoCMStamped, ""))
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		var after criteriav1.CriteriaRun
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(r0), &after))
		require.NotNil(t, after.Status.ConfigRender)
		assert.Equal(t, "12Gi", after.Status.ConfigRender.AdapterMemoryLimit, "the spec field records")
		limit, _ := runnerMemory(t, cl, r0)
		assert.Equal(t, "12Gi", limit)
	})
	t.Run("unset everywhere keeps the built-in 8Gi", func(t *testing.T) {
		scheme := newScheme(t)
		r0 := newRun("kb431-render-default-limit", "", repoCMStamped)
		cl := configRunClient(t, scheme, r0, cm(repoCMStamped, ""))
		rr := newProbeReconciler(cl, scheme, nil)

		reconcileOnce(t, rr, r0)

		env := runnerCommandEnv(t, cl, r0)
		assert.Equal(t, "8Gi", env["ADAPTER_MEMORY_LIMIT"], "default behavior unchanged when unset")
		limit, _ := runnerMemory(t, cl, r0)
		assert.Equal(t, "8Gi", limit)
	})
}

// A name-only pin whose ConfigMap does not exist at admission renders the
// spec fields alone instead of failing the run (a run may be admitted
// before its repo's config CM is first created).
func TestReconcileNameonlyPinAbsentConfigMapRendersSpecFields(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-absent", &criteriav1.CriteriaRunConfigRef{Name: repoCM})
	cl := configRunClient(t, scheme, run)
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	require.NotNil(t, after.Status.ConfigRender)
	render := *after.Status.ConfigRender
	assert.Empty(t, render.ConfigMap, "no ConfigMap behind the render")
	assert.Equal(t, "flag-build", render.BuildCmd)
	env := runnerCommandEnv(t, cl, run)
	assert.Equal(t, "flag-build", env["BUILD_CMD"])
	_, ok := conditionFor(after.Status, controller.ConditionConfigRenderDrift)
	assert.False(t, ok, "an absent CM with no declared rv is not drift")
}

// A pinned resourceVersion that no longer matches the ConfigMap live read
// fails the run fast BEFORE any child Job is created or the ConfigMap is
// adopted (fail closed on drift).
func TestReconcileFailsClosedWhenPinnedConfigMapDrifts(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-drift-admission", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	cl := configRunClient(t, scheme, run, newRepoCM(repoCMPatched))
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	assert.Equal(t, criteriav1.PhaseFailed, after.Status.Phase)
	cond, ok := conditionFor(after.Status, controller.ConditionConfigRenderDrift)
	require.True(t, ok, "the ConfigRenderDrift condition must be stamped")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Contains(t, cond.Message, "was pinned at resourceVersion \"77\"")
	assert.Contains(t, cond.Message, "now reads \"99\"")
	assert.Nil(t, after.Status.ConfigRender, "nothing was rendered: no adopt")
	_, found := runnerJobImageFor(t, cl, run)
	assert.False(t, found, "no child Job may be admitted on a drifted pin")
}

// The stamp-at-creation guarantee: a run admitted under config X keeps
// config X. Patching the ConfigMap after admission fails the run fast
// with ConfigRenderDrift instead of silently switching its config; the
// recorded render survives.
func TestReconcileConfigPatchUnderRunningRunFailsFast(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-inflight", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	cl := configRunClient(t, scheme, run, newRepoCM(repoCMStamped))
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	require.NotNil(t, after.Status.ConfigRender)
	recorded := *after.Status.ConfigRender
	require.Equal(t, repoCMStamped, recorded.ResourceVersion)

	// The routed config ConfigMap is patched in place after admission;
	// the fake client bumps the resourceVersion on update.
	var cm corev1.ConfigMap
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: repoCM, Namespace: "default"}, &cm))
	cm.Data["ciGateCmd"] = "make new-gate"
	require.NoError(t, cl.Update(context.Background(), &cm))
	var patched corev1.ConfigMap
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: repoCM, Namespace: "default"}, &patched))
	require.NotEqual(t, repoCMStamped, patched.ResourceVersion, "the patch must move the rv for the drift to be observable")

	reconcileOnce(t, r, run)

	var drifted criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &drifted))
	require.NotNil(t, drifted.Status.ConfigRender, "the render is never re-derived")
	assert.Equal(t, recorded, *drifted.Status.ConfigRender, "the run keeps executing config X")
	assert.Equal(t, "make ci && make vuln-scan", drifted.Status.ConfigRender.CIGateCmd)
	assert.Equal(t, criteriav1.PhaseFailed, drifted.Status.Phase)
	cond, ok := conditionFor(drifted.Status, controller.ConditionConfigRenderDrift)
	require.True(t, ok, "the drift fires instead of a silent switch")
	assert.Contains(t, cond.Message, "was pinned at resourceVersion \"77\"")
	assert.Contains(t, cond.Message, "now reads \""+patched.ResourceVersion+"\"")
	_, found := runnerJobImageFor(t, cl, run)
	assert.False(t, found, "child Jobs are torn down so nothing keeps running on stale config")
}

// A pinned CM deleted after admission also fails the run fast: the pin
// cannot be rendered.
func TestReconcilePinnedConfigMapDeletedFailsFast(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-deleted", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	// The CM never existed: the pin declares an rv the cluster cannot honor.
	cl := configRunClient(t, scheme, run)
	r := newProbeReconciler(cl, scheme, nil)

	reconcileOnce(t, r, run)

	var after criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	assert.Equal(t, criteriav1.PhaseFailed, after.Status.Phase)
	cond, ok := conditionFor(after.Status, controller.ConditionConfigRenderDrift)
	require.True(t, ok, "deleting the pinned CM under a run is drift, not a silent spec-fields fallback")
	assert.Contains(t, cond.Message, "no longer exists")
}

// A CM read failure that is neither drift nor not-found must NOT fail the
// run: the reconcile error propagates so the controller backoff retries.
func TestReconcileConfigMapReadErrorDefersInsteadOfFailing(t *testing.T) {
	scheme := newScheme(t)
	run := newConfigRun("kb103-readerr", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})

	failingGet := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&criteriav1.CriteriaRun{}).
		WithObjects(run).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				if key.Name == repoCM {
					return errors.New("simulated ConfigMap read flake (non-404)")
				}
				return nil
			},
		}).
		Build()
	r := newProbeReconciler(failingGet, scheme, nil)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.Error(t, err, "the CM read error propagates for backoff retry (the run is not failed)")
	var after criteriav1.CriteriaRun
	require.NoError(t, failingGet.Get(context.Background(), client.ObjectKeyFromObject(run), &after))
	assert.NotEqual(t, criteriav1.PhaseFailed, after.Status.Phase, "an infrastructure read failure must not fail the run")
}

// runAdapterPod builds the per-scope adapter-labeled pod (same shape as the
// internal-package fixture) for the drift-cleanup tests.
func runAdapterPod(name, runName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				jobbuilder.LabelRun:  runName,
				jobbuilder.LabelRole: jobbuilder.RoleAdapter,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "adapter", Image: "adp:1"}}},
	}
}

// The KB-314 reorder must not loosen the drift-path cleanup: a drifted pin
// still reaps the child Job AND the per-scope adapter pods (the adapters
// dial the runner's shim, which dies with the Job — the CRI-130..142
// failure mode), the archive record lands before the runner evidence is
// destroyed (status write first, then gate, then deletes), and the
// admission slot is free once the pass returns. Without the per-scope
// adapter sweep this test fails on the surviving adapter pod.
func TestReconcileConfigRenderDriftSweepsAdapterPods(t *testing.T) {
	run := newConfigRun("kb103-drift-adapters", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	run.Spec.PerScopeSessions = true
	adapter := runAdapterPod("adp-drift-0", run.Name)
	other := runAdapterPod("adp-keep-0", "kb103-other-run")
	harness := newGateHarness(t, run, newRepoCM(repoCMStamped), adapter, other)
	cl, archiver := harness.cl, harness.archiver
	r := harness.reconciler()

	// Admission renders config X at rv 77 and builds the runner Job; the
	// adapter pods must survive a healthy pass.
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.NoError(t, err)
	var pods corev1.PodList
	require.NoError(t, cl.List(context.Background(), &pods, client.InNamespace(run.Namespace)))
	require.Len(t, pods.Items, 2, "admission must not sweep adapter pods")

	// The pinned CM is patched in place; the rv moves and the next pass
	// fails the run fast on drift.
	var cm corev1.ConfigMap
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: repoCM, Namespace: run.Namespace}, &cm))
	cm.Data["ciGateCmd"] = "make new-gate"
	require.NoError(t, cl.Update(context.Background(), &cm))

	archiver.jobProbe = func() int { return childJobCount(t, cl, run.Namespace) }
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.NoError(t, err)

	assert.Equal(t, 1, archiver.keyCount(), "the drift archive landed")
	require.NotEmpty(t, archiver.calls.archivedKeys)
	assert.True(t, strings.HasPrefix(archiver.calls.archivedKeys[0], castle.CRUIDArchiveKeyPrefix),
		"a run without a castle run id archives under the cr-uid fallback: %s", archiver.calls.archivedKeys[0])
	assert.Equal(t, []int{1}, archiver.calls.jobsAtArchive, "the runner Job still existed when the record was written")

	var updated criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &updated))
	assert.Equal(t, criteriav1.PhaseFailed, updated.Status.Phase)
	cond, ok := conditionFor(updated.Status, controller.ConditionConfigRenderDrift)
	require.True(t, ok, "the ConfigRenderDrift condition must be stamped")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)

	var jobs batchv1.JobList
	require.NoError(t, cl.List(context.Background(), &jobs, client.InNamespace(run.Namespace)))
	assert.Empty(t, jobs.Items, "the child Job is reaped after the record landed")

	require.NoError(t, cl.List(context.Background(), &pods, client.InNamespace(run.Namespace)))
	require.Len(t, pods.Items, 1, "only this run's adapter pods are swept")
	assert.Equal(t, "adp-keep-0", pods.Items[0].Name, "adapter pods of other runs survive")

	// The slot was released by the drift pass: a second dev run on the same
	// repo is admitted, not parked behind the drifted one. CRI-291: it is
	// picked up by its own requeue, not a nested reconcile.
	next := newConfigRun("kb103-next-queued", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	nextAdmitted, _, prevRunning := r.Queue.Enqueue(next)
	assert.True(t, nextAdmitted, "the drift pass released the admission slot")
	assert.Nil(t, prevRunning, "no run may still hold the slot")
}

// The release-before-gate alignment (CRI-291): a failing archive write must
// not leave the admission slot held by the drift pass. The evidence stays
// parked (nothing is reaped while the record is missing, TerminalArchivePending
// is stamped), the run requeues with backoff, and the queue admits the next
// run; when the archive recovers the sweep completes.
func TestReconcileConfigRenderDriftFailingArchiveReleasesSlot(t *testing.T) {
	run := newConfigRun("kb103-drift-noslot", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	run.Spec.PerScopeSessions = true
	adapter := runAdapterPod("adp-drift-0", run.Name)
	harness := newGateHarness(t, run, newRepoCM(repoCMStamped), adapter)
	cl, archiver := harness.cl, harness.archiver
	r := harness.reconciler()

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.NoError(t, err, "admission renders config X")

	var cm corev1.ConfigMap
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: repoCM, Namespace: run.Namespace}, &cm))
	cm.Data["ciGateCmd"] = "make new-gate"
	require.NoError(t, cl.Update(context.Background(), &cm))

	archiver.err = connect.NewError(connect.CodeUnavailable, nil)
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.Error(t, err, "the failed archive requeues with backoff (returned error)")

	var drifted criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &drifted))
	assert.Equal(t, criteriav1.PhaseFailed, drifted.Status.Phase)
	assert.Empty(t, drifted.Status.ArchiveID)
	assert.True(t, pendingConditionTrue(&drifted), "TerminalArchivePending is stamped")
	assert.Equal(t, 0, archiver.keyCount(), "nothing was archived")
	assert.Equal(t, 1, childJobCount(t, cl, run.Namespace), "the child Job survives an unarchived pass")

	// The release-before-gate ordering is discriminated by a second dev run
	// on the same repo: it can only be admitted while the drifted run no
	// longer holds the slot.
	next := newConfigRun("kb103-next-queued", &criteriav1.CriteriaRunConfigRef{Name: repoCM, ResourceVersion: repoCMStamped})
	nextAdmitted, _, prevRunning := r.Queue.Enqueue(next)
	assert.True(t, nextAdmitted, "the failed gate must not hold the admission slot")
	assert.Nil(t, prevRunning, "no run may still hold the slot")

	// The write leg recovers: the terminal branch lands the record and the
	// terminal-cleanup guarantee reaps the Job and the adapter pods.
	archiver.err = nil
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)})
	require.NoError(t, err)

	var recovered criteriav1.CriteriaRun
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(run), &recovered))
	assert.Equal(t, 1, archiver.keyCount())
	assert.NotEmpty(t, recovered.Status.ArchiveID)
	assert.False(t, pendingConditionTrue(&recovered))
	assert.Equal(t, 0, childJobCount(t, cl, run.Namespace))
	var pods corev1.PodList
	require.NoError(t, cl.List(context.Background(), &pods, client.InNamespace(run.Namespace)))
	assert.Empty(t, pods.Items, "the adapter pods are swept once archived")
}

package jobbuilder

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// AdapterMemoryLimitDefault is the adapter/peer/runner memory limit when a
// run resolves nothing: the historical hardcoded literal (CRI-272/KB-95
// raise history: 4Gi -> 8Gi after adapter OOMs). It is burst headroom only
// — memory requests are untouched, so scheduling is unchanged.
const AdapterMemoryLimitDefault = "8Gi"

// AdapterMemoryLimitEnvVar carries the resolved limit into the runner
// container so the session-side (tree/scripts) can observe what headroom
// its adapters were scheduled with.
const AdapterMemoryLimitEnvVar = "ADAPTER_MEMORY_LIMIT"

// adapterMemoryLimit resolves a run's adapter memory limit: the run's
// rendered spec field (KB-103 config render: a project binding/repo-config
// value applied onto the spec outranks the author's own spec field), then
// the built-in default. A set value that fails to parse, is non-positive,
// or sits below the adapters' shared floor (criteriav1.AdapterMemoryLimitFloor
// — the floor rationale lives with the constant) falls back to the default
// with a warning — the limit never blocks a run from starting, and an
// un-usable value cannot be honored safely: below the floor the rendered
// requests would exceed the limit and the API server would refuse every
// child Job/pod create.
func adapterMemoryLimit(run *criteriav1.CriteriaRun) resource.Quantity {
	def := resource.MustParse(AdapterMemoryLimitDefault)
	if run == nil {
		return def
	}
	raw := strings.TrimSpace(run.Spec.AdapterMemoryLimit)
	if raw == "" {
		return def
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		ctrllog.Log.Error(err, "invalid adapterMemoryLimit on CriteriaRun; using the default",
			"run", run.GetName(),
			"namespace", run.GetNamespace(),
			"value", raw,
			"default", AdapterMemoryLimitDefault,
		)
		return def
	}
	if q.Sign() <= 0 {
		ctrllog.Log.Error(fmt.Errorf("must be a positive quantity, got %q", raw), "invalid adapterMemoryLimit on CriteriaRun; using the default",
			"run", run.GetName(),
			"namespace", run.GetNamespace(),
			"value", raw,
			"default", AdapterMemoryLimitDefault,
		)
		return def
	}
	if floor := criteriav1.AdapterMemoryLimitFloorQuantity(); q.Cmp(floor) < 0 {
		ctrllog.Log.Error(fmt.Errorf("must be at least %s to stay above the containers' fixed 2Gi memory requests, got %q", criteriav1.AdapterMemoryLimitFloor, raw),
			"adapterMemoryLimit below the floor on CriteriaRun; using the default",
			"run", run.GetName(),
			"namespace", run.GetNamespace(),
			"value", raw,
			"floor", criteriav1.AdapterMemoryLimitFloor,
			"default", AdapterMemoryLimitDefault,
		)
		return def
	}
	return q
}

// adapterMemoryLimitEnv builds the runner env entries carrying the resolved
// limit; appended via appendEnvDistinct so test fixtures override it.
func adapterMemoryLimitEnv(run *criteriav1.CriteriaRun) []corev1.EnvVar {
	q := adapterMemoryLimit(run)
	return []corev1.EnvVar{{
		Name:  AdapterMemoryLimitEnvVar,
		Value: q.String(),
	}}
}

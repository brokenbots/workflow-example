package jobbuilder_test

import (
	"testing"

	criteriav1 "github.com/brokenbots/workflow-example/criteria-k8s/api/v1"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/events"
	"github.com/brokenbots/workflow-example/criteria-k8s/internal/jobbuilder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// KB-431: the adapters' memory limit is burst headroom only — requests stay
// fixed, so scheduling is unchanged no matter what a repo opts up to. Every
// assertion here pairs the limit with a requests shape check.

func limitMemory(t *testing.T, container corev1.Container) (limit, request string) {
	t.Helper()
	if q, ok := container.Resources.Limits[corev1.ResourceMemory]; ok {
		limit = q.String()
	}
	if q, ok := container.Resources.Requests[corev1.ResourceMemory]; ok {
		request = q.String()
	}
	return limit, request
}

func limitCPU(container corev1.Container) string {
	if q, ok := container.Resources.Limits[corev1.ResourceCPU]; ok {
		return q.String()
	}
	return ""
}

// memRun builds a minimal image-mode CriteriaRun with an optional
// adapterMemoryLimit override.
func memRun(name, memoryLimit string) *criteriav1.CriteriaRun {
	run := &criteriav1.CriteriaRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "criteria-jobs"},
		Spec: criteriav1.CriteriaRunSpec{
			TicketID:        "KB-431",
			RepoURL:         "https://github.com/brokenbots/workflow-example.git",
			Image:           "localhost:5000/workflow-example:dev",
			MaxAgentVisits:  1,
			ProviderBaseURL: "http://provider/v1",
		},
	}
	run.Spec.AdapterMemoryLimit = memoryLimit
	return run
}

// KB-431 acceptance: a configured limit reaches the generated runner
// container; the default stays exactly the historical 8Gi when unset. The
// ADAPTER_MEMORY_LIMIT env threads the resolved value so the session-side
// can observe its headroom.
func TestAdapterMemoryLimitRunnerContainer(t *testing.T) {
	runnerContainer := func(job *batchv1.Job) corev1.Container {
		for _, c := range job.Spec.Template.Spec.Containers {
			if c.Name == jobbuilder.RunnerContainerName {
				return c
			}
		}
		t.Fatal("runner container missing from the generated Job")
		return corev1.Container{}
	}

	t.Run("unset keeps the 8Gi default and requests", func(t *testing.T) {
		job := jobbuilder.BuildRunnerJob(memRun("kb431-default", ""), jobbuilder.Defaults{})
		require.NotNil(t, job)
		limit, request := limitMemory(t, runnerContainer(job))
		assert.Equal(t, "8Gi", limit, "the default must stay the historical 8Gi literal")
		assert.Equal(t, "2Gi", request, "memory requests are burst-untouched (KB-431)")
		assert.Equal(t, jobbuilder.AdapterMemoryLimitDefault, envValue(runnerContainer(job).Env, jobbuilder.AdapterMemoryLimitEnvVar))
	})

	t.Run("12Gi override reaches the runner limit", func(t *testing.T) {
		job := jobbuilder.BuildRunnerJob(memRun("kb431-12", "12Gi"), jobbuilder.Defaults{})
		require.NotNil(t, job)
		limit, request := limitMemory(t, runnerContainer(job))
		assert.Equal(t, "12Gi", limit)
		assert.Equal(t, "2Gi", request, "the override must not touch scheduling requests")
		assert.Equal(t, "12Gi", envValue(runnerContainer(job).Env, jobbuilder.AdapterMemoryLimitEnvVar))
	})

	t.Run("unparseable value falls back to the default", func(t *testing.T) {
		job := jobbuilder.BuildRunnerJob(memRun("kb431-garbage", "banana"), jobbuilder.Defaults{})
		require.NotNil(t, job)
		limit, request := limitMemory(t, runnerContainer(job))
		assert.Equal(t, "8Gi", limit, "an unparseable override must not fail the render")
		assert.Equal(t, "2Gi", request)
		assert.Equal(t, "8Gi", envValue(runnerContainer(job).Env, jobbuilder.AdapterMemoryLimitEnvVar))
	})
}

// The run-duration adapter (legacy Job) carries the resolved limit in its
// copilot/shell blocks only; the CPU shapes stay fixed.
func TestAdapterMemoryLimitAdapterContainer(t *testing.T) {
	for _, tc := range []struct{ kind, request string }{
		{"copilot", "2Gi"},
		{"shell", "512Mi"},
	} {
		t.Run(tc.kind+" unset keeps 8Gi", func(t *testing.T) {
			job := jobbuilder.BuildAdapterJob(memRun("kb431-adp-default", ""), jobbuilder.Defaults{}, tc.kind)
			require.NotNil(t, job)
			c := job.Spec.Template.Spec.Containers[0]
			limit, request := limitMemory(t, c)
			assert.Equal(t, "8Gi", limit)
			assert.Equal(t, tc.request, request)
			assert.Equal(t, "2", limitCPU(c), "CPU shapes stay fixed (KB-431 touches memory only; 2000m parses to 2)")
		})
		t.Run(tc.kind+" override reaches 12Gi", func(t *testing.T) {
			job := jobbuilder.BuildAdapterJob(memRun("kb431-adp-12", "12Gi"), jobbuilder.Defaults{}, tc.kind)
			require.NotNil(t, job)
			c := job.Spec.Template.Spec.Containers[0]
			limit, request := limitMemory(t, c)
			assert.Equal(t, "12Gi", limit)
			assert.Equal(t, tc.request, request, "the override must not touch scheduling requests")
			assert.Equal(t, "2", limitCPU(c))
		})
	}
}

// KB-421 evidence container: the peer pod is where the claude-agent session
// was OOMKilled at 8Gi. The resolved limit must reach the peer container,
// with the per-member max honoring base kinds.
func TestAdapterMemoryLimitPeerContainer(t *testing.T) {
	peerLimit := func(run *criteriav1.CriteriaRun, members []events.LifecycleEvent) (limit, request string) {
		pod := jobbuilder.BuildPerScopePeerPod(run, jobbuilder.Defaults{DataPVC: "criteria-data"}, "scope-a", "ci", members, "10.0.0.10")
		require.NotNil(t, pod)
		return limitMemory(t, pod.Spec.Containers[0])
	}

	t.Run("copilot+shell pair rides the resolved limit", func(t *testing.T) {
		members := []events.LifecycleEvent{
			groupMember("intake", "shell", "scope-a", "ci"),
			groupMember("review", "copilot", "scope-a", "ci"),
		}
		limit, request := peerLimit(memRun("kb431-peer-default", ""), members)
		assert.Equal(t, "8Gi", limit, "unset keeps the 8Gi default")
		assert.Equal(t, "2Gi", request, "peer requests ride the max over member requests; unchanged by KB-431")

		limit, request = peerLimit(memRun("kb431-peer-12", "12Gi"), members)
		assert.Equal(t, "12Gi", limit, "a 12Gi override reaches the peer container (KB-421)")
		assert.Equal(t, "2Gi", request)
	})
}

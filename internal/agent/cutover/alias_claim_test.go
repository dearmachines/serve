package cutover_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptimenine/serve/internal/agent/cutover"
	"github.com/uptimenine/serve/internal/agent/health"
	"github.com/uptimenine/serve/internal/agent/reconciler"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
	fakeruntime "github.com/uptimenine/serve/internal/runtime/fake"
)

// staleSnapshotRuntime holds each alias ownership snapshot (the unfiltered
// container list) until a second one has been taken, or briefly when none
// comes. Two unserialized claims therefore both act on a snapshot in which
// the alias is still free.
type staleSnapshotRuntime struct {
	*fakeruntime.Runtime
	mu      sync.Mutex
	waiting int
	both    chan struct{}
}

func (r *staleSnapshotRuntime) ListContainers(ctx context.Context, filters runtime.ContainerFilters) ([]runtime.ContainerState, error) {
	states, err := r.Runtime.ListContainers(ctx, filters)
	if len(filters.Labels) != 0 {
		return states, err
	}
	r.mu.Lock()
	r.waiting++
	if r.waiting == 2 {
		close(r.both)
	}
	r.mu.Unlock()
	select {
	case <-r.both:
	case <-time.After(200 * time.Millisecond):
	}
	return states, err
}

type alwaysHealthy struct{}

func (alwaysHealthy) Check(context.Context, health.Target) (health.Status, error) {
	return health.Healthy, nil
}

func aliasedWorker(service string) planner.DesiredState {
	container := appContainer("worker", "abc123", 1, false)
	container.Name = service + "-worker-production-abc123-r1"
	container.Aliases = []string{"api"}
	container.Labels["serve.service"] = service
	return planner.DesiredState{
		Service:          service,
		Destination:      "production",
		Version:          "abc123",
		Network:          "serve",
		RetainContainers: 5,
		Containers:       []planner.Container{container},
	}
}

// Deploys of two services run under different service locks. They must still
// not both pass the ownership check and attach the same alias.
func TestConcurrentDeploysCannotBothClaimOneAlias(t *testing.T) {
	rt := &staleSnapshotRuntime{Runtime: fakeruntime.NewRuntime(), both: make(chan struct{})}
	errs := make(chan error, 2)
	for _, service := range []string{"billing", "orders"} {
		engine := cutover.New(cutover.Deps{Runtime: rt, Starter: reconciler.New(rt), Health: alwaysHealthy{}, Sleeper: noopSleeper{}})
		go func() { errs <- engine.Apply(context.Background(), aliasedWorker(service)) }()
	}

	var failures []error
	for range 2 {
		if err := <-errs; err != nil {
			failures = append(failures, err)
		}
	}

	if len(failures) != 1 || !strings.Contains(failures[0].Error(), `network alias "api" is already owned by`) {
		t.Fatalf("exactly one deploy must lose with an ownership error, got %v", failures)
	}
}

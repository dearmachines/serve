package reconciler_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptimenine/serve/internal/agent/reconciler"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
	"github.com/uptimenine/serve/internal/runtime/fake"
)

// staleSnapshotRuntime holds each alias ownership snapshot (the unfiltered
// container list) until a second one has been taken, or briefly when none
// comes. Two unserialized claims therefore both act on a snapshot in which
// the alias is still free.
type staleSnapshotRuntime struct {
	*fake.Runtime
	mu      sync.Mutex
	waiting int
	both    chan struct{}
}

func newStaleSnapshotRuntime() *staleSnapshotRuntime {
	return &staleSnapshotRuntime{Runtime: fake.NewRuntime(), both: make(chan struct{})}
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

func aliasedService(service string) planner.DesiredState {
	desired := desiredState("abc123")
	desired.Service = service
	container := &desired.Containers[0]
	container.Name = service + "-web-production-abc123-r1"
	container.Aliases = []string{"api"}
	container.Labels["serve.service"] = service
	return desired
}

// Two workloads recreated at the same moment must not both end up holding
// one alias: private DNS would then resolve it to unrelated services.
func TestConcurrentRecreationsCannotBothClaimOneAlias(t *testing.T) {
	rt := newStaleSnapshotRuntime()
	errs := make(chan error, 2)
	for _, service := range []string{"billing", "orders"} {
		go func() {
			_, err := reconciler.New(rt).Reconcile(context.Background(), aliasedService(service))
			errs <- err
		}()
	}

	var failures []error
	for range 2 {
		if err := <-errs; err != nil {
			failures = append(failures, err)
		}
	}

	if len(failures) != 1 || !strings.Contains(failures[0].Error(), `network alias "api" is already owned by`) {
		t.Fatalf("exactly one claim must lose with an ownership error, got %v", failures)
	}
	states, err := rt.Runtime.ListContainers(context.Background(), runtime.ContainerFilters{})
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, state := range states {
		if len(state.Aliases) > 0 {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("alias is held by %d containers, want 1: %+v", owners, states)
	}
}

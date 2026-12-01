package daemon

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fakeproxy "github.com/uptimenine/serve/internal/agent/proxy/fake"
	"github.com/uptimenine/serve/internal/runtime"
	"github.com/uptimenine/serve/internal/runtime/fake"
)

// firstSleepBlocks parks the first heal backoff until released, modelling a
// crash-looping service waiting out its backoff.
type firstSleepBlocks struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *firstSleepBlocks) Sleep(ctx context.Context, d time.Duration) error {
	first := false
	s.once.Do(func() { first = true })
	if !first {
		return nil
	}
	s.entered <- struct{}{}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return ctx.Err()
}

func dieRunning(t *testing.T, rt *fake.Runtime, service string) runtime.RuntimeEvent {
	t.Helper()
	states, err := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": service}})
	if err != nil || len(states) != 1 {
		t.Fatalf("find %s container: %v %#v", service, err, states)
	}
	rt.Die(states[0].ID, 1, false)
	return runtime.RuntimeEvent{Type: runtime.EventDie, ContainerID: states[0].ID, Name: states[0].Name, Labels: states[0].Labels, ExitCode: 1}
}

func TestCrashLoopBackoffDoesNotDelayHealingOfOtherServices(t *testing.T) {
	rt := fake.NewRuntime()
	sleeper := &firstSleepBlocks{entered: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(sleeper.release)
	d := New(Config{Runtime: rt, StateDir: t.TempDir(), ProxyManager: fakeproxy.NewManager(), HealthChecker: &reconcileGate{}, HealSleeper: sleeper, ErrorLog: io.Discard})
	looping := serialDesired("a-loop", "v1")
	looping.Containers[0].Restart.InitialBackoff = "1s"
	putSerial(t, d, looping)
	putSerial(t, d, serialDesired("b-ok", "v1"))
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); d.background.Wait() }()

	d.dispatchEvent(ctx, dieRunning(t, rt, "a-loop"))
	select {
	case <-sleeper.entered:
	case <-time.After(time.Second):
		t.Fatal("a-loop heal did not reach backoff")
	}
	dispatched := make(chan struct{})
	go func() { d.dispatchEvent(ctx, dieRunning(t, rt, "b-ok")); close(dispatched) }()
	select {
	case <-dispatched:
	case <-time.After(time.Second):
		t.Fatal("event dispatch blocked behind another service's backoff")
	}

	deadline := time.After(2 * time.Second)
	for {
		states, _ := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": "b-ok"}})
		if len(states) == 1 && states[0].Running {
			return
		}
		select {
		case <-deadline:
			t.Fatal("b-ok was not healed while a-loop waited out its backoff")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestStateKeysDoNotCollideForDottedIdentities(t *testing.T) {
	if stateKey("shop.api", "prod") == stateKey("shop", "api.prod") {
		t.Fatal("distinct (service, destination) identities share a lock and healing key")
	}
}

func TestReconcileContinuesPastCorruptDesiredState(t *testing.T) {
	rt := fake.NewRuntime()
	d := New(Config{Runtime: rt, StateDir: t.TempDir(), ProxyManager: fakeproxy.NewManager(), HealthChecker: &reconcileGate{}, ErrorLog: io.Discard})
	putSerial(t, d, serialDesired("good", "v1"))
	corrupt := d.store.Path("broken", "production", "desired")
	if err := os.MkdirAll(filepath.Dir(corrupt), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corrupt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	states, _ := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": "good"}})
	if err := rt.RemoveContainer(context.Background(), states[0].ID); err != nil {
		t.Fatal(err)
	}

	err := d.reconcileAll(context.Background())

	if err == nil {
		t.Fatal("corrupt desired state was not reported")
	}
	states, _ = rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": "good"}})
	if len(states) != 1 || !states[0].Running {
		t.Fatal("one corrupt desired-state file stopped reconcile for every service")
	}
}

// backingOff starts a daemon with services a-loop and b-ok and parks a-loop
// in its restart backoff. The returned function ends the backoff.
func backingOff(t *testing.T) (*Daemon, *fake.Runtime, context.Context, func()) {
	t.Helper()
	rt := fake.NewRuntime()
	sleeper := &firstSleepBlocks{entered: make(chan struct{}, 1), release: make(chan struct{})}
	d := New(Config{Runtime: rt, StateDir: t.TempDir(), ProxyManager: fakeproxy.NewManager(), HealthChecker: &reconcileGate{}, HealSleeper: sleeper, ErrorLog: io.Discard})
	looping := serialDesired("a-loop", "v1")
	looping.Containers[0].Restart.InitialBackoff = "1s"
	putSerial(t, d, looping)
	putSerial(t, d, serialDesired("b-ok", "v1"))
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	release := func() { once.Do(func() { close(sleeper.release) }) }
	t.Cleanup(func() { release(); cancel(); d.background.Wait() })

	d.dispatchEvent(ctx, dieRunning(t, rt, "a-loop"))
	select {
	case <-sleeper.entered:
	case <-time.After(time.Second):
		t.Fatal("a-loop heal did not reach backoff")
	}
	return d, rt, ctx, release
}

func running(rt *fake.Runtime, service string) int {
	states, _ := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": service}})
	count := 0
	for _, state := range states {
		if state.Running {
			count++
		}
	}
	return count
}

func within(t *testing.T, limit time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s blocked behind another service's restart backoff", what)
	}
}

// A backoff can last a minute or more. Remove and prune take the host-wide
// maintenance lock, and a waiting writer stalls every other service, so the
// backoff must not be waited out under any agent lock.
func TestCrashLoopBackoffDoesNotBlockMaintenanceOrOtherOperations(t *testing.T) {
	d, rt, _, _ := backingOff(t)

	within(t, 2*time.Second, "serve remove of another service", func() {
		w := httptest.NewRecorder()
		d.handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/remove", strings.NewReader(`{"force":true,"service":"b-ok"}`)))
		if w.Code != 200 {
			t.Errorf("remove b-ok: %d %s", w.Code, w.Body)
		}
	})
	within(t, 2*time.Second, "a deploy of another service", func() { putSerial(t, d, serialDesired("c-new", "v1")) })
	within(t, 2*time.Second, "reconcile", func() {
		if err := d.reconcileAll(context.Background()); err != nil {
			t.Errorf("reconcile: %v", err)
		}
	})

	if running(rt, "c-new") != 1 {
		t.Fatal("c-new was not deployed while a-loop waited out its backoff")
	}
}

// Releasing the service lock during the backoff must not let periodic
// reconcile restart the container early, which would defeat the backoff.
func TestReconcileDoesNotCutRestartBackoffShort(t *testing.T) {
	d, rt, _, release := backingOff(t)

	if err := d.reconcileAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if running(rt, "a-loop") != 0 {
		t.Fatal("reconcile restarted a crash-looping container before its backoff ended")
	}

	release()
	deadline := time.After(2 * time.Second)
	for running(rt, "a-loop") != 1 {
		select {
		case <-deadline:
			t.Fatal("a-loop was not restarted after its backoff")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestServiceRemovedDuringBackoffIsNotRestarted(t *testing.T) {
	d, rt, _, release := backingOff(t)
	w := httptest.NewRecorder()
	d.handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/remove", strings.NewReader(`{"force":true,"service":"a-loop"}`)))
	if w.Code != 200 {
		t.Fatalf("remove a-loop: %d %s", w.Code, w.Body)
	}

	release()
	// Wait for the heal worker to pass through the service lock again.
	lock := d.operationLock(stateKey("a-loop", "production"))
	for range 20 {
		time.Sleep(10 * time.Millisecond)
		lock.Lock()
		lock.Unlock()
	}

	states, _ := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.service": "a-loop"}})
	if len(states) != 0 {
		t.Fatalf("a removed service was restarted after its backoff: %+v", states)
	}
}

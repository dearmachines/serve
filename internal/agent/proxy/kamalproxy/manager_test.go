package kamalproxy_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/uptimenine/serve/internal/agent/proxy"
	"github.com/uptimenine/serve/internal/agent/proxy/kamalproxy"
	"github.com/uptimenine/serve/internal/runtime"
	fakeruntime "github.com/uptimenine/serve/internal/runtime/fake"
)

func webTarget() proxy.Target {
	return proxy.Target{
		Service:       "my-app",
		Destination:   "production",
		Role:          "web",
		ContainerName: "my-app-web-production-abc123-r1",
		Port:          3000,
		HealthPath:    "/up",
	}
}

func TestAddTargetBootsProxyContainerWhenMissing(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	spec, ok := rt.CreatedSpec("serve-proxy")
	if !ok {
		t.Fatalf("expected proxy container %q to be created, operations: %v", "serve-proxy", rt.Operations())
	}
	if spec.Labels["serve.managed"] != "true" || spec.Labels["serve.container_type"] != "proxy" {
		t.Fatalf("proxy container missing serve labels, got %v", spec.Labels)
	}
	if spec.Network != "serve" {
		t.Fatalf("proxy container network = %q, want %q", spec.Network, "serve")
	}
	assertPublishesPort(t, spec, 80)
	assertPublishesPort(t, spec, 443)

	states, err := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.container_type": "proxy"}})
	if err != nil {
		t.Fatalf("ListContainers: %v", err)
	}
	if len(states) != 1 || !states[0].Running {
		t.Fatalf("expected one running proxy container, got %+v", states)
	}
}

func TestProxyContainerUsesDockerRestartPolicy(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	spec, ok := rt.CreatedSpec("serve-proxy")
	if !ok {
		t.Fatal("expected proxy container spec")
	}
	if spec.Restart.Policy != "unless-stopped" {
		t.Fatalf("proxy restart policy = %q, want unless-stopped", spec.Restart.Policy)
	}
}

func TestAddTargetAdoptsExistingRunningProxy(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	startProxyContainer(t, rt)
	rt.ClearOperations()

	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	for _, op := range rt.Operations() {
		if strings.HasPrefix(op, "create_container:") {
			t.Fatalf("expected existing proxy to be adopted, but a container was created: %v", rt.Operations())
		}
	}
}

func TestAddTargetIssuesKamalProxyDeploy(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	exec := findExec(t, rt, "kamal-proxy deploy")
	want := "exec_container:serve-proxy:kamal-proxy deploy my-app/production/web --target=my-app-web-production-abc123-r1:3000 --health-check-path=/up --deploy-timeout=30s --drain-timeout=30s"
	if exec != want {
		t.Fatalf("deploy exec\n got: %s\nwant: %s", exec, want)
	}
}

func TestRemoveTargetForUnknownServiceIsANoop(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.RemoveTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("RemoveTarget unknown service: %v", err)
	}
	if operations := rt.Operations(); len(operations) != 0 {
		t.Fatalf("unknown removal touched proxy runtime: %v", operations)
	}
}

func TestUnchangedTargetSetSkipsProxyCalls(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	target := webTarget()
	if err := manager.AddTarget(context.Background(), target); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}
	if err := manager.AddTarget(context.Background(), target); err != nil {
		t.Fatalf("AddTarget (repeat): %v", err)
	}
	if got := countExecs(rt, "kamal-proxy deploy"); got != 1 {
		t.Fatalf("expected 1 deploy exec for unchanged target, got %d: %v", got, rt.Operations())
	}

	for range 2 {
		if err := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
			t.Fatalf("SetTargets empty: %v", err)
		}
	}
	if got := countExecs(rt, "kamal-proxy remove"); got != 1 {
		t.Fatalf("expected 1 remove exec for unchanged target, got %d: %v", got, rt.Operations())
	}
}

func TestUnchangedTargetSetRestartsDeadProxyAndRestoresRoute(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	target := webTarget()
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets initial: %v", err)
	}
	states, err := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.container_type": "proxy"}})
	if err != nil || len(states) != 1 {
		t.Fatalf("find proxy container: %v %+v", err, states)
	}
	rt.Die(states[0].ID, 1, false)
	rt.ClearOperations()

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets after proxy death: %v", err)
	}

	states, err = rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.container_type": "proxy"}})
	if err != nil || len(states) != 1 || !states[0].Running {
		t.Fatalf("proxy was not restarted: %v %+v", err, states)
	}
	if got := countExecs(rt, "kamal-proxy deploy"); got != 1 {
		t.Fatalf("route was not restored after proxy restart, operations: %v", rt.Operations())
	}
}

func TestChangedTargetIssuesNewDeploy(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	target := webTarget()
	if err := manager.AddTarget(context.Background(), target); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}
	target.ContainerName = "my-app-web-production-def456-r1"
	if err := manager.AddTarget(context.Background(), target); err != nil {
		t.Fatalf("AddTarget (new version): %v", err)
	}

	if got := countExecs(rt, "kamal-proxy deploy"); got != 2 {
		t.Fatalf("expected 2 deploy execs after target change, got %d: %v", got, rt.Operations())
	}
}

func TestAddSecondReplicaDeploysFullTargetSet(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	replica1 := webTarget()
	replica2 := webTarget()
	replica2.ContainerName = "my-app-web-production-abc123-r2"

	if err := manager.AddTarget(context.Background(), replica1); err != nil {
		t.Fatalf("AddTarget r1: %v", err)
	}
	if err := manager.AddTarget(context.Background(), replica2); err != nil {
		t.Fatalf("AddTarget r2: %v", err)
	}

	last := lastExec(t, rt, "kamal-proxy deploy")
	for _, address := range []string{"my-app-web-production-abc123-r1:3000", "my-app-web-production-abc123-r2:3000"} {
		if !strings.Contains(last, "--target="+address) {
			t.Fatalf("expected last deploy to include %s, got: %s", address, last)
		}
	}
}

func TestRemoveOneReplicaRedeploysRemaining(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	replica1 := webTarget()
	replica2 := webTarget()
	replica2.ContainerName = "my-app-web-production-abc123-r2"

	if err := manager.AddTarget(context.Background(), replica1); err != nil {
		t.Fatalf("AddTarget r1: %v", err)
	}
	if err := manager.AddTarget(context.Background(), replica2); err != nil {
		t.Fatalf("AddTarget r2: %v", err)
	}
	if err := manager.RemoveTarget(context.Background(), replica1); err != nil {
		t.Fatalf("RemoveTarget r1: %v", err)
	}

	if got := countExecs(rt, "kamal-proxy remove"); got != 0 {
		t.Fatalf("removing one of two replicas must not remove the service, operations: %v", rt.Operations())
	}
	last := lastExec(t, rt, "kamal-proxy deploy")
	if strings.Contains(last, "my-app-web-production-abc123-r1:3000") {
		t.Fatalf("removed replica still routed: %s", last)
	}
	if !strings.Contains(last, "--target=my-app-web-production-abc123-r2:3000") {
		t.Fatalf("remaining replica not routed: %s", last)
	}
}

func TestSetTargetsReplacesTargetSetAtomically(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	old := webTarget()
	if err := manager.AddTarget(context.Background(), old); err != nil {
		t.Fatalf("AddTarget old: %v", err)
	}

	new1 := webTarget()
	new1.ContainerName = "my-app-web-production-def456-r1"
	new2 := webTarget()
	new2.ContainerName = "my-app-web-production-def456-r2"

	before := countExecs(rt, "kamal-proxy deploy")
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{new1, new2}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets: %v", err)
	}
	if got := countExecs(rt, "kamal-proxy deploy"); got != before+1 {
		t.Fatalf("expected exactly one deploy exec for the cutover, got %d new", got-before)
	}

	last := lastExec(t, rt, "kamal-proxy deploy")
	if strings.Contains(last, "abc123") {
		t.Fatalf("old target still routed after cutover: %s", last)
	}
	for _, address := range []string{"my-app-web-production-def456-r1:3000", "my-app-web-production-def456-r2:3000"} {
		if !strings.Contains(last, "--target="+address) {
			t.Fatalf("cutover missing target %s: %s", address, last)
		}
	}

	// Unchanged set is a no-op.
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{new2, new1}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets (repeat): %v", err)
	}
	if got := countExecs(rt, "kamal-proxy deploy"); got != before+1 {
		t.Fatalf("unchanged target set must not redeploy, operations: %v", rt.Operations())
	}
}

func TestSetTargetsPassesHostnamesTLSAndTimeouts(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	opts := proxy.RouteOptions{
		Hosts:         []string{"app.example.com", "www.example.com"},
		TLS:           true,
		DeployTimeout: 45 * time.Second,
		DrainTimeout:  60 * time.Second,
	}
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, opts); err != nil {
		t.Fatalf("SetTargets: %v", err)
	}

	last := lastExec(t, rt, "kamal-proxy deploy")
	for _, fragment := range []string{
		"--host=app.example.com",
		"--host=www.example.com",
		"--tls",
		"--deploy-timeout=45s",
		"--drain-timeout=60s",
	} {
		if !strings.Contains(last, fragment) {
			t.Fatalf("deploy exec missing %q: %s", fragment, last)
		}
	}
	if strings.Contains(last, "--deploy-timeout=30s") {
		t.Fatalf("route timeout must override the default: %s", last)
	}
}

func TestSetTargetsRedeploysWhenOnlyRouteOptionsChange(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	targets := []proxy.Target{webTarget()}

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", targets, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets initial: %v", err)
	}
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", targets, proxy.RouteOptions{
		Hosts: []string{"app.example.com"}, TLS: true,
	}); err != nil {
		t.Fatalf("SetTargets changed route: %v", err)
	}

	if got := countExecs(rt, "kamal-proxy deploy"); got != 2 {
		t.Fatalf("route option change must redeploy, got %d execs: %v", got, rt.Operations())
	}
	last := lastExec(t, rt, "kamal-proxy deploy")
	if !strings.Contains(last, "--host=app.example.com") || !strings.Contains(last, "--tls") {
		t.Fatalf("changed route options were not applied: %s", last)
	}
}

func TestSetTargetsRedeploysWhenOnlyHealthPathChanges(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	target := webTarget()

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets initial: %v", err)
	}
	target.HealthPath = "/ready"
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets changed health path: %v", err)
	}

	if got := countExecs(rt, "kamal-proxy deploy"); got != 2 {
		t.Fatalf("health path change must redeploy, got %d execs: %v", got, rt.Operations())
	}
	if last := lastExec(t, rt, "kamal-proxy deploy"); !strings.Contains(last, "--health-check-path=/ready") {
		t.Fatalf("changed health path was not applied: %s", last)
	}
}

func TestHealingRedeployKeepsRouteOptions(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	replica1 := webTarget()
	replica2 := webTarget()
	replica2.ContainerName = "my-app-web-production-abc123-r2"
	opts := proxy.RouteOptions{Hosts: []string{"app.example.com"}, TLS: true}
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{replica1, replica2}, opts); err != nil {
		t.Fatalf("SetTargets: %v", err)
	}

	// The healing path removes a single dead replica without knowing the
	// route options; the redeploy must keep them.
	if err := manager.RemoveTarget(context.Background(), replica1); err != nil {
		t.Fatalf("RemoveTarget: %v", err)
	}

	last := lastExec(t, rt, "kamal-proxy deploy")
	if !strings.Contains(last, "--host=app.example.com") || !strings.Contains(last, "--tls") {
		t.Fatalf("healing redeploy dropped route options: %s", last)
	}
	if strings.Contains(last, "my-app-web-production-abc123-r1:3000") {
		t.Fatalf("removed replica still routed: %s", last)
	}
}

func TestEmptyTargetsAreIdempotentWhenActualProxyServiceIsAbsent(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	startProxyContainer(t, rt)
	output := "Error: service not found\n"
	rt.QueueExecResult("serve-proxy", output, &runtime.ExecExitError{Code: 1, Output: output})
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	for i := 0; i < 2; i++ {
		if err := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
			t.Fatalf("ensure absent: %v", err)
		}
	}
	if countExecs(rt, "kamal-proxy remove") != 1 {
		t.Fatalf("confirmed removal not cached: %v", rt.Operations())
	}
}

func TestEmptyTargetsAfterAgentRestartRemoveExistingProxyRoute(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatal(err)
	}
	rt.ClearOperations()
	fresh := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	if err := fresh.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}
	if countExecs(rt, "kamal-proxy remove") != 1 {
		t.Fatalf("fresh manager trusted its empty cache over the live proxy: %v", rt.Operations())
	}
}

func TestEmptyTargetsPreserveGenuineProxyFailures(t *testing.T) {
	for _, err := range []error{
		errors.New("Docker transport disconnected"),
		&runtime.ExecExitError{Code: 1, Output: "Error: permission denied"},
		&runtime.ExecExitError{Code: 2, Output: "Error: service not found"},
	} {
		t.Run(err.Error(), func(t *testing.T) {
			rt := fakeruntime.NewRuntime()
			// Output alone must not override a Docker transport error.
			rt.SetExecResult("serve-proxy", "Error: service not found\n", err)
			manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
			for i := 0; i < 2; i++ {
				if got := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); !errors.Is(got, err) {
					t.Fatalf("proxy failure swallowed: %v", got)
				}
			}
			if countExecs(rt, "kamal-proxy remove") != 2 {
				t.Fatal("failed removal cached as successful")
			}
		})
	}
}

func TestSetTargetsEmptyRemovesService(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatalf("SetTargets empty: %v", err)
	}
	if got := countExecs(rt, "kamal-proxy remove"); got != 1 {
		t.Fatalf("expected empty target set to remove the service, operations: %v", rt.Operations())
	}
}

func TestHealingLastTargetKeepsRouteSoHostCannotFallThrough(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	target := webTarget()
	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{target}, proxy.RouteOptions{Hosts: []string{"a.test"}}); err != nil {
		t.Fatal(err)
	}
	rt.ClearOperations()

	if err := manager.RemoveTarget(context.Background(), target); err != nil {
		t.Fatalf("RemoveTarget: %v", err)
	}

	if got := countExecs(rt, "kamal-proxy remove"); got != 0 {
		t.Fatalf("healing deleted the last route; its host would fall through to another service's catch-all: %v", rt.Operations())
	}
}

func TestRouteNameIsScopedByDestination(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	production := webTarget()
	staging := webTarget()
	staging.Destination = "staging"
	staging.ContainerName = "my-app-web-staging-abc123-r1"

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{production}, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetTargets(context.Background(), "my-app", "staging", "web", []proxy.Target{staging}, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}
	rt.ClearOperations()
	if err := manager.SetTargets(context.Background(), "my-app", "staging", "web", nil, proxy.RouteOptions{}); err != nil {
		t.Fatal(err)
	}

	removals := []string{}
	for _, op := range rt.Operations() {
		if strings.Contains(op, "kamal-proxy remove") {
			removals = append(removals, op)
		}
	}
	want := "exec_container:serve-proxy:kamal-proxy remove my-app/staging/web"
	if len(removals) != 1 || removals[0] != want {
		t.Fatalf("removing staging touched routes %v, want only %q", removals, want)
	}
}

func TestDeployMigratesConflictingLegacyRoute(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	startProxyContainer(t, rt)
	conflict := "Error: host settings conflict with another service\n"
	rt.QueueExecResult("serve-proxy", conflict, &runtime.ExecExitError{Code: 1, Output: conflict})
	manager := kamalproxy.New(&listingRuntime{Runtime: rt, routes: [][3]string{legacyRoute("a.test")}}, kamalproxy.Options{Network: "serve"})
	rt.ClearOperations()

	if err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}}); err != nil {
		t.Fatalf("SetTargets: %v", err)
	}

	var verbs []string
	for _, op := range rt.Operations() {
		if fields := strings.Fields(strings.TrimPrefix(op, "exec_container:serve-proxy:")); len(fields) >= 3 && fields[0] == "kamal-proxy" {
			verbs = append(verbs, fields[1]+" "+fields[2])
		}
	}
	want := []string{"deploy my-app/production/web", "remove my-app-web", "deploy my-app/production/web"}
	if strings.Join(verbs, ", ") != strings.Join(want, ", ") {
		t.Fatalf("proxy calls = %v, want %v", verbs, want)
	}
}

func TestDeployConflictWithoutLegacyRouteIsReported(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	startProxyContainer(t, rt)
	conflict := "Error: host settings conflict with another service\n"
	notFound := "Error: service not found\n"
	rt.QueueExecResult("serve-proxy", conflict, &runtime.ExecExitError{Code: 1, Output: conflict})
	rt.QueueExecResult("serve-proxy", notFound, &runtime.ExecExitError{Code: 1, Output: notFound})
	rt.QueueExecResult("serve-proxy", conflict, &runtime.ExecExitError{Code: 1, Output: conflict})
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{Hosts: []string{"a.test"}})

	if err == nil || !strings.Contains(err.Error(), "host settings conflict") {
		t.Fatalf("a genuine host conflict with another service must fail, got %v", err)
	}
}

func startProxyContainer(t *testing.T, rt *fakeruntime.Runtime) {
	t.Helper()
	id, err := rt.CreateContainer(context.Background(), runtime.ContainerSpec{
		Name:  "serve-proxy",
		Image: kamalproxy.DefaultImage,
		Labels: map[string]string{
			"serve.managed":        "true",
			"serve.container_type": "proxy",
		},
	})
	if err != nil {
		t.Fatalf("create proxy container: %v", err)
	}
	if err := rt.StartContainer(context.Background(), id); err != nil {
		t.Fatalf("start proxy container: %v", err)
	}
}

func assertPublishesPort(t *testing.T, spec runtime.ContainerSpec, port int) {
	t.Helper()
	for _, p := range spec.Ports {
		if p.ContainerPort == port && p.HostPort == port {
			return
		}
	}
	t.Fatalf("proxy container does not publish port %d, ports: %+v", port, spec.Ports)
}

func findExec(t *testing.T, rt *fakeruntime.Runtime, prefix string) string {
	t.Helper()
	for _, op := range rt.Operations() {
		if strings.HasPrefix(op, "exec_container:serve-proxy:"+prefix) {
			return op
		}
	}
	t.Fatalf("no exec matching %q, operations: %v", prefix, rt.Operations())
	return ""
}

func lastExec(t *testing.T, rt *fakeruntime.Runtime, prefix string) string {
	t.Helper()
	last := ""
	for _, op := range rt.Operations() {
		if strings.HasPrefix(op, "exec_container:serve-proxy:"+prefix) {
			last = op
		}
	}
	if last == "" {
		t.Fatalf("no exec matching %q, operations: %v", prefix, rt.Operations())
	}
	return last
}

func countExecs(rt *fakeruntime.Runtime, prefix string) int {
	count := 0
	for _, op := range rt.Operations() {
		if strings.HasPrefix(op, "exec_container:serve-proxy:"+prefix) {
			count++
		}
	}
	return count
}

func TestDefaultProxyImageIsPinnedByDigest(t *testing.T) {
	if !strings.Contains(kamalproxy.DefaultImage, "@sha256:") {
		t.Fatalf("DefaultImage %q is tag-addressed; a moved tag would change the root-adjacent proxy", kamalproxy.DefaultImage)
	}
}

func TestProxyPullFailureIsToleratedWhenImageIsLocal(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	rt.SetPullError(errors.New("registry unreachable"))
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("proxy could not start from the local image while the registry was down: %v", err)
	}
}

func TestSubSecondTimeoutsRoundUpInsteadOfDisablingThem(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	err := manager.SetTargets(context.Background(), "my-app", "production", "web", []proxy.Target{webTarget()}, proxy.RouteOptions{DeployTimeout: 500 * time.Millisecond, DrainTimeout: 1500 * time.Millisecond})

	if err != nil {
		t.Fatal(err)
	}
	exec := findExec(t, rt, "kamal-proxy deploy")
	if !strings.Contains(exec, "--deploy-timeout=1s") || !strings.Contains(exec, "--drain-timeout=2s") {
		t.Fatalf("timeouts not rounded up: %s", exec)
	}
}

const outdatedProxyImage = "basecamp/kamal-proxy:v0.8.4@sha256:b46ad3ec565dea7f2a36ebc7837a6cbc0996fa1735db5429f9d2301d292c60fb"

func startOutdatedProxy(t *testing.T, rt *fakeruntime.Runtime) runtime.ContainerID {
	t.Helper()
	id, err := rt.CreateContainer(context.Background(), runtime.ContainerSpec{
		Name:   "serve-proxy",
		Image:  outdatedProxyImage,
		Labels: map[string]string{"serve.managed": "true", "serve.container_type": "proxy"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.StartContainer(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func proxyContainers(t *testing.T, rt *fakeruntime.Runtime) []runtime.ContainerState {
	t.Helper()
	states, err := rt.ListContainers(context.Background(), runtime.ContainerFilters{Labels: map[string]string{"serve.container_type": "proxy"}})
	if err != nil {
		t.Fatal(err)
	}
	return states
}

const stateMigrationName = "serve-proxy-state-migration"

// Only the pinned kamal-proxy is supported. A proxy left running by an
// earlier Serve release is replaced, not adopted; the new one restores its
// routes from the data volume.
func TestRunningProxyOfAnotherVersionIsReplacedByThePinnedOne(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	outdated := startOutdatedProxy(t, rt)
	rt.SetStartExit(stateMigrationName, 0)
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	proxies := proxyContainers(t, rt)
	if len(proxies) != 1 || proxies[0].ID == outdated || proxies[0].Image != kamalproxy.DefaultImage || !proxies[0].Running {
		t.Fatalf("proxy containers after upgrade = %+v, want one running %s", proxies, kamalproxy.DefaultImage)
	}
	spec, _ := rt.CreatedSpec("serve-proxy")
	if len(spec.Volumes) != 1 || !strings.HasPrefix(spec.Volumes[0], "serve-proxy-data:") {
		t.Fatalf("replacement proxy volumes = %v, want the existing data volume", spec.Volumes)
	}
}

// The saved routes are migrated on the data volume after the old proxy has
// stopped writing them and before the pinned proxy reads them.
func TestSavedRoutesAreMigratedBetweenStoppingOldProxyAndStartingPinnedOne(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	outdated := startOutdatedProxy(t, rt)
	rt.SetStartExit(stateMigrationName, 0)
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})
	rt.ClearOperations()

	if err := manager.AddTarget(context.Background(), webTarget()); err != nil {
		t.Fatalf("AddTarget: %v", err)
	}

	migration, ok := rt.CreatedSpec(stateMigrationName)
	if !ok {
		t.Fatalf("no state migration ran; operations: %v", rt.Operations())
	}
	proxySpec, _ := rt.CreatedSpec("serve-proxy")
	if migration.Image != kamalproxy.DefaultImage || !reflect.DeepEqual(migration.Volumes, proxySpec.Volumes) || !reflect.DeepEqual(migration.Command, kamalproxy.StateMigrationCommand()) {
		t.Fatalf("state migration spec = %+v, want the pinned image running the migration on the proxy's data volume", migration)
	}
	if len(migration.Ports) != 0 || migration.Restart.Policy != "" {
		t.Fatalf("state migration must be a one-off without published ports: %+v", migration)
	}
	operations := rt.Operations()
	stopped := operationIndex(operations, "stop_container:"+string(outdated))
	migrated := operationIndex(operations, "create_container:"+stateMigrationName)
	started := operationIndex(operations, "create_container:serve-proxy")
	if stopped < 0 || migrated < stopped || started < migrated {
		t.Fatalf("want stop old proxy, migrate, create pinned proxy in that order; operations: %v", operations)
	}
	states, _ := rt.ListContainers(context.Background(), runtime.ContainerFilters{})
	for _, state := range states {
		if state.Name == stateMigrationName {
			t.Fatal("the one-off migration container was left behind")
		}
	}
}

// If the saved routes cannot be migrated, starting the pinned proxy would
// serve TLS routes over plaintext HTTP. The old proxy must come back instead.
func TestOutdatedProxyIsRestartedWhenSavedRoutesCannotBeMigrated(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	outdated := startOutdatedProxy(t, rt)
	rt.SetStartExit(stateMigrationName, 1)
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	err := manager.AddTarget(context.Background(), webTarget())

	if err == nil || !strings.Contains(err.Error(), "migrate saved proxy routes") {
		t.Fatalf("AddTarget error = %v, want the failed migration reported", err)
	}
	proxies := proxyContainers(t, rt)
	if len(proxies) != 1 || proxies[0].ID != outdated || !proxies[0].Running {
		t.Fatalf("proxy containers after failed migration = %+v, want the old proxy running again", proxies)
	}
}

// Removing the old proxy takes every route offline. If the pinned image
// cannot be pulled there is nothing to start in its place, so the old proxy
// must keep serving and the failure must be reported.
func TestOutdatedProxyKeepsServingWhenPinnedImageCannotBePulled(t *testing.T) {
	rt := fakeruntime.NewRuntime()
	outdated := startOutdatedProxy(t, rt)
	rt.SetPullError(errors.New("registry unreachable"))
	manager := kamalproxy.New(rt, kamalproxy.Options{Network: "serve"})

	err := manager.AddTarget(context.Background(), webTarget())

	if err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("AddTarget error = %v, want the pull failure reported", err)
	}
	proxies := proxyContainers(t, rt)
	if len(proxies) != 1 || proxies[0].ID != outdated || !proxies[0].Running {
		t.Fatalf("outdated proxy was taken down without a replacement: %+v", proxies)
	}
	if countExecs(rt, "kamal-proxy") != 0 {
		t.Fatalf("unsupported proxy was driven: %v", rt.Operations())
	}
}

func operationIndex(operations []string, want string) int {
	for index, operation := range operations {
		if operation == want {
			return index
		}
	}
	return -1
}

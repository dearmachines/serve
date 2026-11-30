package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

type ContainerID string

// ExecExitError reports a completed container command with a nonzero exit code,
// distinct from Docker transport, attach, or inspection failures.
type ExecExitError struct {
	Command []string
	Code    int
	Output  string
}

func (e *ExecExitError) ExitStatus() int { return e.Code }
func (e *ExecExitError) Error() string {
	return fmt.Sprintf("exec %q exited with code %d: %s", strings.Join(e.Command, " "), e.Code, strings.TrimSpace(e.Output))
}

type Runtime interface {
	PullImage(ctx context.Context, image string) error
	CreateContainer(ctx context.Context, spec ContainerSpec) (ContainerID, error)
	StartContainer(ctx context.Context, id ContainerID) error
	StopContainer(ctx context.Context, id ContainerID, timeout time.Duration) error
	// SetRestartPolicy changes the restart policy of an existing container.
	SetRestartPolicy(ctx context.Context, id ContainerID, policy RestartPolicy) error
	RemoveContainer(ctx context.Context, id ContainerID) error
	// RemoveImage removes the image a removed container ran, without forcing.
	// An image that any container still uses, that is already absent, or whose
	// reference now names a different image is left alone without an error.
	RemoveImage(ctx context.Context, image Image) error
	InspectContainer(ctx context.Context, id ContainerID) (ContainerState, error)
	ListContainers(ctx context.Context, filters ContainerFilters) ([]ContainerState, error)
	Logs(ctx context.Context, id ContainerID, opts LogOptions) (io.ReadCloser, error)
	Events(ctx context.Context) (<-chan RuntimeEvent, error)
	CreateNetwork(ctx context.Context, spec NetworkSpec) error
	ReplaceNetworkAliases(ctx context.Context, id ContainerID, network string, aliases []string) error
	ExecContainer(ctx context.Context, id ContainerID, cmd []string) (string, error)
}

type ContainerSpec struct {
	Name      string
	Image     string
	Command   []string
	Labels    map[string]string
	Env       map[string]string
	EnvFiles  []string
	Restart   RestartPolicy
	Ports     []Port
	Network   string
	Aliases   []string
	Volumes   []string
	Resources Resources
}

// Resources are per-container limits; zero fields fall back to runtime
// defaults (unlimited memory and CPU, a default PID limit).
type Resources struct {
	MemoryBytes int64
	NanoCPUs    int64
	PidsLimit   int64
}

type RestartPolicy struct {
	Policy      string
	MaxAttempts int
}

type Port struct {
	Name          string
	ContainerPort int
	HostPort      int
	HostIP        string // empty defaults to 127.0.0.1; the proxy publishes on 0.0.0.0
}

// Image identifies the image a container was created from: the reference in
// its configuration and, when known, the image ID that reference resolved to
// at creation.
type Image struct {
	Ref string
	ID  string
}

type ContainerState struct {
	ID        ContainerID
	Name      string
	Image     string
	ImageID   string
	Command   []string
	Labels    map[string]string
	EnvFiles  []string
	Restart   RestartPolicy
	Running   bool
	ExitCode  int
	OOMKilled bool
	Health    HealthStatus
	CreatedAt time.Time
	IPAddress string
	Network   string
	Aliases   []string
}

type HealthStatus string

const (
	HealthUnknown   HealthStatus = "unknown"
	HealthStarting  HealthStatus = "starting"
	HealthHealthy   HealthStatus = "healthy"
	HealthUnhealthy HealthStatus = "unhealthy"
)

type ContainerFilters struct {
	Labels map[string]string
}

type LogOptions struct{}

type RuntimeEventType string

const (
	EventDie     RuntimeEventType = "die"
	EventStop    RuntimeEventType = "stop"
	EventOOM     RuntimeEventType = "oom"
	EventStart   RuntimeEventType = "start"
	EventDestroy RuntimeEventType = "destroy"
)

type RuntimeEvent struct {
	Type        RuntimeEventType
	ContainerID ContainerID
	Name        string
	Labels      map[string]string
	ExitCode    int
	OOMKilled   bool
}

type NetworkSpec struct {
	Name string
}

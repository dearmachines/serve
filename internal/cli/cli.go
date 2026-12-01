package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/uptimenine/serve/internal/agent/daemon"
	agentstate "github.com/uptimenine/serve/internal/agent/state"
	"github.com/uptimenine/serve/internal/config"
	"github.com/uptimenine/serve/internal/planner"
	"github.com/uptimenine/serve/internal/runtime"
)

type Command struct {
	version        string
	agentRuntime   runtime.Runtime
	runner         Runner
	sshRunner      SSHRunner
	socketPath     string
	socketExplicit bool
	isTerminal     func(io.Writer) bool
}

type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// SSHRunner executes one command on a remote host, feeding it stdin and
// streaming its stdout.
type SSHRunner interface {
	Run(ctx context.Context, host string, command string, stdin io.Reader, stdout io.Writer) error
}

type Option func(*Command)

func New(version string, opts ...Option) *Command {
	cmd := &Command{
		version:    version,
		socketPath: daemon.DefaultSocketPath,
		runner:     execRunner{},
		sshRunner:  execSSHRunner{},
		isTerminal: isTerminal,
	}
	for _, opt := range opts {
		opt(cmd)
	}
	return cmd
}

// WithRuntime supplies the runtime for agent run only. Client commands never
// access this runtime; their only host interface is the agent socket.
func WithRuntime(rt runtime.Runtime) Option {
	return func(c *Command) { c.agentRuntime = rt }
}

func WithRunner(runner Runner) Option {
	return func(c *Command) {
		c.runner = runner
	}
}

func WithSSHRunner(runner SSHRunner) Option {
	return func(c *Command) {
		c.sshRunner = runner
	}
}

func (c *Command) Run(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	// Error text can carry workload bytes (exec exit output, remote stderr
	// over SSH), so it is sanitized on a terminal like workload output.
	stderr = workloadOutput(stderr, false, c.isTerminal)
	if len(args) == 0 {
		printHelp(stderr)
		return 1
	}

	// Socket selection is invocation-local, including when a Command is reused.
	invocation := *c
	c = &invocation
	var err error
	switch args[0] {
	case "status", "deploy", "logs", "events", "doctor", "remove", "rollback", "prune", "exec":
		var rest []string
		c.socketPath, rest, err = parseSocketFlag("serve "+args[0], args[1:])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		c.socketExplicit = len(rest) != len(args)-1
		args = append([]string{args[0]}, rest...)
	}
	switch args[0] {
	case "help", "--help", "-h":
		printHelp(stdout)
		return 0
	case "version":
		fmt.Fprintln(stdout, c.version)
		return 0
	case "init":
		err = c.runInit(args[1:], stdout)
	case "status":
		err = c.runStatus(ctx, args[1:], stdout)
	case "agent":
		err = c.runAgent(ctx, args[1:], stdout)
	case "deploy":
		err = c.runDeploy(ctx, args[1:], stdout)
	case "logs":
		err = c.runLogs(ctx, args[1:], stdout)
	case "events":
		err = c.runEvents(ctx, args[1:], stdout)
	case "doctor":
		err = c.runDoctor(ctx, args[1:], stdout)
	case "remove":
		err = c.runRemove(ctx, args[1:], stdout)
	case "rollback":
		err = c.runRollback(ctx, args[1:], stdout)
	case "secrets":
		err = c.runSecrets(ctx, args[1:], stdout)
	case "prune":
		err = c.runPrune(ctx, args[1:], stdout)
	case "exec":
		err = c.runExec(ctx, args[1:], stdout)
	case "setup":
		fmt.Fprintf(stderr, "serve %s is not implemented yet\n", args[0])
		return 1
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n\n", args[0])
		printHelp(stderr)
		return 1
	}

	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func (c *Command) runInit(args []string, stdout io.Writer) error {
	path := "serve.yml"
	force := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--path":
			if i+1 >= len(args) {
				return fmt.Errorf("serve init: --path requires a value")
			}
			path = args[i+1]
			i++
		case "--force":
			force = true
		default:
			return fmt.Errorf("serve init: unknown argument %s", args[i])
		}
	}

	if _, err := os.Stat(path); err == nil && !force {
		return fmt.Errorf("serve init: %s already exists; use --force to overwrite", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("serve init: inspect %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(starterConfig), 0o644); err != nil {
		return fmt.Errorf("serve init: write %s: %w", path, err)
	}
	fmt.Fprintf(stdout, "Created %s\n", path)
	return nil
}

func (c *Command) runStatus(ctx context.Context, args []string, stdout io.Writer) error {
	configPath := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if i+1 >= len(args) {
				return fmt.Errorf("serve status: --config requires a value")
			}
			i++
			configPath = args[i]
		default:
			return fmt.Errorf("serve status: unknown argument %s", args[i])
		}
	}
	if configPath != "" {
		if c.socketExplicit {
			return fmt.Errorf("serve status: --socket cannot be combined with --config")
		}
		return c.remoteStatus(ctx, configPath, stdout)
	}

	return runAgentStatus(ctx, []string{"--socket", c.socketPath}, stdout)
}

// remoteStatus asks each configured host's agent for its status over SSH.
func (c *Command) remoteStatus(ctx context.Context, configPath string, stdout io.Writer) error {
	configs, err := config.LoadServices(configPath)
	if err != nil {
		return fmt.Errorf("serve status: %w", err)
	}
	seen := map[string]struct{}{}
	var hosts []string
	for _, cfg := range configs {
		for _, host := range configHosts(cfg) {
			if _, ok := seen[host]; ok {
				continue
			}
			seen[host] = struct{}{}
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 {
		return fmt.Errorf("serve status: no hosts configured")
	}
	command := fmt.Sprintf("sudo serve agent status --json --socket %s", daemon.DefaultSocketPath)
	for _, host := range hosts {
		fmt.Fprintf(stdout, "== %s\n", host)
		if err := c.sshRunner.Run(ctx, host, command, nil, stdout); err != nil {
			return fmt.Errorf("serve status: %s: %w", host, err)
		}
	}
	return nil
}

func (c *Command) runLogs(ctx context.Context, args []string, stdout io.Writer) error {
	raw, args := takeRawFlag(args)
	stdout = workloadOutput(stdout, raw, c.isTerminal)
	host, rest, err := parseHostFlag("serve logs", args)
	if err != nil {
		return err
	}
	if host != "" {
		if c.socketExplicit {
			return fmt.Errorf("serve logs: --socket cannot be combined with --host")
		}
		container := ""
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--container":
				if i+1 >= len(rest) {
					return fmt.Errorf("serve logs: --container requires a value")
				}
				i++
				container = rest[i]
			default:
				return fmt.Errorf("serve logs: unknown argument %s with --host", rest[i])
			}
		}
		if container == "" {
			return fmt.Errorf("serve logs: --container is required with --host")
		}
		command := fmt.Sprintf("sudo serve agent logs --container %s --socket %s", shellQuote(container), daemon.DefaultSocketPath)
		if err := c.sshRunner.Run(ctx, host, command, nil, stdout); err != nil {
			return fmt.Errorf("serve logs: %s: %w", host, err)
		}
		return nil
	}

	options, err := parseContainerSelection("serve logs", rest)
	if err != nil {
		return err
	}
	query := url.Values{"container": {options.container}}
	for key, value := range options.filters {
		query.Set(strings.TrimPrefix(key, "serve."), value)
	}
	return c.socketOutput(ctx, http.MethodGet, "/v1/logs?"+query.Encode(), nil, stdout)
}

func (c *Command) runEvents(ctx context.Context, args []string, stdout io.Writer) error {
	host, rest, err := parseHostFlag("serve events", args)
	if err != nil {
		return err
	}
	once := false
	for _, arg := range rest {
		if arg != "--once" {
			return fmt.Errorf("serve events: unknown argument %s", arg)
		}
		once = true
	}
	if host != "" {
		if c.socketExplicit {
			return fmt.Errorf("serve events: --socket cannot be combined with --host")
		}
		command := "sudo serve agent events"
		if once {
			command += " --once"
		}
		command += " --socket " + daemon.DefaultSocketPath
		if err := c.sshRunner.Run(ctx, host, command, nil, stdout); err != nil {
			return fmt.Errorf("serve events: %s: %w", host, err)
		}
		return nil
	}
	response, err := agentSocketRequest(ctx, c.socketPath, http.MethodGet, "/v1/events")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	for {
		var event struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			ExitCode  int    `json:"exit_code"`
			OOMKilled bool   `json:"oom_killed"`
		}
		if err := decoder.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		fmt.Fprintf(stdout, "%s container=%s exit_code=%d oom=%t\n", event.Type, event.Name, event.ExitCode, event.OOMKilled)
		if once {
			return nil
		}
	}
}

// runExec always asks the host agent to execute the command.
func (c *Command) runExec(ctx context.Context, args []string, stdout io.Writer) error {
	raw, args := takeRawFlag(args)
	stdout = workloadOutput(stdout, raw, c.isTerminal)
	host := ""
	container := ""
	var command []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--host":
			if i+1 >= len(args) {
				return fmt.Errorf("serve exec: --host requires a value")
			}
			i++
			host = args[i]
		case "--container":
			if i+1 >= len(args) {
				return fmt.Errorf("serve exec: --container requires a value")
			}
			i++
			container = args[i]
		case "--":
			command = args[i+1:]
			i = len(args)
		default:
			return fmt.Errorf("serve exec: unknown argument %s", args[i])
		}
	}
	if container == "" {
		return fmt.Errorf("serve exec: --container is required")
	}
	if len(command) == 0 {
		return fmt.Errorf("serve exec: command is required after --")
	}

	if host != "" {
		if c.socketExplicit {
			return fmt.Errorf("serve exec: --socket cannot be combined with --host")
		}
		if err := config.ValidateSSHHost(host); err != nil {
			return fmt.Errorf("serve exec: %w", err)
		}
		quotedCommand := make([]string, len(command))
		for i, arg := range command {
			quotedCommand[i] = shellQuote(arg)
		}
		remote := fmt.Sprintf("sudo serve exec --container %s -- %s", shellQuote(container), strings.Join(quotedCommand, " "))
		if err := c.sshRunner.Run(ctx, host, remote, nil, stdout); err != nil {
			return fmt.Errorf("serve exec: %s: %w", host, err)
		}
		return nil
	}

	payload, err := json.Marshal(daemon.ExecRequest{Container: container, Command: command})
	if err != nil {
		return err
	}
	response, err := agentSocketRequestWithBody(ctx, c.socketPath, http.MethodPost, "/v1/exec", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var result daemon.ExecResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return err
	}
	fmt.Fprint(stdout, result.Output)
	if result.Error != "" {
		return fmt.Errorf("serve exec: %s", result.Error)
	}
	return nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (c *Command) runDoctor(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return fmt.Errorf("serve doctor: unknown argument %s", args[0])
	}
	return c.socketOutput(ctx, http.MethodPost, "/v1/doctor", nil, stdout)
}

func (c *Command) socketOutput(ctx context.Context, method, path string, value any, stdout io.Writer) error {
	var body io.Reader
	if value != nil {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}
	response, err := agentSocketRequestWithBody(ctx, c.socketPath, method, path, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, err = io.Copy(stdout, response.Body)
	return err
}

func (c *Command) runRemove(ctx context.Context, args []string, stdout io.Writer) error {
	options, err := parseRemoveOptions(args)
	if err != nil {
		return err
	}
	if !options.force {
		return fmt.Errorf("serve remove: --force is required for now")
	}
	return c.socketOutput(ctx, http.MethodPost, "/v1/remove", daemon.RemoveRequest{Force: options.force, Service: options.filters["serve.service"], Destination: options.filters["serve.destination"], Role: options.filters["serve.role"]}, stdout)
}

func (c *Command) runPrune(ctx context.Context, args []string, stdout io.Writer) error {
	force := false
	for _, arg := range args {
		if arg != "--force" {
			return fmt.Errorf("serve prune: unknown argument %s", arg)
		}
		force = true
	}
	if !force {
		return fmt.Errorf("serve prune: --force is required for now")
	}
	return c.socketOutput(ctx, http.MethodPost, "/v1/prune", daemon.PruneRequest{Force: force}, stdout)
}

func (c *Command) runRollback(ctx context.Context, args []string, stdout io.Writer) error {
	options, err := parseRollbackOptions(args)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(daemon.RollbackRequest{Service: options.service, Destination: options.destination})
	if err != nil {
		return err
	}
	response, err := agentSocketRequestWithBody(ctx, c.socketPath, http.MethodPost, "/v1/rollback", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var result daemon.RollbackResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return fmt.Errorf("serve rollback: decode outcome: %w", err)
	}
	if _, err := io.WriteString(stdout, result.Output); err != nil {
		return err
	}
	if result.Error != "" {
		return fmt.Errorf("serve rollback: %s", result.Error)
	}
	if result.Status != "completed" {
		return fmt.Errorf("serve rollback: agent did not report a completed rollback (status %q)", result.Status)
	}
	return nil
}

func (c *Command) runSecrets(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("serve secrets: expected subcommand")
	}
	if args[0] != "edit" {
		return fmt.Errorf("serve secrets %s is not implemented yet", args[0])
	}
	path := "serve.secrets.yml"
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--file":
			if i+1 >= len(args) {
				return fmt.Errorf("serve secrets edit: --file requires a value")
			}
			path = args[i+1]
			i++
		default:
			return fmt.Errorf("serve secrets edit: unknown argument %s", args[i])
		}
	}
	if err := c.runner.Run(ctx, "sops", path); err != nil {
		return fmt.Errorf("serve secrets edit: %w", err)
	}
	fmt.Fprintf(stdout, "Edited %s\n", path)
	return nil
}

type containerSelection struct {
	container string
	filters   map[string]string
}

func parseContainerSelection(command string, args []string) (containerSelection, error) {
	selection := containerSelection{filters: map[string]string{}}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--container":
			if i+1 >= len(args) {
				return selection, fmt.Errorf("%s: --container requires a value", command)
			}
			selection.container = args[i+1]
			i++
		case "--service":
			if i+1 >= len(args) {
				return selection, fmt.Errorf("%s: --service requires a value", command)
			}
			selection.filters["serve.service"] = args[i+1]
			i++
		case "--destination":
			if i+1 >= len(args) {
				return selection, fmt.Errorf("%s: --destination requires a value", command)
			}
			selection.filters["serve.destination"] = args[i+1]
			i++
		case "--role":
			if i+1 >= len(args) {
				return selection, fmt.Errorf("%s: --role requires a value", command)
			}
			selection.filters["serve.role"] = args[i+1]
			i++
		default:
			return selection, fmt.Errorf("%s: unknown argument %s", command, args[i])
		}
	}
	return selection, nil
}

type removeOptions struct {
	force   bool
	filters map[string]string
}

func parseRemoveOptions(args []string) (removeOptions, error) {
	options := removeOptions{filters: map[string]string{}}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--force":
			options.force = true
		case "--service":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve remove: --service requires a value")
			}
			options.filters["serve.service"] = args[i+1]
			i++
		case "--destination":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve remove: --destination requires a value")
			}
			options.filters["serve.destination"] = args[i+1]
			i++
		case "--role":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve remove: --role requires a value")
			}
			options.filters["serve.role"] = args[i+1]
			i++
		default:
			return options, fmt.Errorf("serve remove: unknown argument %s", args[i])
		}
	}
	return options, nil
}

type rollbackOptions struct {
	service     string
	destination string
}

func parseRollbackOptions(args []string) (rollbackOptions, error) {
	options := rollbackOptions{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--service":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve rollback: --service requires a value")
			}
			options.service = args[i+1]
			i++
		case "--destination":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve rollback: --destination requires a value")
			}
			options.destination = args[i+1]
			i++
		case "--state-dir":
			return options, fmt.Errorf("serve rollback: --state-dir belongs on serve agent run; use --socket to select an agent")
		default:
			return options, fmt.Errorf("serve rollback: unknown argument %s", args[i])
		}
	}
	if options.service == "" {
		return options, fmt.Errorf("serve rollback: --service is required")
	}
	if options.destination == "" {
		return options, fmt.Errorf("serve rollback: --destination is required")
	}
	return options, nil
}

func (c *Command) runAgent(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("serve agent: expected subcommand")
	}
	switch args[0] {
	case "run":
		return c.runAgentDaemon(ctx, args[1:], stdout)
	case "reconcile":
		return runAgentReconcile(ctx, args[1:], stdout)
	case "status":
		return runAgentStatus(ctx, args[1:], stdout)
	case "logs":
		return runAgentLogs(ctx, args[1:], stdout)
	case "events":
		return runAgentEvents(ctx, args[1:], stdout)
	}
	if args[0] != "apply" {
		return fmt.Errorf("serve agent %s is not implemented yet", args[0])
	}
	options, err := parseAgentApplyOptions(args[1:])
	if err != nil {
		return err
	}

	desired, err := loadDesiredState(options.path)
	if err != nil {
		return fmt.Errorf("serve agent apply: %w", err)
	}
	if err := agentstate.ValidateIdentity(desired.Service, desired.Destination); err != nil {
		return fmt.Errorf("serve agent apply: %w", err)
	}
	if err := planner.ValidateDesired(desired); err != nil {
		return fmt.Errorf("serve agent apply: %w", err)
	}
	if err := submitDesired(ctx, options.socketPath, desired); err != nil {
		return fmt.Errorf("serve agent apply: %w", err)
	}
	fmt.Fprintf(stdout, "Applied desired state for %s %s %s\n", desired.Service, desired.Destination, desired.Version)
	return nil
}

func (c *Command) runAgentDaemon(ctx context.Context, args []string, stdout io.Writer) error {
	options := agentRunOptions{
		stateDir:          daemon.DefaultStateDir,
		socketPath:        daemon.DefaultSocketPath,
		reconcileInterval: daemon.DefaultReconcileInterval,
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--state-dir":
			if i+1 >= len(args) {
				return fmt.Errorf("serve agent run: --state-dir requires a value")
			}
			i++
			options.stateDir = args[i]
		case "--socket":
			if i+1 >= len(args) {
				return fmt.Errorf("serve agent run: --socket requires a value")
			}
			i++
			options.socketPath = args[i]
		case "--reconcile-interval":
			if i+1 >= len(args) {
				return fmt.Errorf("serve agent run: --reconcile-interval requires a value")
			}
			i++
			interval, err := time.ParseDuration(args[i])
			if err != nil {
				return fmt.Errorf("serve agent run: parse --reconcile-interval: %w", err)
			}
			options.reconcileInterval = interval
		default:
			return fmt.Errorf("serve agent run: unknown flag %q", args[i])
		}
	}

	fmt.Fprintf(stdout, "serve-agent starting on %s (state dir %s)\n", options.socketPath, options.stateDir)
	return daemon.Run(ctx, daemon.Config{
		Runtime:           c.agentRuntime,
		StateDir:          options.stateDir,
		SocketPath:        options.socketPath,
		ReconcileInterval: options.reconcileInterval,
	})
}

type agentRunOptions struct {
	stateDir          string
	socketPath        string
	reconcileInterval time.Duration
}

// agentSocketRequest performs one HTTP request against the daemon's Unix
// socket and returns the response after checking for a 200.
func agentSocketRequest(ctx context.Context, socketPath string, method string, path string) (*http.Response, error) {
	return agentSocketRequestWithBody(ctx, socketPath, method, path, nil)
}

func agentSocketRequestWithBody(ctx context.Context, socketPath string, method string, path string, body io.Reader) (*http.Response, error) {
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			return dialVerifiedAgent(ctx, socketPath, trustedAgentUIDs())
		},
	}}
	request, err := http.NewRequestWithContext(ctx, method, "http://serve-agent"+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("contact agent socket %s (ensure serve agent run is running and you have socket access): %w", socketPath, err)
	}
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		response.Body.Close()
		return nil, fmt.Errorf("agent returned %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return response, nil
}

// parseHostFlag consumes --host from args, returning the host and the
// remaining arguments.
func parseHostFlag(command string, args []string) (string, []string, error) {
	host := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--host" {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("%s: --host requires a value", command)
			}
			i++
			host = args[i]
			continue
		}
		rest = append(rest, args[i])
	}
	if host != "" {
		if err := config.ValidateSSHHost(host); err != nil {
			return "", nil, fmt.Errorf("%s: %w", command, err)
		}
	}
	return host, rest, nil
}

// parseSocketFlag consumes --socket from args, returning the socket path
// and the remaining arguments.
func parseSocketFlag(command string, args []string) (string, []string, error) {
	socketPath := daemon.DefaultSocketPath
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if args[i] == "--socket" {
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return "", nil, fmt.Errorf("%s: --socket requires a value", command)
			}
			i++
			socketPath = args[i]
			continue
		}
		rest = append(rest, args[i])
	}
	return socketPath, rest, nil
}

// runAgentReconcile asks the local agent to reconcile its persisted desired state.
func runAgentReconcile(ctx context.Context, args []string, stdout io.Writer) error {
	socketPath, rest, err := parseSocketFlag("serve agent reconcile", args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("serve agent reconcile: unknown flag %q", rest[0])
	}
	response, err := agentSocketRequest(ctx, socketPath, http.MethodPost, "/v1/reconcile")
	if err != nil {
		return fmt.Errorf("serve agent reconcile: %w", err)
	}
	response.Body.Close()
	fmt.Fprintln(stdout, "Agent reconciled")
	return nil
}

func runAgentStatus(ctx context.Context, args []string, stdout io.Writer) error {
	socketPath, rest, err := parseSocketFlag("serve agent status", args)
	if err != nil {
		return err
	}
	rawJSON := false
	for _, arg := range rest {
		if arg != "--json" {
			return fmt.Errorf("serve agent status: unknown flag %q", arg)
		}
		rawJSON = true
	}

	response, err := agentSocketRequest(ctx, socketPath, http.MethodGet, "/v1/status")
	if err != nil {
		return fmt.Errorf("serve agent status: %w", err)
	}
	defer response.Body.Close()

	if rawJSON {
		_, err = io.Copy(stdout, response.Body)
		return err
	}

	var states []agentstate.ActualState
	if err := json.NewDecoder(response.Body).Decode(&states); err != nil {
		return fmt.Errorf("serve agent status: decode response: %w", err)
	}
	if len(states) == 0 {
		fmt.Fprintln(stdout, "No Serve-managed containers found.")
		return nil
	}
	writer := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "SERVICE\tDESTINATION\tROLE\tVERSION\tCONTAINER\tSTATUS")
	for _, state := range states {
		for _, container := range state.Containers {
			// Dependencies are not tied to an application version.
			version := container.Version
			if version == "" {
				version = "-"
			}
			fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n", state.Service, state.Destination, container.Role, version, container.Name, container.Status)
		}
	}
	return writer.Flush()
}

func runAgentLogs(ctx context.Context, args []string, stdout io.Writer) error {
	raw, args := takeRawFlag(args)
	stdout = workloadOutput(stdout, raw, isTerminal)
	socketPath, rest, err := parseSocketFlag("serve agent logs", args)
	if err != nil {
		return err
	}
	container := ""
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--container":
			if i+1 >= len(rest) {
				return fmt.Errorf("serve agent logs: --container requires a value")
			}
			i++
			container = rest[i]
		default:
			return fmt.Errorf("serve agent logs: unknown flag %q", rest[i])
		}
	}
	if container == "" {
		return fmt.Errorf("serve agent logs: --container is required")
	}

	response, err := agentSocketRequest(ctx, socketPath, http.MethodGet, "/v1/logs?container="+url.QueryEscape(container))
	if err != nil {
		return fmt.Errorf("serve agent logs: %w", err)
	}
	defer response.Body.Close()
	_, err = io.Copy(stdout, response.Body)
	return err
}

func runAgentEvents(ctx context.Context, args []string, stdout io.Writer) error {
	socketPath, rest, err := parseSocketFlag("serve agent events", args)
	if err != nil {
		return err
	}
	once := false
	for _, arg := range rest {
		if arg != "--once" {
			return fmt.Errorf("serve agent events: unknown flag %q", arg)
		}
		once = true
	}

	response, err := agentSocketRequest(ctx, socketPath, http.MethodGet, "/v1/events")
	if err != nil {
		return fmt.Errorf("serve agent events: %w", err)
	}
	defer response.Body.Close()

	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		fmt.Fprintln(stdout, scanner.Text())
		if once {
			return nil
		}
	}
	return scanner.Err()
}

func (c *Command) runDeploy(ctx context.Context, args []string, stdout io.Writer) error {
	options, err := parseDeployOptions(args)
	if err != nil {
		return err
	}
	if !options.local && c.socketExplicit {
		return fmt.Errorf("serve deploy: --socket requires --local")
	}
	configs, err := config.LoadServices(options.configPath)
	if err != nil {
		return fmt.Errorf("serve deploy: %w", err)
	}
	if options.service != "" {
		var selected []config.Config
		for _, cfg := range configs {
			if cfg.Service == options.service {
				selected = append(selected, cfg)
			}
		}
		if len(selected) == 0 {
			return fmt.Errorf("serve deploy: service %q not found in %s", options.service, options.configPath)
		}
		configs = selected
	}
	var deployments []remoteDeployment
	for _, cfg := range configs {
		secretsFile, err := secretsFileContent(cfg, options.configPath)
		if err != nil {
			return fmt.Errorf("serve deploy: %w", err)
		}
		planned, err := planRemoteDeploy(cfg, options, secretsFile)
		if err != nil {
			return err
		}
		deployments = append(deployments, planned...)
	}
	if !options.local {
		return c.applyRemoteDeployments(ctx, deployments, stdout)
	}
	for _, deployment := range deployments {
		desired := deployment.desired
		if err := submitDesired(ctx, c.socketPath, desired); err != nil {
			return fmt.Errorf("serve deploy: %w", err)
		}
		fmt.Fprintf(stdout, "Deployed %s %s %s locally\n", desired.Service, desired.Destination, desired.Version)
	}
	return nil
}

type remoteDeployment struct {
	host    string
	desired planner.DesiredState
	payload []byte
}

// planRemoteDeploy computes selected per-host states for either transport,
// allowing the complete manifest to fail validation before deployment.
func planRemoteDeploy(cfg config.Config, options deployOptions, secretsFile string) ([]remoteDeployment, error) {
	hosts := configHosts(cfg)
	if options.local {
		hosts = []string{options.host}
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("serve deploy: no hosts configured for service %s", cfg.Service)
	}

	deployments := make([]remoteDeployment, 0, len(hosts))
	for _, host := range hosts {
		desired, err := planner.Plan(cfg, planner.Options{Host: host, Version: options.version, SecretsFileContent: secretsFile})
		if err != nil {
			return nil, fmt.Errorf("serve deploy: plan desired state for %s: %w", host, err)
		}
		payload, err := json.MarshalIndent(desired, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("serve deploy: encode desired state for %s: %w", host, err)
		}
		deployments = append(deployments, remoteDeployment{host: host, desired: desired, payload: payload})
	}
	return deployments, nil
}

// applyRemoteDeployments feeds precomputed desired states to transactional
// agent applies over SSH. Each host promotes desired state only after cutover.
func (c *Command) applyRemoteDeployments(ctx context.Context, deployments []remoteDeployment, stdout io.Writer) error {
	for _, deployment := range deployments {
		apply := fmt.Sprintf("sudo serve agent apply /dev/stdin --socket %s", daemon.DefaultSocketPath)
		if err := c.sshRunner.Run(ctx, deployment.host, apply, bytes.NewReader(deployment.payload), nil); err != nil {
			return fmt.Errorf("serve deploy: apply desired state on %s: %w", deployment.host, err)
		}
		desired := deployment.desired
		fmt.Fprintf(stdout, "Deployed %s %s %s to %s\n", desired.Service, desired.Destination, desired.Version, deployment.host)
	}
	return nil
}

// secretsFileContent reads the encrypted secrets file so it can travel
// inside the desired state (SOPS ciphertext only). The path mirrors the
// planner's secrets_ref: serve.secrets.yml next to the config file.
func secretsFileContent(cfg config.Config, configPath string) (string, error) {
	if !config.HasEnvSecrets(cfg) {
		return "", nil
	}
	path := filepath.Join(filepath.Dir(configPath), "serve.secrets.yml")
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secrets file %s (required because application or dependency secrets are configured): %w", path, err)
	}
	return string(contents), nil
}

func configHosts(cfg config.Config) []string {
	seen := map[string]struct{}{}
	var hosts []string
	add := func(candidates []string) {
		for _, host := range candidates {
			trimmed := strings.TrimSpace(host)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			hosts = append(hosts, trimmed)
		}
	}
	for _, role := range sortedKeys(cfg.Servers) {
		add(cfg.Servers[role].Hosts)
	}
	dependencies := cfg.Dependencies
	if dependencies == nil {
		dependencies = cfg.Accessories
	}
	for _, name := range sortedKeys(dependencies) {
		add(dependencies[name].Hosts)
	}
	return hosts
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func submitDesired(ctx context.Context, socket string, desired planner.DesiredState) error {
	if err := agentstate.ValidateIdentity(desired.Service, desired.Destination); err != nil {
		return err
	}
	if err := planner.ValidateDesired(desired); err != nil {
		return err
	}
	payload, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	response, err := agentSocketRequestWithBody(ctx, socket, http.MethodPut, "/v1/desired-state", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func loadDesiredState(path string) (planner.DesiredState, error) {
	file, err := os.Open(path)
	if err != nil {
		return planner.DesiredState{}, fmt.Errorf("open desired state %s: %w", path, err)
	}
	defer file.Close()
	var desired planner.DesiredState
	if err := json.NewDecoder(file).Decode(&desired); err != nil {
		return planner.DesiredState{}, fmt.Errorf("decode desired state %s: %w", path, err)
	}
	return desired, nil
}

type agentApplyOptions struct {
	path       string
	socketPath string
}

func parseAgentApplyOptions(args []string) (agentApplyOptions, error) {
	options := agentApplyOptions{socketPath: daemon.DefaultSocketPath}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--state-dir":
			return options, fmt.Errorf("serve agent apply: --state-dir belongs on serve agent run; use --socket to select an agent")
		case "--socket":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve agent apply: --socket requires a value")
			}
			options.socketPath = args[i+1]
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return options, fmt.Errorf("serve agent apply: unknown argument %s", args[i])
			}
			if options.path != "" {
				return options, fmt.Errorf("serve agent apply: multiple desired state files provided")
			}
			options.path = args[i]
		}
	}
	if options.path == "" {
		return options, fmt.Errorf("serve agent apply: desired state path is required")
	}
	return options, nil
}

type deployOptions struct {
	local      bool
	configPath string
	service    string
	host       string
	version    string
}

func parseDeployOptions(args []string) (deployOptions, error) {
	options := deployOptions{configPath: "serve.yml", host: "localhost", version: "dev"}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--local":
			options.local = true
		case "--config":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve deploy: --config requires a value")
			}
			options.configPath = args[i+1]
			i++
		case "--service":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve deploy: --service requires a value")
			}
			options.service = args[i+1]
			i++
		case "--host":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve deploy: --host requires a value")
			}
			options.host = args[i+1]
			i++
		case "--version":
			if i+1 >= len(args) {
				return options, fmt.Errorf("serve deploy: --version requires a value")
			}
			options.version = args[i+1]
			i++
		case "--state-dir":
			return options, fmt.Errorf("serve deploy: --state-dir belongs on serve agent run; use --socket to select an agent")
		default:
			return options, fmt.Errorf("serve deploy: unknown argument %s", args[i])
		}
	}
	return options, nil
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// execSSHRunner shells out to the system ssh binary so the operator's SSH
// config, keys, and known_hosts apply.
type execSSHRunner struct{}

func (execSSHRunner) Run(ctx context.Context, host string, command string, stdin io.Reader, stdout io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	cmd := exec.CommandContext(ctx, "ssh", "--", host, command)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func printHelp(w io.Writer) {
	fmt.Fprint(w, `Usage:
  serve <command>

Implemented commands:
  init              Create a starter serve.yml
  status            Show containers through the local agent
  logs              Stream container logs
  events            Stream Docker runtime events
  doctor            Ask the agent to check Docker and its network
  remove            Remove workloads and their desired state
  prune             Remove stopped, non-desired managed containers
  rollback          Apply the stored last-good desired state
  secrets edit      Edit SOPS-encrypted secrets
  agent apply       Submit desired-state JSON to the local agent
  agent run         Run the long-lived host agent daemon
  agent reconcile   Poke the local agent daemon to reconcile now
  agent status      Show status from the local agent daemon
  agent logs        Stream container logs from the local agent daemon
  agent events      Stream runtime events from the local agent daemon
  deploy            Upload desired state to remote hosts over SSH
  deploy --local    Plan and submit desired state to the local agent
  exec              Run a command in a managed container (--host for remote)
  version           Print build version
  help              Show this help

Local operations require a running agent: --socket PATH overrides
/run/serve/agent.sock. There is no direct-Docker or standalone fallback.
Only agent run accepts --state-dir. Local deploy --host selects a manifest host.
Remote variants: status --config, logs --host, events --host, exec --host.
On a terminal, logs and exec output has control characters made visible
(ESC as ^[) so a workload cannot rewrite the screen or clipboard; pass --raw
for byte-exact output.

Not implemented yet:
  setup             Prepare a remote VM
`)
}

const starterConfig = `service: my-app
image: ghcr.io/acme/my-app
destination: production

servers:
  web:
    hosts:
      - localhost
    command: [./server]
    app_port: 3000
    replicas: 1

networking:
  private_network: serve

retain_containers: 5
`

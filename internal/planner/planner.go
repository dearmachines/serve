package planner

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/uptimenine/serve/internal/config"
	"github.com/uptimenine/serve/internal/volume"
	"gopkg.in/yaml.v3"
)

type Options struct {
	Host               string
	Version            string
	Destination        string
	SecretsRef         string
	SecretCiphertext   map[string]string
	SecretsFileContent string // whole encrypted secrets file, embedded for host-side decryption
}

type DesiredState struct {
	Service          string      `json:"service"`
	Destination      string      `json:"destination"`
	Host             string      `json:"host"`
	Version          string      `json:"version"`
	Network          string      `json:"network"`
	RetainContainers int         `json:"retain_containers"`
	SecretsFile      string      `json:"secrets_file,omitempty"` // SOPS ciphertext, never plaintext
	Proxy            ProxyRoute  `json:"proxy,omitempty"`
	Containers       []Container `json:"containers"`
}

// ProxyRoute carries the public routing settings for the app role.
type ProxyRoute struct {
	Hosts         []string `json:"hosts,omitempty"`
	SSL           bool     `json:"ssl,omitempty"`
	DeployTimeout string   `json:"deploy_timeout,omitempty"`
	DrainTimeout  string   `json:"drain_timeout,omitempty"`
}

type Container struct {
	Name             string            `json:"name"`
	Role             string            `json:"role"`
	ContainerType    string            `json:"container_type"`
	Image            string            `json:"image"`
	Command          []string          `json:"command,omitempty"`
	Ports            []Port            `json:"ports,omitempty"`
	Replica          int               `json:"replica"`
	Proxy            bool              `json:"proxy,omitempty"`
	SecretsRef       string            `json:"secrets_ref,omitempty"`
	SecretNames      []string          `json:"secret_names,omitempty"`
	SecretCiphertext map[string]string `json:"secret_ciphertext,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Healthcheck      *Healthcheck      `json:"healthcheck,omitempty"`
	Restart          Restart           `json:"restart,omitempty"`
	Aliases          []string          `json:"aliases,omitempty"`
	Volumes          []string          `json:"volumes,omitempty"`
	Resources        Resources         `json:"resources,omitzero"`
	Labels           map[string]string `json:"labels"`
}

// Resources are per-container limits; zero fields are unlimited. omitzero
// keeps unlimited containers' spec hashes unchanged from older versions.
type Resources struct {
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	NanoCPUs    int64 `json:"nano_cpus,omitempty"`
	PidsLimit   int64 `json:"pids_limit,omitempty"`
}

type Port struct {
	Name          string `json:"name"`
	ContainerPort int    `json:"container_port"`
	HostPort      int    `json:"host_port,omitempty"`
	HostIP        string `json:"host_ip,omitempty"`
}

type Healthcheck struct {
	Type     string `json:"type"`
	Path     string `json:"path,omitempty"`
	Port     int    `json:"port,omitempty"`
	Interval string `json:"interval,omitempty"`
	Timeout  string `json:"timeout,omitempty"`
	Retries  int    `json:"retries,omitempty"`
}

type Restart struct {
	Policy         string `json:"policy,omitempty"`
	Controller     string `json:"controller,omitempty"`
	InitialBackoff string `json:"initial_backoff,omitempty"`
	MaxBackoff     string `json:"max_backoff,omitempty"`
	MaxAttempts    int    `json:"max_attempts,omitempty"`
	Window         string `json:"window,omitempty"`
}

type GitState struct {
	SHA   string
	Dirty bool
}

// dependencyNameHashLength is how much of a dependency's spec hash appears in
// its container name.
const dependencyNameHashLength = 12

var namePartPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func Plan(cfg config.Config, opts Options) (DesiredState, error) {
	if strings.TrimSpace(opts.Host) == "" {
		return DesiredState{}, fmt.Errorf("host is required")
	}
	if strings.TrimSpace(opts.Version) == "" {
		return DesiredState{}, fmt.Errorf("version is required")
	}
	if !namePartPattern.MatchString(opts.Version) {
		return DesiredState{}, fmt.Errorf("version %q cannot be used in a container name", opts.Version)
	}

	destination := opts.Destination
	if destination == "" {
		destination = cfg.Destination
	}
	if destination == "" {
		destination = "default"
	}

	network := cfg.Networking.PrivateNetwork
	if network == "" {
		network = "serve"
	}

	retainContainers := cfg.RetainContainers
	if retainContainers == 0 {
		retainContainers = 5
	}

	state := DesiredState{
		Service:          cfg.Service,
		Destination:      destination,
		Host:             opts.Host,
		Version:          opts.Version,
		Network:          network,
		RetainContainers: retainContainers,
	}
	if config.HasEnvSecrets(cfg) {
		state.SecretsFile = opts.SecretsFileContent
	}
	state.Proxy = ProxyRoute{
		Hosts:         append([]string(nil), cfg.Proxy.Hosts...),
		SSL:           cfg.Proxy.SSL == "auto" || cfg.Proxy.SSL == "true",
		DeployTimeout: durationString(cfg.Proxy.DeployTimeout),
		DrainTimeout:  durationString(cfg.Proxy.DrainTimeout),
	}

	for _, role := range sortedServerRoles(cfg.Servers) {
		server := cfg.Servers[role]
		if !hostMatches(server.Hosts, opts.Host) {
			continue
		}

		replicas := server.Replicas
		if replicas == 0 {
			replicas = 1
		}

		for replica := 1; replica <= replicas; replica++ {
			container := Container{
				Name:          containerName(cfg.Service, role, destination, opts.Version, replica),
				Role:          role,
				ContainerType: "app",
				Image:         imageWithVersion(cfg.Image, opts.Version),
				Command:       append([]string(nil), server.Command...),
				Replica:       replica,
				Proxy:         role == appRole(cfg),
				Env:           copyStringMap(cfg.Env.Plain),
				Healthcheck:   healthcheck(server.Healthcheck),
				Restart:       restart(server.Restart),
				Aliases:       append([]string(nil), server.Aliases...),
				Volumes:       append([]string(nil), server.Volumes...),
				Resources:     resources(server.Resources),
				Labels:        labels(cfg.Service, destination, role, opts.Version, replica, "app"),
			}
			if server.AppPort > 0 {
				container.Ports = []Port{{Name: "http", ContainerPort: server.AppPort}}
			}
			applySecrets(&container, cfg.Env, cfg.Secrets, opts)
			container.Labels["serve.spec_hash"] = specHash(container, specOwner{}, state.Network, state.SecretsFile)
			state.Containers = append(state.Containers, container)
		}
	}

	dependencies := cfg.Dependencies
	if dependencies == nil {
		dependencies = cfg.Accessories
	}
	for _, name := range sortedDependencyNames(dependencies) {
		dependency := dependencies[name]
		if !hostMatches(dependency.Hosts, opts.Host) {
			continue
		}

		// A dependency has its own lifecycle: it is identified by its spec,
		// not by the application version, so an unchanged dependency plans to
		// the same container on every deploy and keeps running.
		container := Container{
			Role:          name,
			ContainerType: "accessory",
			Image:         dependency.Image,
			Command:       append([]string(nil), dependency.Command...),
			Replica:       1,
			Restart:       restart(dependency.Restart),
			Aliases:       append([]string(nil), dependency.Aliases...),
			Volumes:       append([]string(nil), dependency.Volumes...),
			Resources:     resources(dependency.Resources),
			Env:           copyStringMap(dependency.Env.Plain),
			Labels:        labels(cfg.Service, destination, name, "", 1, "accessory"),
		}
		if dependency.InternalPort > 0 {
			port := Port{Name: "tcp", ContainerPort: dependency.InternalPort}
			if dependency.Publish != nil {
				port.HostPort = dependency.Publish.HostPort
				port.HostIP = dependency.Publish.HostIP
				if port.HostIP == "" {
					port.HostIP = "127.0.0.1"
				}
			}
			container.Ports = []Port{port}
		}
		applySecrets(&container, dependency.Env, cfg.Secrets, opts)
		// The hash is taken before the name is set because the name is
		// derived from it. It covers the owner because the hyphen-joined name
		// alone cannot tell a/db/db-prod from a-db/db/prod.
		hash := specHash(container, specOwner{Service: cfg.Service, Destination: destination}, state.Network, state.SecretsFile)
		container.Labels["serve.spec_hash"] = hash
		container.Name = containerName(cfg.Service, name, destination, hash[:dependencyNameHashLength], 1)
		state.Containers = append(state.Containers, container)
	}

	if len(state.Containers) == 0 {
		return DesiredState{}, fmt.Errorf("no workloads configured for host %q", opts.Host)
	}
	return state, nil
}

func ValidateDesired(desired DesiredState) error {
	if len(desired.Containers) == 0 {
		return fmt.Errorf("desired state must contain at least one container")
	}
	for _, container := range desired.Containers {
		if err := volume.ValidateAll(container.Volumes); err != nil {
			return fmt.Errorf("container %s volumes: %w", container.Name, err)
		}
	}
	return nil
}

func ResolveVersion(state GitState, suffix func() string) (string, error) {
	sha := strings.TrimSpace(state.SHA)
	if sha == "" {
		return "", fmt.Errorf("git SHA is required")
	}
	if !state.Dirty {
		return sha, nil
	}

	random := strings.TrimSpace(suffix())
	if random == "" {
		return "", fmt.Errorf("dirty version suffix is required")
	}
	return sha + "_uncommitted_" + random, nil
}

func sortedServerRoles(servers map[string]config.ServerConfig) []string {
	roles := make([]string, 0, len(servers))
	for role := range servers {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	return roles
}

func sortedDependencyNames(dependencies map[string]config.DependencyConfig) []string {
	names := make([]string, 0, len(dependencies))
	for name := range dependencies {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func hostMatches(hosts []string, host string) bool {
	for _, candidate := range hosts {
		if candidate == host {
			return true
		}
	}
	return false
}

func containerName(service string, role string, destination string, version string, replica int) string {
	return fmt.Sprintf("%s-%s-%s-%s-r%d", service, role, destination, version, replica)
}

func imageWithVersion(image string, version string) string {
	if strings.Contains(image, "@") {
		return image
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon > lastSlash {
		return image
	}
	return image + ":" + version
}

func appRole(cfg config.Config) string {
	if cfg.Proxy.AppRole != "" {
		return cfg.Proxy.AppRole
	}
	return "web"
}

func applySecrets(container *Container, env config.EnvConfig, secrets config.SecretsConfig, opts Options) {
	if len(env.Secret) == 0 {
		return
	}

	container.SecretNames = append([]string(nil), env.Secret...)
	container.SecretsRef = opts.SecretsRef
	if container.SecretsRef == "" {
		provider := secrets.Provider
		if provider == "" {
			provider = "sops"
		}
		container.SecretsRef = provider + ":serve.secrets.yml"
	}

	for _, name := range env.Secret {
		ciphertext, ok := opts.SecretCiphertext[name]
		if !ok {
			continue
		}
		if container.SecretCiphertext == nil {
			container.SecretCiphertext = map[string]string{}
		}
		container.SecretCiphertext[name] = ciphertext
	}
}

// specOwner identifies the service and destination a hashed container belongs
// to. Application containers leave it empty: their names carry the version.
type specOwner struct {
	Service     string `json:"service,omitempty"`
	Destination string `json:"destination,omitempty"`
}

func specHash(container Container, owner specOwner, network string, secretsFile string) string {
	container.Labels = nil
	secretValues, invalidSecretsFile := secretValuesForHash(container.SecretNames, secretsFile)
	encoded, err := json.Marshal(struct {
		Container          Container         `json:"container"`
		Owner              specOwner         `json:"owner,omitzero"`
		Network            string            `json:"network"`
		SecretValues       map[string]string `json:"secret_values,omitempty"`
		InvalidSecretsFile string            `json:"invalid_secrets_file,omitempty"`
	}{
		Container:          container,
		Owner:              owner,
		Network:            network,
		SecretValues:       secretValues,
		InvalidSecretsFile: invalidSecretsFile,
	})
	if err != nil {
		panic(fmt.Sprintf("encode container spec hash: %v", err))
	}
	hash := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", hash[:])
}

func secretValuesForHash(names []string, secretsFile string) (map[string]string, string) {
	if len(names) == 0 || secretsFile == "" {
		return nil, ""
	}

	decoded := map[string]any{}
	if err := yaml.Unmarshal([]byte(secretsFile), &decoded); err != nil {
		return nil, secretsFile
	}

	values := make(map[string]string, len(names))
	for _, name := range names {
		value, ok := decoded[name]
		if !ok {
			values[name] = "<missing>"
			continue
		}
		if stringValue, ok := value.(string); ok {
			values[name] = stringValue
			continue
		}
		encoded, err := yaml.Marshal(value)
		if err != nil {
			values[name] = fmt.Sprintf("%v", value)
			continue
		}
		values[name] = string(encoded)
	}
	return values, ""
}

func copyStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	copy := make(map[string]string, len(source))
	for key, value := range source {
		copy[key] = value
	}
	return copy
}

func healthcheck(source config.HealthcheckConfig) *Healthcheck {
	if source.HTTP.Path == "" && source.HTTP.Port == 0 && source.Interval.Duration == 0 && source.Timeout.Duration == 0 && source.Retries == 0 {
		return nil
	}
	check := &Healthcheck{
		Interval: durationString(source.Interval),
		Timeout:  durationString(source.Timeout),
		Retries:  source.Retries,
	}
	if source.HTTP.Path != "" || source.HTTP.Port != 0 {
		check.Type = "http"
		check.Path = source.HTTP.Path
		check.Port = source.HTTP.Port
	}
	return check
}

// resources converts validated config limits; config.Load has already
// rejected unparsable values.
func resources(source config.ResourcesConfig) Resources {
	memory, _ := source.MemoryBytes()
	cpus, _ := source.NanoCPUs()
	return Resources{MemoryBytes: memory, NanoCPUs: cpus, PidsLimit: int64(source.Pids)}
}

func restart(source config.RestartConfig) Restart {
	return Restart{
		Policy:         source.Policy,
		Controller:     source.Controller,
		InitialBackoff: durationString(source.InitialBackoff),
		MaxBackoff:     durationString(source.MaxBackoff),
		MaxAttempts:    source.MaxAttempts,
		Window:         durationString(source.Window),
	}
}

func durationString(duration config.Duration) string {
	if duration.Duration == 0 {
		return ""
	}
	return duration.Duration.String()
}

func labels(service string, destination string, role string, version string, replica int, containerType string) map[string]string {
	labels := map[string]string{
		"serve.managed":        "true",
		"serve.service":        service,
		"serve.destination":    destination,
		"serve.role":           role,
		"serve.replica":        strconv.Itoa(replica),
		"serve.container_type": containerType,
	}
	if version != "" {
		labels["serve.version"] = version
	}
	return labels
}

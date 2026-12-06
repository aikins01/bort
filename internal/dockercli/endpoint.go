package dockercli

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ResolveEndpoint returns the Docker endpoint the user's CLI would talk to,
// honoring DOCKER_HOST, DOCKER_CONTEXT and the current context, so fork
// commands work with OrbStack, Docker Desktop, colima and rootless Docker.
// Only local unix:// endpoints are accepted, because forks bind-mount local
// paths and publish loopback ports. Migration commands keep LocalEnvironment.
func ResolveEndpoint(ctx context.Context, dockerPath string, env []string) (string, error) {
	host := ""
	for _, entry := range env {
		if key, value, _ := strings.Cut(entry, "="); key == "DOCKER_HOST" {
			host = strings.TrimSpace(value)
		}
	}
	if host == "" {
		cmd := exec.CommandContext(ctx, dockerPath, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("resolve the current Docker context: %s", strings.TrimSpace(firstNonEmpty(stderr.String(), err.Error())))
		}
		host = strings.TrimSpace(string(out))
	}
	if !strings.HasPrefix(host, "unix://") || len(host) == len("unix://") {
		return "", fmt.Errorf("fork commands need a local unix:// Docker endpoint, but the current one is %q; switch to a local context with `docker context use`", host)
	}
	return host, nil
}

// EndpointEnvironment pins env to host for a fork command and drops the
// settings that could redirect the CLI elsewhere.
func EndpointEnvironment(env []string, host string) []string {
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		switch key, _, _ := strings.Cut(entry, "="); key {
		case "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH":
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "DOCKER_HOST="+host)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

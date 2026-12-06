package coolify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"time"

	"github.com/aikins01/bort/internal/dockercli"
)

const supportedControllerImage = "dokploy/dokploy:v0.30.10@sha256:417cb052bed87c95ab43276888329da261f360c043bb81cd4afd7a2df66c4be7"

// ErrControllerDraining means the controller is scaled to zero but its tasks
// or containers have not terminated yet; retry once they have.
var ErrControllerDraining = errors.New("Dokploy controller is still draining; keep it paused and retry after it terminates")

// SourceFencer reads the local Docker engine: the Dokploy controller fence
// the operator establishes, and the runtime of source and target containers.
// It never changes engine state.
type SourceFencer struct {
	client  *http.Client
	baseURL string
}

func NewSourceFencer() (*SourceFencer, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("Dokploy source fencing requires the local Linux Docker host")
	}
	if _, err := dockercli.LocalEnvironment(os.Environ()); err != nil {
		return nil, err
	}
	return &SourceFencer{baseURL: "http://docker", client: &http.Client{
		Timeout:       time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
		}},
	}}, nil
}

// RequirePausedController verifies an operator-established fence. Dokploy runs
// as a Swarm service: stopping its task with restart=no does not prevent Swarm
// replacing it, so the service must have zero desired replicas as well.
func (f *SourceFencer) RequirePausedController(ctx context.Context) error {
	controller, err := f.service(ctx, "dokploy")
	if err != nil {
		return err
	}
	replicas, _, err := controllerState(controller)
	if err != nil {
		return err
	}
	if replicas != 0 {
		return fmt.Errorf("stop new Dokploy deployments, wait for active deployments and scheduled commands to finish, then run `docker service scale dokploy=0`; keep the controller stopped until acceptance or rollback")
	}
	return f.checkControllerDrained(ctx, controller.ID)
}

type restartPolicy struct {
	Name              string
	MaximumRetryCount int
}

type swarmService struct {
	ID      string
	Version struct{ Index uint64 }
	Spec    map[string]json.RawMessage
}

type containerInspect struct {
	ID     string `json:"Id"`
	Name   string
	Config struct {
		Labels map[string]string
		Image  string
		Env    []string
	}
	HostConfig struct {
		RestartPolicy restartPolicy
		Privileged    bool
		PidMode       string
		CapAdd        []string
		Devices       []json.RawMessage
	}
	State struct {
		Status     string
		Running    bool
		Paused     bool
		Restarting bool
		Dead       bool
		StartedAt  string
		FinishedAt string
	}
	ExecIDs []string
}

func (f *SourceFencer) service(ctx context.Context, id string) (swarmService, error) {
	var s swarmService
	err := f.request(ctx, http.MethodGet, "/services/"+url.PathEscape(id), nil, &s)
	return s, err
}

func controllerState(s swarmService) (uint64, string, error) {
	var name string
	var task struct{ ContainerSpec struct{ Image string } }
	if json.Unmarshal(s.Spec["Name"], &name) != nil || name != "dokploy" || json.Unmarshal(s.Spec["TaskTemplate"], &task) != nil {
		return 0, "", fmt.Errorf("source controller is not the standard Dokploy service")
	}
	if task.ContainerSpec.Image != supportedControllerImage {
		return 0, "", fmt.Errorf("Dokploy controller image is not the supported immutable image %s; retain any journal and inspect the installation before retrying", supportedControllerImage)
	}
	var mode struct{ Replicated *struct{ Replicas *uint64 } }
	var modes map[string]json.RawMessage
	if s.ID == "" || s.Version.Index == 0 || json.Unmarshal(s.Spec["Mode"], &mode) != nil || json.Unmarshal(s.Spec["Mode"], &modes) != nil || len(modes) != 1 || mode.Replicated == nil || mode.Replicated.Replicas == nil {
		return 0, "", fmt.Errorf("source controller must use replicated Swarm mode with an explicit desired replica count")
	}
	copySpec := make(map[string]any, len(s.Spec))
	for k, v := range s.Spec {
		if k != "Mode" {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(v))
			decoder.UseNumber()
			if err := decoder.Decode(&value); err != nil {
				return 0, "", fmt.Errorf("Docker service specification is incomplete")
			}
			copySpec[k] = value
		}
	}
	data, err := json.Marshal(copySpec)
	if err != nil {
		return 0, "", err
	}
	hash := sha256.Sum256(data)
	return *mode.Replicated.Replicas, hex.EncodeToString(hash[:]), nil
}

func (f *SourceFencer) checkControllerDrained(ctx context.Context, controllerID string) error {
	filter, _ := json.Marshal(map[string][]string{"service": {controllerID}})
	var tasks []struct{ Status struct{ State string } }
	if err := f.request(ctx, http.MethodGet, "/tasks?filters="+url.QueryEscape(string(filter)), nil, &tasks); err != nil {
		return err
	}
	if tasks == nil {
		return fmt.Errorf("Docker task inventory is incomplete")
	}
	for _, task := range tasks {
		switch task.Status.State {
		case "complete", "shutdown", "failed", "rejected", "remove":
		default:
			return fmt.Errorf("%w: controller tasks have not terminated", ErrControllerDraining)
		}
	}
	filter, _ = json.Marshal(map[string][]string{"label": {"com.docker.swarm.service.id=" + controllerID}})
	var containers []struct {
		ID string `json:"Id"`
	}
	if err := f.request(ctx, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(string(filter)), nil, &containers); err != nil {
		return err
	}
	if containers == nil {
		return fmt.Errorf("Docker controller container inventory is incomplete")
	}
	for _, listed := range containers {
		c, err := f.container(ctx, listed.ID)
		if err != nil {
			return err
		}
		if c.ID != listed.ID || c.Config.Labels["com.docker.swarm.service.id"] != controllerID {
			return fmt.Errorf("Dokploy controller container identity changed; retain the journal and recover manually")
		}
		if (c.State.Status != "exited" && c.State.Status != "dead") || c.State.Running || c.State.Restarting || c.State.Paused || len(c.ExecIDs) != 0 {
			return fmt.Errorf("%w: controller containers have not terminated", ErrControllerDraining)
		}
	}
	return nil
}

func (f *SourceFencer) container(ctx context.Context, id string) (containerInspect, error) {
	var c containerInspect
	err := f.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &c)
	return c, err
}

func (f *SourceFencer) request(ctx context.Context, method, path string, body, out any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, f.baseURL+"/v1.47"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("Docker source fence request failed; any pending mutation requires manual reconciliation")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Docker source fence request returned HTTP %d; retain the journal", resp.StatusCode)
	}
	if out != nil {
		const limit = 32 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || len(data) > limit || json.Unmarshal(data, out) != nil {
			return fmt.Errorf("Docker source fence response is incomplete")
		}
	}
	return nil
}

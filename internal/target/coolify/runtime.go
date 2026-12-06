package coolify

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/preparer"
)

func (c *Client) WaitHealthy(ctx context.Context, id string) error {
	s, err := c.getService(ctx, id)
	if err != nil {
		return err
	}
	return c.waitRuntime(ctx, s, true)
}

func (c *Client) waitRuntime(ctx context.Context, s service, running bool) error {
	engine, err := NewSourceFencer()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	expected := map[string]bool{}
	for _, app := range s.Applications {
		expected[app.Name] = true
	}
	if running && (len(expected) == 0 || len(s.Databases) != 0) {
		return fmt.Errorf("Coolify service %s has no stateless application inventory", s.UUID)
	}
	filters, _ := json.Marshal(map[string][]string{"label": {"com.docker.compose.project=" + s.UUID}})
	for {
		var containers []struct {
			ID string `json:"Id"`
		}
		if err := engine.request(ctx, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(string(filters)), nil, &containers); err != nil {
			return err
		}
		ready := true
		seen := map[string]bool{}
		for _, listed := range containers {
			var container struct {
				Config struct{ Labels map[string]string }
				Mounts []json.RawMessage
				State  struct {
					Running, Paused, Restarting, Dead bool
					Health                            *struct{ Status string }
				}
			}
			if err := engine.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(listed.ID)+"/json", nil, &container); err != nil {
				return err
			}
			if !running {
				ready = ready && !container.State.Running && !container.State.Restarting
				continue
			}
			name := container.Config.Labels["com.docker.compose.service"]
			if !expected[name] || len(container.Mounts) != 0 {
				return fmt.Errorf("Coolify target container %s has unexpected service ownership or storage; stateless verification refused", listed.ID)
			}
			seen[name] = true
			ready = ready && container.State.Running && !container.State.Paused && !container.State.Restarting && !container.State.Dead
			if container.State.Health != nil {
				if container.State.Health.Status == "unhealthy" {
					return fmt.Errorf("Coolify target service %s reports unhealthy", name)
				}
				ready = ready && container.State.Health.Status == "healthy"
			}
		}
		if ready && (!running || len(seen) == len(expected)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Coolify service %s did not reach requested runtime state: %w", s.UUID, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// VerifyRoutes probes the local traffic owner, retaining the reviewed Host and
// TLS server name instead of letting public DNS reach the old deployment.
func (c *Client) VerifyRoutes(ctx context.Context, prepare preparer.Result) error {
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, app := range prepare.Apps {
		if strings.EqualFold(app.Role, "platform") {
			continue
		}
		for _, domain := range app.Resources.Domains {
			address := domain.Host
			if !strings.Contains(address, "://") {
				address = "http://" + address
			}
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err := probeRoute(probeCtx, client, address)
			cancel()
			if err != nil {
				return fmt.Errorf("verify route %s: %w", domain.Host, err)
			}
		}
	}
	return nil
}

func probeRoute(ctx context.Context, client *http.Client, address string) error {
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return err
		}
		response, err := client.Do(req)
		if err == nil {
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 400 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

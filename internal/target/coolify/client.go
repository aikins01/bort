package coolify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/aikins01/bort/internal/preparer"
	coolifysource "github.com/aikins01/bort/internal/source/coolify"
	"github.com/aikins01/bort/internal/target/dokploy"
)

type Client struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
	// PublishedLocally reports whether a Coolify container on this host's
	// Docker engine publishes the given host port.
	PublishedLocally func(ctx context.Context, port string) (bool, error)
}

type Destination struct {
	ProjectUUID     string `json:"project_uuid"`
	EnvironmentName string `json:"environment_name"`
	ServerUUID      string `json:"server_uuid"`
	DestinationUUID string `json:"destination_uuid"`
}

func DestinationFromEnv() (Destination, error) {
	d := Destination{
		ProjectUUID:     strings.TrimSpace(os.Getenv("BORT_COOLIFY_PROJECT_UUID")),
		EnvironmentName: strings.TrimSpace(os.Getenv("BORT_COOLIFY_ENVIRONMENT")),
		ServerUUID:      strings.TrimSpace(os.Getenv("BORT_COOLIFY_SERVER_UUID")),
		DestinationUUID: strings.TrimSpace(os.Getenv("BORT_COOLIFY_DESTINATION_UUID")),
	}
	if d.ProjectUUID == "" || d.EnvironmentName == "" || d.ServerUUID == "" || d.DestinationUUID == "" {
		return d, fmt.Errorf("select the Coolify target with BORT_COOLIFY_PROJECT_UUID, BORT_COOLIFY_ENVIRONMENT, BORT_COOLIFY_SERVER_UUID, and BORT_COOLIFY_DESTINATION_UUID")
	}
	return d, nil
}

func NewClientFromEnv() (*Client, error) {
	scanner, err := coolifysource.NewScanner(os.Getenv("BORT_COOLIFY_URL"), os.Getenv("BORT_COOLIFY_TOKEN"))
	if err != nil {
		return nil, err
	}
	client := *scanner.HTTPClient
	// Never replay a mutation or forward its credentials through a redirect.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{BaseURL: scanner.BaseURL, Token: scanner.Token, HTTPClient: &client, PublishedLocally: localCoolifyPublishes}, nil
}

// localCoolifyPublishes looks for Coolify's own container, which its installer
// names coolify, publishing port on the local engine.
func localCoolifyPublishes(ctx context.Context, port string) (bool, error) {
	engine, err := NewSourceFencer()
	if err != nil {
		return false, err
	}
	var containers []struct {
		Names []string
		Ports []struct{ PublicPort int }
	}
	if err := engine.request(ctx, http.MethodGet, "/containers/json", nil, &containers); err != nil {
		return false, err
	}
	for _, container := range containers {
		if !slices.Contains(container.Names, "/coolify") {
			continue
		}
		for _, published := range container.Ports {
			if strconv.Itoa(published.PublicPort) == port {
				return true, nil
			}
		}
	}
	return false, nil
}

type APIError struct {
	Status    int
	Ambiguous bool
}

func (e *APIError) Error() string {
	if e.Ambiguous {
		return fmt.Sprintf("Coolify request outcome is unknown (HTTP %d); inspect the target before retrying", e.Status)
	}
	return fmt.Sprintf("Coolify request failed (HTTP %d); response withheld because it may contain secrets", e.Status)
}

func MutationAmbiguous(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Ambiguous
}

func (c *Client) request(ctx context.Context, method, path string, body, result any) error {
	var encoded []byte
	var err error
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+"/api/v1"+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	response, err := c.HTTPClient.Do(req)
	mutation := method != http.MethodGet
	if err != nil {
		return &APIError{Ambiguous: mutation}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &APIError{Status: response.StatusCode, Ambiguous: mutation && (response.StatusCode >= 500 || response.StatusCode == 408)}
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(result); err != nil {
		return &APIError{Status: response.StatusCode, Ambiguous: mutation}
	}
	return nil
}

type service struct {
	UUID          string `json:"uuid"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	EnvironmentID *int64 `json:"environment_id"`
	Status        string `json:"status"`
	Destination   struct {
		UUID   string `json:"uuid"`
		Server struct {
			UUID string `json:"uuid"`
		} `json:"server"`
	} `json:"destination"`
	Applications []struct {
		Name string `json:"name"`
		FQDN string `json:"fqdn"`
	} `json:"applications"`
	Databases []json.RawMessage `json:"databases"`
}

func ServiceName(runID, app string) string {
	digest := sha256.Sum256([]byte(runID + "\n" + app))
	return fmt.Sprintf("bort-%x", digest[:16])
}

func (c *Client) getService(ctx context.Context, id string) (service, error) {
	var s service
	if id == "" {
		return s, fmt.Errorf("Coolify service identity is missing; inspect the applied ledger")
	}
	err := c.request(ctx, http.MethodGet, "/services/"+url.PathEscape(id), nil, &s)
	if err == nil && s.UUID != id {
		err = fmt.Errorf("Coolify returned a different service identity")
	}
	return s, err
}

func (c *Client) verifyDestination(ctx context.Context, d Destination) (int64, error) {
	var environments []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := c.request(ctx, http.MethodGet, "/projects/"+url.PathEscape(d.ProjectUUID)+"/environments", nil, &environments); err != nil {
		return 0, err
	}
	var environmentID int64
	for _, e := range environments {
		if e.Name == d.EnvironmentName {
			environmentID = e.ID
		}
	}
	if environmentID == 0 {
		return 0, fmt.Errorf("Coolify environment does not belong to the selected project")
	}
	var server struct {
		UUID string `json:"uuid"`
		IP   string `json:"ip"`
	}
	if err := c.request(ctx, http.MethodGet, "/servers/"+url.PathEscape(d.ServerUUID), nil, &server); err != nil {
		return 0, err
	}
	if server.UUID != d.ServerUUID {
		return 0, fmt.Errorf("Coolify server identity is incomplete")
	}
	local := false
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return 0, err
	}
	for _, address := range addresses {
		ip, _, _ := net.ParseCIDR(address.String())
		if ip != nil && ip.Equal(net.ParseIP(server.IP)) && !ip.IsLoopback() {
			local = true
		}
	}
	if server.IP == "host.docker.internal" || server.IP == "127.0.0.1" || server.IP == "::1" {
		// This server entry deploys wherever the Coolify instance runs. A
		// loopback API URL alone does not place it here, because an SSH tunnel
		// to another host also listens on localhost.
		local, err = c.instanceRunsLocally(ctx)
		if err != nil {
			return 0, err
		}
		if !local {
			return 0, fmt.Errorf("selected Coolify server is Coolify's own host, but no Coolify container on this host publishes the port in BORT_COOLIFY_URL; reach the local instance through its published port (default http://localhost:8000); cross-host migration is not supported")
		}
	}
	if !local {
		return 0, fmt.Errorf("selected Coolify server is not the local source host; cross-host migration is not supported")
	}
	var destination struct {
		UUID       string `json:"uuid"`
		ServerUUID string `json:"server_uuid"`
		Type       string `json:"type"`
	}
	if err := c.request(ctx, http.MethodGet, "/destinations/"+url.PathEscape(d.DestinationUUID), nil, &destination); err != nil {
		return 0, err
	}
	if destination.UUID != d.DestinationUUID || destination.ServerUUID != d.ServerUUID || destination.Type != "standalone" {
		return 0, fmt.Errorf("Coolify destination must be a standalone destination on the selected server")
	}
	return environmentID, nil
}

func (c *Client) instanceRunsLocally(ctx context.Context) (bool, error) {
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return false, err
	}
	ip := net.ParseIP(base.Hostname())
	if c.PublishedLocally == nil || (base.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return false, nil
	}
	port := base.Port()
	if port == "" {
		port = "80"
		if base.Scheme == "https" {
			port = "443"
		}
	}
	return c.PublishedLocally(ctx, port)
}

func (c *Client) VerifyDestination(ctx context.Context, d Destination) error {
	_, err := c.verifyDestination(ctx, d)
	return err
}

func (c *Client) VerifyService(ctx context.Context, id, name string, d Destination) error {
	environmentID, err := c.verifyDestination(ctx, d)
	if err != nil {
		return err
	}
	s, err := c.getService(ctx, id)
	if err != nil {
		return err
	}
	if s.Name != name || s.Description != name || s.EnvironmentID == nil || *s.EnvironmentID != environmentID || s.Destination.UUID != d.DestinationUUID || s.Destination.Server.UUID != d.ServerUUID {
		return fmt.Errorf("Coolify service %s no longer matches this run's ownership or destination; token requires read:sensitive", id)
	}
	if len(s.Databases) != 0 || len(s.Applications) == 0 {
		return fmt.Errorf("Coolify service %s is not a stateless application", id)
	}
	return nil
}

func (c *Client) CreateService(ctx context.Context, d Destination, name string, compose []byte, domains []preparer.DomainResource) (dokploy.TargetIdentity, error) {
	urls := []map[string]string{}
	byService := map[string]string{}
	for _, domain := range domains {
		if domain.Host == "" || domain.ServiceName == "" || domain.Port == "" {
			return dokploy.TargetIdentity{}, fmt.Errorf("Coolify route requires a reviewed host, Compose service and container port")
		}
		host := domain.Host
		if !strings.Contains(host, "://") {
			host = "http://" + host
		}
		u, err := url.Parse(host)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return dokploy.TargetIdentity{}, fmt.Errorf("unsupported Coolify route host %q", domain.Host)
		}
		u.Host = net.JoinHostPort(u.Hostname(), domain.Port)
		if byService[domain.ServiceName] != "" {
			byService[domain.ServiceName] += ","
		}
		byService[domain.ServiceName] += u.String()
	}
	for service, urlsForService := range byService {
		urls = append(urls, map[string]string{"name": service, "url": urlsForService})
	}
	var result struct {
		UUID string `json:"uuid"`
	}
	err := c.request(ctx, http.MethodPost, "/services", map[string]any{
		"name": name, "description": name, "project_uuid": d.ProjectUUID, "environment_name": d.EnvironmentName,
		"server_uuid": d.ServerUUID, "destination_uuid": d.DestinationUUID, "instant_deploy": false,
		"connect_to_docker_network": false, "docker_compose_raw": base64.StdEncoding.EncodeToString(compose), "urls": urls,
	}, &result)
	if err != nil {
		return dokploy.TargetIdentity{}, err
	}
	if result.UUID == "" {
		return dokploy.TargetIdentity{}, &APIError{Status: 201, Ambiguous: true}
	}
	return dokploy.TargetIdentity{ProjectID: d.ProjectUUID, EnvironmentID: d.EnvironmentName, ComposeID: result.UUID, ComposeAppName: result.UUID}, nil
}

func (c *Client) StartService(ctx context.Context, id string) error {
	s, err := c.getService(ctx, id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(s.Status, "running:") {
		return nil
	}
	return c.request(ctx, http.MethodPost, "/services/"+url.PathEscape(id)+"/start", nil, nil)
}

func (c *Client) StopService(ctx context.Context, id string) error {
	s, err := c.getService(ctx, id)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(s.Status, "exited") && !strings.HasPrefix(s.Status, "stopped") {
		if err := c.request(ctx, http.MethodPost, "/services/"+url.PathEscape(id)+"/stop", map[string]any{"docker_cleanup": false}, nil); err != nil {
			return err
		}
	}
	return c.waitRuntime(ctx, s, false)
}

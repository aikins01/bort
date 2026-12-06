package coolify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aikins01/bort/internal/preparer"
)

func TestCreateServicePreservesComposeAndRouteProtocolWithoutDeploying(t *testing.T) {
	compose := []byte(`{"services":{"web":{"image":"traefik/whoami","environment":{"TOKEN":"literal$$value"}}}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/services" || r.Header.Get("Authorization") != "Bearer private-token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Name, Description string
			Compose           string `json:"docker_compose_raw"`
			InstantDeploy     bool   `json:"instant_deploy"`
			URLs              []struct{ Name, URL string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.StdEncoding.DecodeString(body.Compose)
		if err != nil || string(decoded) != string(compose) || body.InstantDeploy || body.Name != "owned-name" || body.Description != "owned-name" {
			t.Errorf("unexpected creation semantics: %#v, %v", body, err)
		}
		if len(body.URLs) != 1 || body.URLs[0].Name != "web" || body.URLs[0].URL != "https://secure.example:8087,http://plain.example:8087" {
			t.Errorf("route protocol or backend port lost: %#v", body.URLs)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"uuid":"target-uuid"}`))
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, Token: "private-token", HTTPClient: server.Client()}
	identity, err := client.CreateService(context.Background(), Destination{ProjectUUID: "project", EnvironmentName: "production"}, "owned-name", compose, []preparer.DomainResource{
		{Host: "https://secure.example", ServiceName: "web", Port: "8087"},
		{Host: "plain.example", ServiceName: "web", Port: "8087"},
	})
	if err != nil || identity.ComposeID != "target-uuid" || identity.ComposeAppName != "target-uuid" {
		t.Fatalf("identity=%+v err=%v", identity, err)
	}
}

func TestCreateServiceReportsUnknownOutcomesWithoutReplayingOrLeakingResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		ambiguous bool
	}{
		{"rejected", 422, `{"message":"secret-response"}`, false},
		{"server failure", 500, "secret-response", true},
		{"truncated success", 201, `{"uuid":`, true},
		{"missing identity", 201, `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, HTTPClient: server.Client()}
			_, err := client.CreateService(context.Background(), Destination{}, "owned-name", []byte("{}"), nil)
			if err == nil || MutationAmbiguous(err) != tc.ambiguous || calls != 1 || strings.Contains(err.Error(), "secret-response") {
				t.Fatalf("calls=%d err=%v ambiguous=%t", calls, err, MutationAmbiguous(err))
			}
		})
	}
}

func TestVerifyServiceUsesPublicServerIdentityAndRejectsForeignDestinations(t *testing.T) {
	for _, serverUUID := range []string{"local-server", "", "foreign-server"} {
		t.Run(serverUUID, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("verification mutated target")
				}
				switch r.URL.Path {
				case "/api/v1/projects/project/environments":
					_, _ = w.Write([]byte(`[{"id":2,"name":"production"}]`))
				case "/api/v1/servers/local-server":
					_, _ = w.Write([]byte(`{"uuid":"local-server","ip":"host.docker.internal"}`))
				case "/api/v1/destinations/destination":
					_, _ = w.Write([]byte(`{"uuid":"destination","type":"standalone","server_uuid":"local-server"}`))
				case "/api/v1/services/target":
					_, _ = w.Write([]byte(`{"uuid":"target","name":"owned","description":"owned","environment_id":2,"destination":{"uuid":"destination","server":{"uuid":"` + serverUUID + `"}},"applications":[{"name":"web"}],"databases":[]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, HTTPClient: server.Client(), PublishedLocally: func(context.Context, string) (bool, error) { return true, nil }}
			err := client.VerifyService(context.Background(), "target", "owned", Destination{ProjectUUID: "project", EnvironmentName: "production", ServerUUID: "local-server", DestinationUUID: "destination"})
			if (err == nil) != (serverUUID == "local-server") {
				t.Fatalf("server_uuid=%s err=%v", serverUUID, err)
			}
		})
	}
}

func TestVerifyDestinationRequiresLocalInstanceBehindLoopbackURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/project/environments":
			_, _ = w.Write([]byte(`[{"id":2,"name":"production"}]`))
		case "/api/v1/servers/local-server":
			_, _ = w.Write([]byte(`{"uuid":"local-server","ip":"host.docker.internal"}`))
		case "/api/v1/destinations/destination":
			_, _ = w.Write([]byte(`{"uuid":"destination","type":"standalone","server_uuid":"local-server"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(server.URL, "http://"), ":")
	destination := Destination{ProjectUUID: "project", EnvironmentName: "production", ServerUUID: "local-server", DestinationUUID: "destination"}
	for _, tc := range []struct {
		name      string
		published string
		accepted  bool
	}{
		{"local instance publishes the URL port", port, true},
		{"tunnel to another host", "", false},
		{"local instance publishes another port", "8000", port == "8000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			client := &Client{BaseURL: server.URL, HTTPClient: server.Client(), PublishedLocally: func(_ context.Context, port string) (bool, error) {
				asked = port
				return port == tc.published, nil
			}}
			err := client.VerifyDestination(context.Background(), destination)
			if asked != port || (err == nil) != tc.accepted {
				t.Fatalf("asked port %q, err=%v", asked, err)
			}
		})
	}
}

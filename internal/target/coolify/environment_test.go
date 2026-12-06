package coolify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aikins01/bort/internal/preparer"
)

func TestVerifyEnvironmentChecksResolvedAndDeployedValues(t *testing.T) {
	for _, tc := range []struct {
		name, variable string
		source, target []string
	}{
		{name: "matching"},
		{name: "source dollar expansion", variable: "TOKEN", source: []string{"TOKEN=expanded-secret"}},
		{name: "explicit image default override", variable: "HOME", source: []string{"HOME=/root"}},
		{name: "target drift", variable: "TOKEN", target: []string{"TOKEN=deployed-secret"}},
		{name: "empty differs from missing", variable: "EMPTY", target: []string{"EMPTY"}},
		{name: "unknown Coolify prefix", variable: "COOLIFY_UNKNOWN", target: []string{"COOLIFY_UNKNOWN=private"}},
		{name: "unknown service prefix", variable: "SERVICE_NAME_OTHER", target: []string{"SERVICE_NAME_OTHER=private"}},
		{name: "image default overridden", variable: "PATH", target: []string{"PATH=/different"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := []string{"TOKEN=literal$5${NOT_EXPANDED}", "MULTI=first\nsecond $line", "HOME=/reviewed", "EMPTY=", "PATH=/bin"}
			container := func(changes []string) environmentContainer {
				c := environmentContainer{Image: "sha256:image"}
				c.Config.Labels = map[string]string{"com.docker.compose.service": "web", "com.docker.compose.project": "target"}
				c.State.Running = true
				values := environmentMap(base)
				for _, entry := range changes {
					key, value, found := strings.Cut(entry, "=")
					if found {
						values[key] = value
					} else {
						delete(values, key)
					}
				}
				for key, value := range values {
					c.Config.Env = append(c.Config.Env, key+"="+value)
				}
				return c
			}
			source, target := container(tc.source), container(tc.target)
			target.Config.Env = append(target.Config.Env, "COOLIFY_RESOURCE_UUID=target", "SERVICE_NAME_WEB=web")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("environment verification mutated Docker")
					return
				}
				switch strings.TrimPrefix(r.URL.Path, "/v1.47") {
				case "/containers/source/json":
					json.NewEncoder(w).Encode(source)
				case "/containers/target-container/json":
					json.NewEncoder(w).Encode(target)
				case "/containers/json":
					w.Write([]byte(`[{"Id":"target-container"}]`))
				case "/images/sha256:image/json":
					w.Write([]byte(`{"Config":{"Env":["PATH=/bin","HOME=/root"]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			engine := &SourceFencer{client: server.Client(), baseURL: server.URL}
			app := preparer.AppPlan{Name: "app", Resources: preparer.ResourceSpecs{SourceServices: []preparer.SourceServiceRef{{ServiceName: "web", ContainerID: "source"}}}}
			rendered := []byte(`{"services":{"web":{"environment":{"TOKEN":"literal$$5$${NOT_EXPANDED}","MULTI":"first\nsecond $$line","HOME":"/reviewed","EMPTY":""}}}}`)
			for _, destination := range []string{"", "target"} {
				excluded, err := engine.VerifyEnvironment(context.Background(), app, rendered, destination, true)
				wantMismatch := tc.variable != "" && (len(tc.source) > 0 || destination != "")
				if errors.Is(err, ErrEnvironmentMismatch) != wantMismatch || (!wantMismatch && err != nil) {
					t.Fatalf("target=%q err=%v", destination, err)
				}
				if wantMismatch {
					if !strings.Contains(err.Error(), "service web variable "+tc.variable) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/root") {
						t.Fatalf("unsafe mismatch diagnostic: %v", err)
					}
				} else if !strings.Contains(strings.Join(excluded, ","), "web:PATH (image default)") || !strings.Contains(strings.Join(excluded, ","), "web:SERVICE_NAME_WEB (Coolify injection)") {
					t.Fatalf("exclusions not explicit: %v", excluded)
				}
			}
		})
	}
}

package coolify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fenceEngine struct {
	t          *testing.T
	fencer     *SourceFencer
	controller swarmService
	taskState  string
	posts      int
}

func newFenceEngine(t *testing.T) *fenceEngine {
	t.Helper()
	e := &fenceEngine{t: t, taskState: "shutdown"}
	e.controller.ID, e.controller.Version.Index = "controller-id", 17
	e.controller.Spec = map[string]json.RawMessage{
		"Name":         json.RawMessage(`"dokploy"`),
		"Mode":         json.RawMessage(`{"Replicated":{"Replicas":2}}`),
		"TaskTemplate": json.RawMessage(`{"ContainerSpec":{"Image":"dokploy/dokploy:v0.30.10@sha256:417cb052bed87c95ab43276888329da261f360c043bb81cd4afd7a2df66c4be7","Env":["TOKEN=private-controller-value"]}}`),
	}
	s := httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(s.Close)
	e.fencer = &SourceFencer{client: s.Client(), baseURL: s.URL}
	return e
}

func (e *fenceEngine) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1.47")
	if r.Method != http.MethodGet {
		e.posts++
	}
	var out any
	switch path {
	case "/services/dokploy", "/services/controller-id":
		out = e.controller
	case "/tasks":
		out = []any{map[string]any{"ServiceID": "controller-id", "Status": map[string]any{"State": e.taskState}}}
	case "/containers/json":
		out = []any{}
	default:
		e.t.Errorf("unexpected request %s %s", r.Method, path)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func TestRequireOperatorPausedController(t *testing.T) {
	e := newFenceEngine(t)
	ctx := context.Background()
	if err := e.fencer.RequirePausedController(ctx); err == nil {
		t.Fatal("running desired controller accepted")
	}
	e.controller.Spec["Mode"] = json.RawMessage(`{"Replicated":{"Replicas":0}}`)
	e.taskState = "running"
	if err := e.fencer.RequirePausedController(ctx); !errors.Is(err, ErrControllerDraining) {
		t.Fatalf("undrained task accepted: %v", err)
	}
	e.taskState = "shutdown"
	if err := e.fencer.RequirePausedController(ctx); err != nil {
		t.Fatal(err)
	}
	if e.posts != 0 {
		t.Fatal("verification mutated operator-owned controller")
	}
}

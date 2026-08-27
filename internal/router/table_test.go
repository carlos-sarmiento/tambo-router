package router

import (
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestBuildSnapshotFromDockerLabels(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "/vllm-qwen", Labels: map[string]string{LabelEnabled: "true", LabelModel: "qwen3-32b", LabelPort: "8000"}}})
	route, ok := snapshot.Routes["qwen3-32b"]
	if !ok {
		t.Fatalf("expected route")
	}
	if route.Container != "vllm-qwen" || route.URLString != "http://vllm-qwen:8000" {
		t.Fatalf("unexpected route: %#v", route)
	}
	if len(snapshot.Warnings) != 0 || len(snapshot.Conflicts) != 0 {
		t.Fatalf("unexpected warnings/conflicts: %#v %#v", snapshot.Warnings, snapshot.Conflicts)
	}
}

func TestBuildSnapshotRegistersCommaSeparatedAliases(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{
		Name: "/vllm-qwen",
		Labels: map[string]string{
			LabelEnabled: "true",
			LabelModel:   "qwen3-32b",
			LabelAliases: "qwen, openai/gpt-5, ,qwen,qwen3-32b",
			LabelPort:    "8000",
		},
	}})

	for _, model := range []string{"qwen3-32b", "qwen", "tambo/qwen", "openai/gpt-5", "tambo/openai/gpt-5"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("expected route for %q", model)
		}
		if route.Model != model || route.TargetModel != "qwen3-32b" || route.Container != "vllm-qwen" || route.URLString != "http://vllm-qwen:8000" {
			t.Fatalf("unexpected route for %q: %#v", model, route)
		}
	}
	if len(snapshot.Routes) != 5 {
		t.Fatalf("expected canonical model and raw/prefixed routes for two unique aliases, got %#v", snapshot.Routes)
	}
	if len(snapshot.Warnings) != 0 || len(snapshot.Conflicts) != 0 {
		t.Fatalf("unexpected warnings/conflicts: %#v %#v", snapshot.Warnings, snapshot.Conflicts)
	}
}

func TestBuildSnapshotRegistersOptionalRequestFilters(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{
		Name: "/vllm-qwen",
		Labels: map[string]string{
			LabelEnabled:     "true",
			LabelModel:       "qwen3-32b",
			LabelAliases:     "qwen",
			LabelPort:        "8000",
			LabelDropHeaders: " x-secret, X-Trace-ID, x-secret, ,",
			LabelDropJSON:    " metadata.secret, $.messages[*].internal, metadata.secret, ,",
		},
	}})

	for _, model := range []string{"qwen3-32b", "qwen", "tambo/qwen"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("expected route for %q", model)
		}
		if got, want := strings.Join(route.DropHeaders, ","), "X-Secret,X-Trace-Id"; got != want {
			t.Fatalf("drop headers for %q = %q want %q", model, got, want)
		}
		if got, want := strings.Join(route.DropJSON, ","), "metadata.secret,$.messages[*].internal"; got != want {
			t.Fatalf("drop JSON paths for %q = %q want %q", model, got, want)
		}
	}
}

func TestBuildSnapshotRequestFiltersAreOptional(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: map[string]string{LabelEnabled: "true", LabelModel: "m", LabelPort: "8000"}}})
	route := snapshot.Routes["m"]
	if len(route.DropHeaders) != 0 || len(route.DropJSON) != 0 {
		t.Fatalf("unexpected request filters: %#v", route)
	}
}

func TestBuildSnapshotRejectsInvalidRequestFilterConfiguration(t *testing.T) {
	tests := []map[string]string{
		{LabelDropHeaders: "valid,not a header"},
		{LabelDropJSON: "valid.path,$..recursive"},
	}
	for _, extra := range tests {
		labels := map[string]string{LabelEnabled: "true", LabelModel: "m", LabelPort: "8000"}
		for key, value := range extra {
			labels[key] = value
		}
		snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: labels}})
		if len(snapshot.Routes) != 0 || len(snapshot.Warnings) != 1 {
			t.Fatalf("invalid filter should make route unavailable with a warning: %#v", snapshot)
		}
	}
}

func TestBuildSnapshotInvalidLabelsIgnoredWithWarnings(t *testing.T) {
	snapshot := BuildSnapshot([]Container{
		{Name: "disabled", Labels: map[string]string{LabelEnabled: "false", LabelModel: "ignored", LabelPort: "8000"}},
		{Name: "missing-model", Labels: map[string]string{LabelEnabled: "true", LabelPort: "8000"}},
		{Name: "bad-port", Labels: map[string]string{LabelEnabled: "true", LabelModel: "bad", LabelPort: "not-a-port"}},
	})
	if len(snapshot.Routes) != 0 {
		t.Fatalf("expected no routes, got %#v", snapshot.Routes)
	}
	if len(snapshot.Warnings) != 2 {
		t.Fatalf("expected two warnings, got %#v", snapshot.Warnings)
	}
}

func TestDuplicateModelConflictUnroutable(t *testing.T) {
	snapshot := BuildSnapshot([]Container{
		{Name: "a", Labels: map[string]string{LabelEnabled: "true", LabelModel: "m", LabelPort: "8000"}},
		{Name: "b", Labels: map[string]string{LabelEnabled: "true", LabelModel: "m", LabelPort: "8001"}},
	})
	if _, ok := snapshot.Routes["m"]; ok {
		t.Fatalf("duplicate model should not be routable")
	}
	conflict, ok := snapshot.Conflicts["m"]
	if !ok || len(conflict.Routes) != 2 {
		t.Fatalf("expected conflict with two routes, got %#v", snapshot.Conflicts)
	}

	store := NewStore()
	store.Store(snapshot)
	route, ok := store.Lookup("m")
	if !ok || !route.Conflict {
		t.Fatalf("expected conflict lookup, got %#v ok=%v", route, ok)
	}
}

func TestAliasCollisionWithAnotherModelIsUnroutable(t *testing.T) {
	snapshot := BuildSnapshot([]Container{
		{Name: "a", Labels: map[string]string{LabelEnabled: "true", LabelModel: "model-a", LabelAliases: "shared", LabelPort: "8000"}},
		{Name: "b", Labels: map[string]string{LabelEnabled: "true", LabelModel: "shared", LabelPort: "8001"}},
	})

	if _, ok := snapshot.Routes["shared"]; ok {
		t.Fatalf("conflicting alias should not be routable")
	}
	if _, ok := snapshot.Routes["model-a"]; !ok {
		t.Fatalf("non-conflicting canonical model should remain routable")
	}
	conflict, ok := snapshot.Conflicts["shared"]
	if !ok || len(conflict.Routes) != 2 {
		t.Fatalf("expected alias conflict with two routes, got %#v", snapshot.Conflicts)
	}
}

func TestPrefixedAliasCollisionWithAnotherModelIsUnroutable(t *testing.T) {
	snapshot := BuildSnapshot([]Container{
		{Name: "a", Labels: map[string]string{LabelEnabled: "true", LabelModel: "model-a", LabelAliases: "openai/gpt-5", LabelPort: "8000"}},
		{Name: "b", Labels: map[string]string{LabelEnabled: "true", LabelModel: "tambo/openai/gpt-5", LabelPort: "8001"}},
	})

	if _, ok := snapshot.Routes["tambo/openai/gpt-5"]; ok {
		t.Fatalf("conflicting prefixed alias should not be routable")
	}
	if _, ok := snapshot.Routes["openai/gpt-5"]; !ok {
		t.Fatalf("raw alias should remain routable")
	}
	conflict, ok := snapshot.Conflicts["tambo/openai/gpt-5"]
	if !ok || len(conflict.Routes) != 2 {
		t.Fatalf("expected prefixed alias conflict with two routes, got %#v", snapshot.Conflicts)
	}
}

func TestHotReloadStoreSwapsSafely(t *testing.T) {
	store := NewStore()
	first := BuildSnapshot([]Container{{Name: "a", Labels: map[string]string{LabelEnabled: "true", LabelModel: "a", LabelPort: "8000"}}})
	store.Store(first)
	if _, ok := store.Lookup("a"); !ok {
		t.Fatalf("expected initial route")
	}

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			model := "m" + strconv.Itoa(i)
			s := BuildSnapshot([]Container{{Name: "c" + strconv.Itoa(i), Labels: map[string]string{LabelEnabled: "true", LabelModel: model, LabelPort: "8000"}}})
			store.Store(s)
			_, _ = store.Lookup(model)
		}(i)
	}
	wg.Wait()

	final := BuildSnapshot([]Container{{Name: "b", Labels: map[string]string{LabelEnabled: "true", LabelModel: "b", LabelPort: "9000"}}})
	store.Store(final)
	if _, ok := store.Lookup("a"); ok {
		t.Fatalf("old route should be gone")
	}
	if route, ok := store.Lookup("b"); !ok || route.URLString != "http://b:9000" {
		t.Fatalf("expected new route, got %#v ok=%v", route, ok)
	}
}

package docker

import (
	"context"
	"log/slog"
	"strings"
	"time"

	dockerevents "github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"

	"github.com/carlos-sarmiento/tambo-router/internal/router"
)

type EventClient interface {
	Events(ctx context.Context, options dockerevents.ListOptions) (<-chan dockerevents.Message, <-chan error)
}

type Manager struct {
	Scanner        Scanner
	Events         EventClient
	Store          *router.Store
	ResyncInterval time.Duration
	Logger         *slog.Logger
}

func (m Manager) Run(ctx context.Context) {
	m.rebuild(ctx, "startup")

	interval := m.ResyncInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	eventCh, errCh := m.eventStream(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.rebuild(ctx, "periodic_resync")
		case event, ok := <-eventCh:
			if !ok {
				m.waitBeforeReconnect(ctx)
				eventCh, errCh = m.eventStream(ctx)
				continue
			}
			action := string(event.Action)
			if relevantAction(action) {
				m.rebuild(ctx, "docker_event:"+action)
			}
		case err, ok := <-errCh:
			if ok && err != nil {
				m.log().Warn("docker event stream error", "error", err)
			}
			m.waitBeforeReconnect(ctx)
			eventCh, errCh = m.eventStream(ctx)
		}
	}
}

func (m Manager) rebuild(ctx context.Context, reason string) {
	if m.Scanner == nil || m.Store == nil {
		return
	}
	snapshot, err := m.Scanner.Scan(ctx)
	if err != nil {
		m.log().Warn("route table rebuild failed", "reason", reason, "error", err)
		return
	}
	m.Store.Store(snapshot)
	m.log().Info("route table swapped", "reason", reason, "routes", len(snapshot.Routes), "conflicts", len(snapshot.Conflicts))
}

func (m Manager) eventStream(ctx context.Context) (<-chan dockerevents.Message, <-chan error) {
	if m.Events == nil {
		return nil, nil
	}
	args := filters.NewArgs(filters.Arg("type", "container"))
	return m.Events.Events(ctx, dockerevents.ListOptions{Filters: args})
}

func relevantAction(action string) bool {
	if action == "start" || action == "stop" || action == "die" || action == "destroy" {
		return true
	}
	return strings.HasPrefix(action, "health_status")
}

func (m Manager) waitBeforeReconnect(ctx context.Context) {
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
	}
}

func (m Manager) log() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

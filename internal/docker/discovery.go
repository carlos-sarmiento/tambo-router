package docker

import (
	"context"
	"log/slog"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"

	"github.com/carlos-sarmiento/tambo-router/internal/router"
)

type Scanner interface {
	Scan(ctx context.Context) (router.Snapshot, error)
}

type Client struct {
	docker *client.Client
	logger *slog.Logger
}

func NewClient(socketPath string, logger *slog.Logger) (*Client, error) {
	host := socketPath
	if !strings.Contains(host, "://") {
		host = "unix://" + host
	}
	cli, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{docker: cli, logger: logger}, nil
}

func (c *Client) Docker() *client.Client {
	return c.docker
}

func (c *Client) Scan(ctx context.Context) (router.Snapshot, error) {
	containers, err := c.docker.ContainerList(ctx, container.ListOptions{All: false, Filters: filters.NewArgs(filters.Arg("status", "running"))})
	if err != nil {
		return router.EmptySnapshot(), err
	}

	input := make([]router.Container, 0, len(containers))
	for _, item := range containers {
		input = append(input, router.Container{
			ID:     item.ID,
			Name:   firstContainerName(item.Names),
			Labels: item.Labels,
			State:  item.State,
		})
	}
	snapshot := router.BuildSnapshot(input)
	if c.logger != nil {
		c.logger.Info("rebuilt route table", "routes", len(snapshot.Routes), "conflicts", len(snapshot.Conflicts), "warnings", len(snapshot.Warnings))
		for _, warning := range snapshot.Warnings {
			c.logger.Warn("invalid docker label configuration", "container", warning.Container, "message", warning.Message)
		}
		for _, route := range snapshot.Routes {
			c.logger.Info("discovered model route", "model", route.Model, "container", route.Container, "url", route.URLString)
		}
	}
	return snapshot, nil
}

func firstContainerName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

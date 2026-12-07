// Package dockerutil holds small Docker helpers shared by the runner,
// scaler, and metrics packages.
package dockerutil

import (
	"fmt"

	"github.com/moby/moby/client"
)

// NewClient creates a Docker client from the environment — the one
// construction every component uses. API version negotiation is the moby
// client's default.
func NewClient() (*client.Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("creating Docker client: %w", err)
	}
	return cli, nil
}

// ShortID safely truncates a container ID to 12 characters for logging.
func ShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

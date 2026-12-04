package docker

import (
	"context"
	"log"
	"time"

	"github.com/fanuelsen/repull/internal/engine"
)

// NewClient creates a new Docker Engine API client using environment variables.
// Respects DOCKER_HOST for remote Docker daemons.
func NewClient() (*engine.Client, error) {
	cli, err := engine.NewFromEnv()
	if err != nil {
		return nil, err
	}

	// Verify connection with a timeout to avoid blocking indefinitely
	// on an unresponsive Docker daemon.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		cli.Close()
		return nil, err
	}
	log.Printf("[INFO] Docker API version %s", cli.APIVersion())

	return cli, nil
}

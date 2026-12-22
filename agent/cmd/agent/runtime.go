package main

import (
	"context"

	"droidmux/agent/internal/c2client"
	"droidmux/internal/tunnel"
)

// runAgentAndTunnel runs the C2 agent and optional in-process tunnel client
// under one lifecycle: a fatal error from either cancels both so the
// supervisor restarts the whole process.
func runAgentAndTunnel(ctx context.Context, client *c2client.Client, tunnelClient *tunnel.Client) error {
	if tunnelClient == nil {
		return client.Run(ctx)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 2)
	go func() { errCh <- client.Run(runCtx) }()
	go func() { errCh <- tunnelClient.Run(runCtx) }()
	var firstErr error
	for i := 0; i < 2; i++ {
		err := <-errCh
		if firstErr == nil && err != nil && runCtx.Err() == nil {
			firstErr = err
			cancel()
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

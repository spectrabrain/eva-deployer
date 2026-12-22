package main

import (
	"context"
	"fmt"
	"time"

	"eva-deployer/tools/eva/internal/plan"
	"eva-deployer/tools/eva/internal/remote"
)

var checkLocalHarborReady = remote.EnsureLocalHarborReady

func requireLocalHarborForStep(document plan.Document, component string) error {
	if document.RepositoryMode != "local_repository" || document.ExecutionMode == "remote_targets" || document.GPUPreflightOnly {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := checkLocalHarborReady(ctx, document.Repository); err != nil {
		return fmt.Errorf("Local Harbor readiness before %s: %w", component, err)
	}
	return nil
}

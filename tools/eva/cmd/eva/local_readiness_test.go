package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"eva-deployer/tools/eva/internal/plan"
)

func TestLocalInstallChecksHarborWithoutRepreparing(t *testing.T) {
	old := checkLocalHarborReady
	t.Cleanup(func() { checkLocalHarborReady = old })
	calls := 0
	checkLocalHarborReady = func(_ context.Context, registry string) error {
		calls++
		if registry != "192.0.2.10:32080" {
			t.Fatal("wrong registry")
		}
		return errors.New("original logger not ready")
	}
	for _, mode := range []string{"online_repository", "remote_repository", "local_repository"} {
		doc := plan.Document{RepositoryMode: mode, Repository: "192.0.2.10:32080"}
		err := requireLocalHarborForStep(doc, "infra")
		if mode == "local_repository" {
			if err == nil || !strings.Contains(err.Error(), "before infra") {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		doc.GPUPreflightOnly = true
		if err := requireLocalHarborForStep(doc, "gpu"); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("unexpected probes: %d", calls)
	}
}

package remote

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEnsureLocalHarborReady(t *testing.T) {
	for _, name := range []string{"healthy", "recovered", "unavailable", "recovery failed", "unhealthy after recovery"} {
		t.Run(name, func(t *testing.T) {
			probes, recoveries := 0, 0
			service := BootstrapService{
				DetectExistingHarbor: func(_ context.Context, registry, protocol string) (string, bool, error) {
					if registry != "192.0.2.20:32080" || protocol != "" {
						t.Fatalf("unexpected endpoint: %s %s", registry, protocol)
					}
					probes++
					return "http", name == "healthy" || (name == "recovered" && probes == 2), nil
				},
				RecoverLocalHarbor: func(context.Context, string, string) (bool, error) {
					recoveries++
					if name == "recovery failed" {
						return false, errors.New("verified recovery failed")
					}
					return name == "recovered" || name == "unhealthy after recovery", nil
				},
				ProbeManagedHarbor: func(context.Context, HarborReceipt, time.Duration) error { return nil },
				// These must never be reached by installation-time readiness.
				EnsureDocker:  func(context.Context) error { t.Fatal("installed Docker"); return nil },
				EnsureRuntime: func(context.Context) error { t.Fatal("installed Runtime"); return nil },
				EnsureHarbor: func(context.Context, string, string, bool) (HarborReceipt, error) {
					t.Fatal("replaced Harbor")
					return HarborReceipt{}, nil
				},
			}
			err := service.ensureLocalHarborReady(context.Background(), "192.0.2.20:32080")
			wantSuccess := name == "healthy" || name == "recovered"
			if (err == nil) != wantSuccess {
				t.Fatalf("readiness error=%v", err)
			}
			if name == "healthy" && recoveries != 0 {
				t.Fatal("healthy Harbor was restarted")
			}
			if name == "recovered" && (probes != 2 || recoveries != 1) {
				t.Fatalf("recovery was not revalidated: probes=%d recoveries=%d", probes, recoveries)
			}
			if name == "recovery failed" && !strings.Contains(err.Error(), "verified recovery failed") {
				t.Fatal(err)
			}
		})
	}
}

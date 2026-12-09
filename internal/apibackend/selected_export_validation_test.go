package apibackend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/strio-dev/coopr"
	"github.com/strio-dev/coopr/api"
)

func TestFileExportValidationPreservesRequestedDestinations(t *testing.T) {
	for _, scenario := range []string{"unknown-state", "overlapping"} {
		t.Run(scenario, func(t *testing.T) {
			r := request(t)
			root := filepath.Dir(r.Options.ContextDir)
			parent := filepath.Join(root, "reports")
			if err := os.Mkdir(parent, 0700); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(root, "reports-alias")
			if err := os.Symlink(parent, alias); err != nil {
				t.Fatal(err)
			}
			r.Options.Output.Exports = []api.FileExport{{Source: "/report", Destination: filepath.Join(alias, "report")}}
			if scenario == "overlapping" {
				r.Options.Output.Exports = append(r.Options.Output.Exports, api.FileExport{Source: "/second", Destination: filepath.Join(parent, "report")})
			} else {
				r.Options.Output.Exports[0].State = "missing"
			}
			requested := slices.Clone(r.Options.Output.Exports)
			_, err := Execute(t.Context(), r, nil, nil)
			var failure *api.Error
			if !errors.As(err, &failure) || failure.Code != "invalid_request" {
				t.Fatalf("validation for %s destinations = %v, want invalid_request", scenario, err)
			}
			if !slices.Equal(r.Options.Output.Exports, requested) {
				t.Fatalf("validation changed selected exports: got %+v, want %+v", r.Options.Output.Exports, requested)
			}
		})
	}
}

func TestUnknownFileExportStateIsInvalidRequest(t *testing.T) {
	r := request(t)
	destination := filepath.Join(filepath.Dir(r.Options.ContextDir), "report")
	r.Options.Output.Exports = []api.FileExport{{State: "missing", Source: "/report", Destination: destination}}

	_, err := Execute(context.Background(), r, nil, nil)
	var failure *api.Error
	if !errors.As(err, &failure) || failure.Code != "invalid_request" {
		t.Fatalf("unknown export state error = %v, want invalid_request", err)
	}
	if !strings.Contains(failure.Message, `file export selects unknown state "missing"`) {
		t.Fatalf("unknown export state diagnostic = %q", failure.Message)
	}
	for _, path := range []string{r.Options.Store.RunRoot, r.Options.Store.GraphRoot, r.Options.Output.OCI, destination} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid selector mutated %s: %v", path, err)
		}
	}
}

func TestFileExportStateValidationAcceptsKnownAndDefaultStates(t *testing.T) {
	for _, selector := range []string{"", "result", "diagnostics"} {
		t.Run(selector, func(t *testing.T) {
			r := request(t)
			r.Program.States = append(r.Program.States, api.State{ID: "diagnostics", From: api.Source{Image: "scratch"}})
			r.Options.Output.Exports = []api.FileExport{{State: selector, Source: "/report", Destination: filepath.Join(filepath.Dir(r.Options.ContextDir), "report")}}
			if err := validate(r); err != nil {
				t.Fatalf("valid export selector %q rejected: %v", selector, err)
			}
		})
	}
}

func TestAliasedFileExportDestinationsAreInvalidRequest(t *testing.T) {
	r := request(t)
	root := filepath.Dir(r.Options.ContextDir)
	parent := filepath.Join(root, "reports")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "reports-alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	r.Options.Output.Exports = []api.FileExport{
		{Source: "/first", Destination: filepath.Join(parent, "report")},
		{Source: "/second", Destination: filepath.Join(alias, "report")},
	}

	_, err := Execute(context.Background(), r, nil, nil)
	var failure *api.Error
	if !errors.As(err, &failure) || failure.Code != "invalid_request" {
		t.Fatalf("aliased export destinations error = %v, want invalid_request", err)
	}
	if !strings.Contains(failure.Message, "destinations overlap") {
		t.Fatalf("aliased export destinations diagnostic = %q", failure.Message)
	}
	for _, path := range []string{r.Options.Store.RunRoot, r.Options.Store.GraphRoot, r.Options.Output.OCI, filepath.Join(parent, "report")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid destinations mutated %s: %v", path, err)
		}
	}
}

// Both public entry points reject contradictory cache contracts before opening
// native stores, including when a registry destination is otherwise valid.
func TestRequiredCacheHitConflictsAgreeAcrossPublicEntryPoints(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cache api.Cache
	}{
		{"disabled cache", api.Cache{RequireHit: true, NoCache: true}},
		{"registry write", api.Cache{RequireHit: true, RegistryTo: []string{"example.invalid/cache"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request(t)
			r.Options.Cache = tc.cache
			p, err := program(*r.Program)
			if err != nil {
				t.Fatal(err)
			}
			_, directErr := coopr.Execute(t.Context(), p, coopr.Options{
				Store: coopr.StoreOptions(r.Options.Store), Cache: coopr.CacheOptions(tc.cache),
			})
			_, serviceErr := Execute(t.Context(), r, nil, nil)
			var failure *api.Error
			const want = "requireHit needs an image build with caching enabled and no registry cache writes"
			if directErr == nil || directErr.Error() != want || !errors.As(serviceErr, &failure) || failure.Code != "invalid_request" || failure.Message != want {
				t.Fatalf("direct=%v service=%v", directErr, serviceErr)
			}
			for _, path := range []string{r.Options.Store.RunRoot, r.Options.Store.GraphRoot} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid cache request mutated %s: %v", path, err)
				}
			}
		})
	}
}

func TestFileExportParentDestinationRejectedByPublicEntryPoints(t *testing.T) {
	for _, suffix := range []string{"reports/../report", "reports/..", "../report"} {
		t.Run(suffix, func(t *testing.T) {
			r := request(t)
			root := filepath.Dir(r.Options.ContextDir)
			// Preserve the submitted components: filepath.Join would clean them.
			destination := root + "/" + suffix
			r.Options.Output.Exports = []api.FileExport{{Source: "/report", Destination: destination}}
			requested := slices.Clone(r.Options.Output.Exports)
			p, err := program(*r.Program)
			if err != nil {
				t.Fatal(err)
			}
			_, directErr := coopr.Execute(t.Context(), p, coopr.Options{
				ContextDir: r.Options.ContextDir, Store: coopr.StoreOptions(r.Options.Store),
				Output: coopr.Output{Exports: requested},
			})
			_, serviceErr := Execute(t.Context(), r, nil, nil)
			var failure *api.Error
			const want = "export 0 destination must not contain parent components"
			if directErr == nil || directErr.Error() != want || !errors.As(serviceErr, &failure) || failure.Code != "invalid_request" || failure.Message != want {
				t.Fatalf("direct=%v service=%v", directErr, serviceErr)
			}
			if !slices.Equal(r.Options.Output.Exports, requested) {
				t.Fatalf("validation changed caller destinations: got %+v, want %+v", r.Options.Output.Exports, requested)
			}
			for _, path := range []string{r.Options.Store.RunRoot, r.Options.Store.GraphRoot, filepath.Join(root, "report")} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid destination mutated %s: %v", path, err)
				}
			}
		})
	}
}

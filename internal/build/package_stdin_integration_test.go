package build

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/coopr/internal/buildah"
	"github.com/strio-dev/coopr/internal/oci"
)

func TestBuildComponentStreamStdinDoesNotReuseOrPublishPackageCache(t *testing.T) {
	if testing.Short() {
		t.Skip("requires native component builds")
	}
	root := t.TempDir()
	context := filepath.Join(root, "context")
	if err := os.Mkdir(context, 0700); err != nil {
		t.Fatal(err)
	}
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(busybox)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(context, "busybox"), binary, 0700); err != nil {
		t.Fatal(err)
	}
	definition := filepath.Join(context, "component.coopr")
	if err := os.WriteFile(definition, []byte(`package as="payload" {
    copy "busybox" "/bin/busybox" chmod="0755"
    copy "busybox" "/bin/sh" chmod="0755"
    run "/bin/busybox cat > /artifact" network="none"
}
extend { copy "/artifact" "/artifact" from="payload" }
`), 0600); err != nil {
		t.Fatal(err)
	}
	controls, err := buildah.ParseRunControls(buildah.RunControlInput{Isolation: "rootless", Runtime: "crun", HTTPProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	platform := v1.Platform{OS: "linux", Architecture: runtime.GOARCH}
	storeDir := filepath.Join(root, "components")
	resolver, err := oci.NewResolver(oci.Options{ComponentStoreDir: storeDir})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, input                        string
		stream, noCache, wantHit, readOnly bool
	}{
		{"first", "first\n", true, false, false, false},
		{"second", "second\n", true, false, false, false},
		{"uncached", "uncached\n", true, true, false, false},
		{"ordinary", "", false, false, false, false},
		{"ordinary-warm", "", false, false, true, false},
		{"stream-after-ordinary", "third\n", true, false, false, false},
		{"absent-read-only", "", false, false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdin io.Reader
			if test.stream {
				stdin = strings.NewReader(test.input)
			}
			var mu sync.Mutex
			packageHit := false
			options := ComponentOptions{
				File: definition, Context: context, Platform: platform.OS + "/" + platform.Architecture,
				StoreDir: storeDir, BuildStore: nativeBuildTestStore(filepath.Join(root, "store")),
				RunStdin: stdin, NoCache: test.noCache, RunControls: controls,
				CacheLocalDir: filepath.Join(root, "cache"), Stdout: io.Discard, Stderr: io.Discard,
				Progress: func(event buildah.OperationProgress) {
					mu.Lock()
					defer mu.Unlock()
					packageHit = packageHit || event.Instruction == "package" && event.Cache == "hit"
				},
			}
			absent := filepath.Join(root, "absent-read-source")
			if test.readOnly {
				options.CacheLocalDir = ""
				options.CacheFrom = []buildah.CacheSpec{{Transport: "oci-layout", Reference: absent}}
			}
			reference, err := BuildComponent(t.Context(), options)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			hit := packageHit
			mu.Unlock()
			if hit != test.wantHit {
				t.Fatalf("package cache hit=%v, want %v", hit, test.wantHit)
			}
			resolved, err := resolver.Resolve(t.Context(), reference, platform, oci.Component)
			if err != nil || resolved.Component == nil || len(resolved.Component.Packages) != 1 {
				t.Fatalf("resolve built component: %+v, %v", resolved, err)
			}
			archive := filepath.Join(t.TempDir(), "package.tar")
			if err := resolver.Download(t.Context(), resolved, resolved.Component.Packages[0].Descriptor, archive); err != nil {
				t.Fatal(err)
			}
			if got := packageArtifact(t, archive); got != test.input {
				t.Fatalf("package bytes=%q, want %q", got, test.input)
			}
			if test.readOnly {
				if _, err := os.Lstat(absent); !os.IsNotExist(err) {
					t.Fatalf("read-only cache source initialized: %v", err)
				}
			}
		})
	}
}

package buildah

import (
	"testing"

	digest "github.com/opencontainers/go-digest"
)

func TestInstructionGraphSeparatesBackendSemantics(t *testing.T) {
	key := digest.FromString("same operation and logical parents")
	type backend struct {
		modules, driver, runtime, format string
		options                          []string
	}
	baseline := backend{modules: "storage@1/image@1", driver: "vfs", runtime: "crun-v1", format: "oci"}
	derive := func(value backend) digest.Digest {
		t.Helper()
		namespace, err := componentCacheExecutorSemantics("buildah-v1", value.modules, "rootless", value.driver, value.options, value.runtime, value.format)
		if err != nil {
			t.Fatal(err)
		}
		return instructionGraphNamespacedKey(key, namespace)
	}
	want := derive(baseline)
	if derive(baseline) != want {
		t.Fatal("backend namespace is unstable")
	}
	for _, change := range []struct {
		name  string
		apply func(*backend)
	}{
		{"modules", func(b *backend) { b.modules = "storage@2/image@1" }},
		{"driver", func(b *backend) { b.driver = "overlay" }},
		{"options", func(b *backend) { b.options = []string{"overlay.mountopt=nodev"} }},
		{"runtime", func(b *backend) { b.runtime = "crun-v2" }},
		{"format", func(b *backend) { b.format = "docker" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			value := baseline
			change.apply(&value)
			if derive(value) == want {
				t.Fatal("incompatible backend reused a logical graph key")
			}
		})
	}
}

func TestExecutionRevisionSeparatesPreStreamFixResults(t *testing.T) {
	current, err := componentCacheExecutorSemantics("buildah-v1", "storage@1/image@1", "rootless", "vfs", nil, "crun-v1", "oci")
	if err != nil {
		t.Fatal(err)
	}
	// Exact prior execution document, including field order. Its identity was
	// shared by stage, instruction, component and package caches before streamed
	// invocations were excluded from every result publication path.
	legacy := "buildah-" + digest.FromString(`{"coopr_execution":"coopr-buildah-execution-v10","buildah":"buildah-v1","modules":"storage@1/image@1","isolation":"rootless","driver":"vfs","runtime":"crun-v1","output_format":"oci"}`).Encoded()
	if current == legacy {
		t.Fatal("pre-fix execution identity is still reusable")
	}
	key := digest.FromString("ordinary build")
	if instructionGraphNamespacedKey(key, current) == instructionGraphNamespacedKey(key, legacy) {
		t.Fatal("execution revision reused a pre-fix graph result")
	}
}

package build

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/strio-dev/coopr/internal/buildah"
)

func TestRunStreamStdinDoesNotReuseOrPublishCache(t *testing.T) {
	if testing.Short() {
		t.Skip("requires native build integration")
	}
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Fatal("live Buildah tests require the Nix dev shell's static busybox binary")
	}
	binary, err := os.ReadFile(busybox)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "busybox"), binary, 0700); err != nil {
		t.Fatal(err)
	}
	definition := filepath.Join(root, "stdin.coopr")
	if err := os.WriteFile(definition, []byte(`from "scratch" as="input" {
    copy "busybox" "/busybox" chmod="0755"
    copy "busybox" "/bin/sh" chmod="0755"
    run "/busybox cat > /out" network="none"
    run "printf tail > /tail" network="none"
}
from "input" {
    label stdin="fixture"
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, jobs := range []int{1, 2} {
		t.Run(strconv.Itoa(jobs)+"-workers", func(t *testing.T) {
			store := nativeBuildTestStore(filepath.Join(t.TempDir(), "store"))
			portable := filepath.Join(t.TempDir(), "cache")
			for _, test := range []struct {
				name, input, want string
				stream, noCache   bool
			}{
				{"cold", "input A\n", "input A\n", true, false},
				{"warm", "input B\n", "input B\n", true, false},
				{"uncached", "input B\n", "input B\n", true, true},
				{"ordinary", "", "", false, false},
				{"ordinary-warm", "", "", false, false},
				{"stream-after-ordinary", "input C\n", "input C\n", true, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					var stdin io.Reader
					if test.stream {
						stdin = strings.NewReader(test.input)
					}
					output := filepath.Join(t.TempDir(), "rootfs")
					_, err := Run(context.Background(), Options{
						File: definition, Context: root, BuildStore: store,
						Platform: "linux/" + runtime.GOARCH, Jobs: jobs,
						RunStdin: stdin, NoCache: test.noCache, CacheLocalDir: portable,
						RequireCacheHit: test.name == "ordinary-warm",
						Output:          buildah.FilesystemOutput{Type: "local", Path: output},
					})
					if err != nil {
						t.Fatal(err)
					}
					if got, err := os.ReadFile(filepath.Join(output, "out")); err != nil || string(got) != test.want {
						t.Fatalf("stdin output = %q, %v; want %q", got, err, test.want)
					}
					if got, err := os.ReadFile(filepath.Join(output, "tail")); err != nil || string(got) != "tail" {
						t.Fatalf("later RUN output = %q, %v", got, err)
					}
				})
			}
		})
	}
}

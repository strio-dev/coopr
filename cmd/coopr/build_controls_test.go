package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/strio-dev/coopr/internal/oci"
)

func TestBuildLifecycleDefaultsMatchPodman(t *testing.T) {
	for _, value := range []string{"", "false", "FALSE", "0", "true", "1", "other"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("BUILDAH_LAYERS", value)
			for _, command := range []*cobra.Command{newBuildCommand(), newComponentBuildCommand()} {
				wantLayers := value != "false" && value != "FALSE" && value != "0"
				if got, _ := command.Flags().GetBool("layers"); got != wantLayers {
					t.Fatalf("layers=%v for BUILDAH_LAYERS=%q", got, value)
				}
				if got, _ := command.Flags().GetBool("force-rm"); !got {
					t.Fatal("force-rm default must match Podman's true")
				}
			}
		})
	}
}

func TestBuildControlParserPreservesNativeDNSValues(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	var flags buildControlFlags
	flags.addTo(cmd)
	if err := cmd.ParseFlags([]string{"--dns=2001:0db8::1", "--dns=2001:db8::1", "--dns-search=Example.TEST", "--memory=64m", "--memory-swap=128m", "--cpu-period=10000", "--cpu-quota=5000", "--cpu-shares=256", "--shm-size=32m"}); err != nil {
		t.Fatal(err)
	}
	controls, err := flags.controls()
	if err != nil {
		t.Fatal(err)
	}
	if !controls.HTTPProxy || !reflect.DeepEqual(controls.DNSServers, []string{"2001:0db8::1", "2001:db8::1"}) || !reflect.DeepEqual(controls.DNSSearch, []string{"Example.TEST"}) {
		t.Fatalf("native DNS/proxy controls = %+v", controls)
	}
	if controls.Memory != 64<<20 || controls.MemorySwap != 128<<20 || controls.CPUPeriod != 10000 || controls.CPUQuota != 5000 || controls.CPUShares != 256 || controls.ShmSize != 32<<20 {
		t.Fatalf("native resource controls = %+v", controls)
	}
}

func TestBuildCommandsExposePodmanRunControlFlags(t *testing.T) {
	for _, command := range []*cobra.Command{newBuildCommand(), newComponentBuildCommand()} {
		for _, name := range []string{
			"volume", "cap-add", "cap-drop", "security-opt", "device", "group-add",
			"userns", "userns-uid-map", "userns-gid-map", "userns-uid-map-user", "userns-gid-map-group",
			"cgroupns", "cgroup-parent", "cpuset-cpus", "cpuset-mems", "pid", "ipc", "uts",
			"hooks-dir", "runtime-flag",
			"isolation", "runtime",
		} {
			if command.Flags().Lookup(name) == nil {
				t.Errorf("%s missing --%s", command.CommandPath(), name)
			}
		}
	}
}

func TestRegistryTLSVerifyPreservesExplicitPolicy(t *testing.T) {
	for _, args := range [][]string{nil, {"--tls-verify=true"}, {"--tls-verify=false"}} {
		command := &cobra.Command{Use: "test"}
		var flags registryFlags
		flags.addTo(command)
		if err := command.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		verify := flags.tlsPolicy(command)
		if len(args) == 0 {
			if verify != nil {
				t.Fatal("omitted --tls-verify must inherit native registry configuration")
			}
		} else if verify == nil || *verify != (args[0] == "--tls-verify=true") {
			t.Fatalf("TLS policy for %v = %v", args, verify)
		}
	}
	for _, command := range []*cobra.Command{newBuildCommand(), newComponentBuildCommand(), newImagePushCommand(), newComponentPushCommand()} {
		for _, name := range []string{"plain-http", "plain-http-registry"} {
			if command.Flags().Lookup(name) != nil {
				t.Errorf("%s retains --%s", command.Use, name)
			}
		}
	}
}

func TestPullPolicyFlagsUseMissingByDefault(t *testing.T) {
	for _, test := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{name: "build", cmd: newBuildCommand()},
		{name: "component build", cmd: newComponentBuildCommand()},
	} {
		flag := test.cmd.Flags().Lookup("pull")
		if flag == nil || flag.DefValue != string(oci.PullMissing) {
			t.Fatalf("%s --pull = %#v", test.name, flag)
		}
		if flag.NoOptDefVal != "always" {
			t.Fatalf("%s bare --pull = %q", test.name, flag.NoOptDefVal)
		}
		if err := test.cmd.ParseFlags([]string{"--pull"}); err != nil {
			t.Fatalf("%s parse bare --pull: %v", test.name, err)
		}
		if flag.Value.String() != "always" {
			t.Fatalf("%s bare --pull became %q", test.name, flag.Value.String())
		}
		for policy, want := range map[string]string{"always": "always", "missing": "missing", "never": "never", "newer": "ifnewer"} {
			if err := test.cmd.ParseFlags([]string{"--pull=" + policy}); err != nil {
				t.Fatalf("%s --pull=%s: %v", test.name, policy, err)
			}
			if got, err := resolveBuildPullPolicy(test.cmd); err != nil || got != want {
				t.Fatalf("%s --pull=%s became %q: %v", test.name, policy, got, err)
			}
		}
		if err := test.cmd.ParseFlags([]string{"--pull=invalid"}); err != nil {
			t.Fatalf("%s must defer native policy validation until execution: %v", test.name, err)
		}
		if _, err := resolveBuildPullPolicy(test.cmd); err == nil {
			t.Fatalf("%s accepted invalid pull policy at execution", test.name)
		}
	}
}

func TestBuildAndPushFlagsHaveCommandLocalScope(t *testing.T) {
	root := newRootCommand()
	if root.PersistentFlags().Lookup("signature-policy") != nil {
		t.Fatal("signature policy must not be global")
	}
	for _, path := range [][]string{{"build"}, {"component", "build"}, {"push"}, {"component", "push"}} {
		command, _, err := root.Find(path)
		if err != nil {
			t.Fatal(err)
		}
		isBuild := command.Name() == "build"
		for _, name := range []string{"pull-policy", "context", "cache"} {
			if command.Flags().Lookup(name) != nil {
				t.Fatalf("%v retains removed --%s", path, name)
			}
		}
		if got := command.Flags().Lookup("decryption-key") != nil; got != isBuild {
			t.Fatalf("%v decryption-key present=%v, want %v", path, got, isBuild)
		}
		policy := command.LocalNonPersistentFlags().Lookup("signature-policy")
		if len(path) == 2 && path[1] == "push" {
			if policy != nil || command.InheritedFlags().Lookup("signature-policy") != nil {
				t.Fatal("component push must not have image signature policy")
			}
			continue
		}
		if policy == nil || !policy.Hidden {
			t.Fatalf("%v signature policy must be hidden and local", path)
		}
		if err := command.ParseFlags([]string{"--signature-policy=/policy.json"}); err != nil {
			t.Fatal(err)
		}
		if commandSignaturePolicy(command) != "/policy.json" {
			t.Fatalf("%v signature policy was not applied", path)
		}
	}
}

func TestBuildCDIOverrideAndSavedStageControls(t *testing.T) {
	command := &cobra.Command{}
	var flags buildControlFlags
	flags.addTo(command)
	directory := t.TempDir()
	if err := command.ParseFlags([]string{"--cdi-config-dir", directory, "--save-stages", "--stage-labels"}); err != nil {
		t.Fatal(err)
	}
	controls, err := flags.controls()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(controls.CDISpecDirs, []string{directory}) {
		t.Fatalf("CDI override: %v", controls.CDISpecDirs)
	}
	lifecycle := flags.lifecycle()
	if !lifecycle.SaveStages || !lifecycle.StageLabels {
		t.Fatalf("saved stages: %#v", lifecycle)
	}
}

func TestBuildCompressionFlagsPreserveExplicitFalseAndZero(t *testing.T) {
	command := newBuildCommand()
	if forceCompressionValue(command, false) != nil || compressionLevelValue(command, 0) != nil {
		t.Fatal("unspecified flags must preserve configured defaults")
	}
	if err := command.ParseFlags([]string{"--force-compression=false", "--compression-level=0"}); err != nil {
		t.Fatal(err)
	}
	force := forceCompressionValue(command, false)
	level := compressionLevelValue(command, 0)
	if force == nil || *force || level == nil || *level != 0 {
		t.Fatalf("explicit compression flags: %v %v", force, level)
	}
}

func TestHiddenPullAliasesMatchNativePolicyAndConflicts(t *testing.T) {
	for _, factory := range []func() *cobra.Command{newBuildCommand, newComponentBuildCommand} {
		for _, test := range []struct {
			args   []string
			want   string
			failed bool
		}{
			{[]string{"--pull-always"}, "always", false}, {[]string{"--pull-never"}, "never", false},
			{[]string{"--pull-always=false"}, "missing", false}, {[]string{"--pull-never=false"}, "missing", false},
			{[]string{"--pull=true", "--pull-never=false"}, "", true}, {[]string{"--pull-always=false", "--pull-never=false"}, "", true},
		} {
			command := factory()
			if err := command.ParseFlags(test.args); err != nil {
				t.Fatal(err)
			}
			got, err := resolveBuildPullPolicy(command)
			if (err != nil) != test.failed || got != test.want {
				t.Fatalf("%v policy=%s err=%v", test.args, got, err)
			}
			for _, name := range []string{"pull-always", "pull-never"} {
				if !command.Flags().Lookup(name).Hidden {
					t.Fatalf("%s should match hidden upstream alias", name)
				}
			}
		}
	}
}

func TestBuildCommandsShareControlConversionErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--memory", "not-a-size"},
		{"--mount", "type=bind"},
		{"--build-context", "missing-value"},
		{"--cache-from", "example.org/cache:tag"},
		{"--cache-to", "type=local,src=wrong-direction"},
	} {
		t.Run(args[0], func(t *testing.T) {
			var first string
			for _, newCommand := range []func() *cobra.Command{newBuildCommand, newComponentBuildCommand} {
				cmd := newCommand()
				cmd.SetArgs(append([]string{definitionFile(t, "invalid definition that must not execute")}, args...))
				err := cmd.Execute()
				if err == nil || strings.Contains(err.Error(), "invalid definition") {
					t.Fatalf("%s conversion returned %v", cmd.Name(), err)
				}
				if first == "" {
					first = err.Error()
				} else if err.Error() != first {
					t.Fatalf("conversion errors differ: %q != %q", first, err)
				}
			}
		})
	}
}

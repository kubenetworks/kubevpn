package cmds

import (
	"bytes"
	"encoding/json"
	"errors"
	stdflag "flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
	"k8s.io/client-go/tools/clientcmd"
	yaml "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	daemonaction "github.com/wencaiwulue/kubevpn/v2/pkg/daemon/action"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

const aliasSourceHelperEnv = "KUBEVPN_TEST_ALIAS_SOURCE_HELPER"

const (
	aliasMaterializeHelperEnv = "KUBEVPN_TEST_ALIAS_MATERIALIZE_HELPER"
	aliasExecutionHelperEnv   = "KUBEVPN_TEST_ALIAS_EXECUTION_HELPER"
	aliasExecutionConfigEnv   = "KUBEVPN_TEST_ALIAS_EXECUTION_CONFIG"
	aliasDependencyHelperEnv  = "KUBEVPN_TEST_ALIAS_DEPENDENCY_HELPER"
	aliasDependencyMarkerEnv  = "KUBEVPN_TEST_ALIAS_DEPENDENCY_MARKER"
	aliasReferenceModeEnv     = "KUBEVPN_TEST_ALIAS_REFERENCE_MODE"
	aliasReferenceMarkerEnv   = "KUBEVPN_TEST_ALIAS_REFERENCE_MARKER"
	aliasReferenceReleaseEnv  = "KUBEVPN_TEST_ALIAS_REFERENCE_RELEASE"
)

var (
	aliasExecutionKubeconfig = stdflag.String("kubeconfig", "", "kubeconfig path received by the alias execution helper")
	aliasExecutionChild      = stdflag.Bool("alias-helper-child", false, "run as the re-executed alias helper child")
	aliasExecutionName       = stdflag.String("alias-helper-name", "", "alias name received by the execution helper")
)

func TestRemoteAliasSourcePrecedence(t *testing.T) {
	if os.Getenv(aliasSourceHelperEnv) == "1" {
		t.Run("command defaults leave local source empty", func(t *testing.T) {
			t.Setenv("KUBEVPNCONFIG", "")
			for name, got := range map[string]string{
				"alias":  CmdAlias(nil).Flags().Lookup("kubevpnconfig").DefValue,
				"status": CmdStatus(nil).Flags().Lookup("kubevpnconfig").DefValue,
			} {
				if got != "" {
					t.Errorf("%s kubevpnconfig default=%q, want empty so --remote is reachable", name, got)
				}
			}
		})

		t.Run("environment is an explicit local source", func(t *testing.T) {
			const explicit = "/explicit/from-environment"
			t.Setenv("KUBEVPNCONFIG", explicit)
			for name, got := range map[string]string{
				"alias":  CmdAlias(nil).Flags().Lookup("kubevpnconfig").DefValue,
				"status": CmdStatus(nil).Flags().Lookup("kubevpnconfig").DefValue,
			} {
				if got != explicit {
					t.Errorf("%s kubevpnconfig default=%q, want %q", name, got, explicit)
				}
			}
		})

		t.Run("explicit local then remote then default local", func(t *testing.T) {
			explicitPath := filepath.Join(t.TempDir(), "explicit.yaml")
			writeAliasTestFile(t, explicitPath, "explicit")
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, aliasTestYAML("remote"))
			}))
			defer remote.Close()

			for _, tt := range []struct {
				name       string
				localFile  string
				remoteAddr string
				want       string
			}{
				{name: "explicit local beats remote", localFile: explicitPath, remoteAddr: remote.URL, want: "explicit"},
				{name: "remote is used without explicit local", remoteAddr: remote.URL, want: "remote"},
				{name: "default local is final fallback", want: "default"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					configs, err := ParseAndGet(tt.localFile, tt.remoteAddr, "dev")
					if err != nil {
						t.Fatal(err)
					}
					if len(configs) != 1 || len(configs[0].Flags) != 2 || configs[0].Flags[1] != "--namespace="+tt.want {
						t.Fatalf("selected config=%+v, want namespace %q", configs, tt.want)
					}
				})
			}
		})
		return
	}

	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, config.HOME), 0700); err != nil {
		t.Fatal(err)
	}
	writeAliasTestFile(t, filepath.Join(home, config.HOME, config.ConfigFile), "default")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRemoteAliasSourcePrecedence$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"KUBEVPNCONFIG=",
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"),
		aliasSourceHelperEnv+"=1",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("alias source helper failed: %v\n%s", err, output)
	}
}

func TestAliasInlineSupportsBothFormsAndRejectsConflict(t *testing.T) {
	raw := validTestKubeconfigJSON(t)
	for _, flags := range [][]string{
		{"connect", "--kubeconfig-json=" + string(raw), "--namespace=dev"},
		{"connect", "--kubeconfig-json", string(raw), "--namespace=dev"},
	} {
		original := slices.Clone(flags)
		got, remaining, err := parseAliasKubeconfig(Config{Name: "dev", Flags: flags})
		if err != nil {
			t.Fatalf("parse inline kubeconfig: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("kubeconfig bytes differ: got=%q want=%q", got, raw)
		}
		wantRemaining := []string{"connect", "--namespace=dev"}
		if !slices.Equal(remaining, wantRemaining) {
			t.Fatalf("remaining flags=%v, want %v", remaining, wantRemaining)
		}
		if slices.Contains(remaining, "--kubeconfig-json") || strings.Contains(strings.Join(remaining, " "), string(raw)) {
			t.Fatalf("inline value remained in flags: %v", remaining)
		}
		if !slices.Equal(flags, original) {
			t.Fatalf("parser mutated input: got %v, want %v", flags, original)
		}
	}

	for _, pathFlags := range [][]string{
		{"--kubeconfig=/tmp/a"},
		{"--kubeconfig", "/tmp/a"},
	} {
		flags := append(slices.Clone(pathFlags), "--kubeconfig-json="+string(raw))
		_, _, err := parseAliasKubeconfig(Config{Name: "dev", Flags: flags})
		if err == nil {
			t.Fatalf("flags %v: expected path/inline conflict", flags)
		}
		want := `alias "dev": kubeconfig path and inline kubeconfig are mutually exclusive`
		if err.Error() != want {
			t.Fatalf("conflict error=%q, want %q", err, want)
		}
		if strings.Contains(err.Error(), string(raw)) || strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("conflict error leaked inline kubeconfig: %v", err)
		}
	}
}

func TestAliasInlineRejectsInvalidValuesWithoutLeakingThem(t *testing.T) {
	raw := string(validTestKubeconfigJSON(t))
	for _, tt := range []struct {
		name  string
		flags []string
	}{
		{name: "duplicate equals", flags: []string{"connect", "--kubeconfig-json=" + raw, "--kubeconfig-json=" + raw}},
		{name: "duplicate separate", flags: []string{"connect", "--kubeconfig-json", raw, "--kubeconfig-json", raw}},
		{name: "duplicate mixed", flags: []string{"connect", "--kubeconfig-json=" + raw, "--kubeconfig-json", raw}},
		{name: "missing value", flags: []string{"connect", "--kubeconfig-json"}},
		{name: "missing before flag", flags: []string{"connect", "--kubeconfig-json", "--namespace=dev"}},
		{name: "empty equals", flags: []string{"connect", "--kubeconfig-json="}},
		{name: "empty separate", flags: []string{"connect", "--kubeconfig-json", ""}},
		{name: "whitespace", flags: []string{"connect", "--kubeconfig-json=  \n\t"}},
		{name: "malformed", flags: []string{"connect", "--kubeconfig-json={secret-malformed-token"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseAliasKubeconfig(Config{Name: "dev", Flags: tt.flags})
			if err == nil {
				t.Fatal("expected invalid inline kubeconfig to fail")
			}
			if !strings.Contains(err.Error(), `alias "dev"`) {
				t.Fatalf("error lacks alias name: %v", err)
			}
			for _, secret := range []string{raw, "secret-token", "secret-malformed-token", "certificate-authority-data"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked inline value %q: %v", secret, err)
				}
			}
		})
	}
}

func TestAliasInlineRejectsUnsafeNames(t *testing.T) {
	raw := string(validTestKubeconfigJSON(t))
	for _, name := range []string{"", ".", "..", "../escape", `nested\escape`, "nested/escape", "/absolute"} {
		t.Run(fmt.Sprintf("name_%q", name), func(t *testing.T) {
			_, _, err := parseAliasKubeconfig(Config{Name: name, Flags: []string{"connect", "--kubeconfig-json=" + raw}})
			if err == nil {
				t.Fatalf("alias name %q was accepted", name)
			}
			if strings.Contains(err.Error(), raw) {
				t.Fatalf("error leaked inline kubeconfig: %v", err)
			}
		})
	}
}

func TestAliasInlineWithoutInlineReturnsCopiedFlags(t *testing.T) {
	flags := []string{"connect", "--kubeconfig=/tmp/a", "--namespace=dev"}
	got, remaining, err := parseAliasKubeconfig(Config{Name: "dev", Flags: flags})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil || !slices.Equal(remaining, flags) {
		t.Fatalf("bytes=%q remaining=%v, want no inline and unchanged flags", got, remaining)
	}
	remaining[0] = "changed"
	if flags[0] != "connect" {
		t.Fatal("remaining flags alias the input slice")
	}
}

func TestAliasInlineStopsAtBareRunArgumentSeparator(t *testing.T) {
	raw := string(validTestKubeconfigJSON(t))
	for _, tt := range []struct {
		name      string
		flags     []string
		want      string
		remaining []string
	}{
		{
			name: "inline before separator and run args unchanged",
			flags: []string{
				"connect", "--kubeconfig-json=" + raw, "--",
				"--kubeconfig-json={container-malformed-value", "--kubeconfig=/container/config", "container-arg",
			},
			want: raw,
			remaining: []string{
				"connect", "--", "--kubeconfig-json={container-malformed-value",
				"--kubeconfig=/container/config", "container-arg",
			},
		},
		{
			name:      "inline only after separator is a run arg",
			flags:     []string{"connect", "--", "--kubeconfig-json=" + raw},
			remaining: []string{"connect", "--", "--kubeconfig-json=" + raw},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, remaining, err := parseAliasKubeconfig(Config{Name: "dev", Flags: tt.flags})
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("inline bytes=%q, want %q", got, tt.want)
			}
			if !slices.Equal(remaining, tt.remaining) {
				t.Fatalf("remaining=%v, want %v", remaining, tt.remaining)
			}
		})
	}
}

func TestAliasInlineAcceptsYAMLDocumentMarkerInBothForms(t *testing.T) {
	raw := []byte("---\n" + string(validTestKubeconfigJSON(t)))
	for _, flags := range [][]string{
		{"connect", "--kubeconfig-json=" + string(raw)},
		{"connect", "--kubeconfig-json", string(raw)},
	} {
		got, remaining, err := parseAliasKubeconfig(Config{Name: "dev", Flags: flags})
		if err != nil {
			t.Fatalf("parse YAML document marker: %v", err)
		}
		if !bytes.Equal(got, raw) || !slices.Equal(remaining, []string{"connect"}) {
			t.Fatalf("bytes=%q remaining=%v", got, remaining)
		}
	}
}

func TestOrdinaryCommandsExposeStandardKubeconfigOnly(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))
	root := NewKubeVPNCommand()
	if root.PersistentFlags().Lookup("kubeconfig") == nil {
		t.Fatal("root command lost standard --kubeconfig")
	}
	if root.PersistentFlags().Lookup("kubeconfig-json") != nil {
		t.Fatal("root command exposes inline kubeconfig")
	}
	for _, name := range []string{"connect", "proxy", "status"} {
		var commandFound bool
		for _, cmd := range root.Commands() {
			if cmd.Name() != name {
				continue
			}
			commandFound = true
			if cmd.Flag("kubeconfig") == nil {
				t.Errorf("%s lost standard --kubeconfig", name)
			}
			if cmd.Flag("kubeconfig-json") != nil {
				t.Errorf("%s exposes alias-only --kubeconfig-json", name)
			}
		}
		if !commandFound {
			t.Errorf("command %s not registered", name)
		}
	}
}

func TestMaterializeAliasKubeconfigPrivateAndRedacted(t *testing.T) {
	if os.Getenv(aliasMaterializeHelperEnv) == "1" {
		raw := validTestKubeconfigJSON(t)
		conf := Config{
			Name:        "dev",
			Description: "private integration config",
			Flags:       []string{"connect", "--kubeconfig-json=" + string(raw), "--namespace=dev"},
		}
		originalFlags := slices.Clone(conf.Flags)
		got, err := materializeAliasKubeconfig(conf)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(conf.Flags, originalFlags) {
			t.Fatalf("materialization mutated input: got %v, want %v", conf.Flags, originalFlags)
		}
		wantPath := filepath.Join(config.GetTempPath(), conf.Name)
		wantFlags := []string{"connect", "--namespace=dev", "--kubeconfig=" + wantPath}
		if !slices.Equal(got.Flags, wantFlags) {
			t.Fatalf("materialized flags=%v, want %v", got.Flags, wantFlags)
		}
		if got.Name != conf.Name || got.Description != conf.Description {
			t.Fatalf("materialization changed alias identity: %+v", got)
		}
		assertMaterializedKubeconfig(t, wantPath, raw)
		if strings.Contains(strings.Join(got.Flags, " "), string(raw)) || strings.Contains(strings.Join(got.Flags, " "), "certificate-authority-data") {
			t.Fatalf("materialized flags leaked inline kubeconfig: %v", got.Flags)
		}
		return
	}

	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMaterializeAliasKubeconfigPrivateAndRedacted$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"),
		aliasMaterializeHelperEnv+"=1",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("materialization helper failed: %v\n%s", err, output)
	}
}

func TestAliasExecutionMaterializesInlineKubeconfig(t *testing.T) {
	if os.Getenv(aliasExecutionHelperEnv) == "1" {
		if *aliasExecutionChild {
			if *aliasExecutionKubeconfig == "" {
				t.Fatal("helper child did not receive --kubeconfig")
			}
			wantPath := filepath.Join(config.GetTempPath(), "dev")
			if *aliasExecutionKubeconfig != wantPath {
				t.Fatalf("helper kubeconfig=%q, want stable path %q", *aliasExecutionKubeconfig, wantPath)
			}
			assertMaterializedKubeconfig(t, *aliasExecutionKubeconfig, validTestKubeconfigJSON(t))
			wantArgv := []string{
				"-test.run=^TestAliasExecutionMaterializesInlineKubeconfig$",
				"-alias-helper-child",
				"--kubeconfig=" + wantPath,
				"--",
				"container-arg",
				"--kubeconfig-json=container-owned-value",
				"--kubeconfig=/container/config",
			}
			if !slices.Equal(os.Args[1:], wantArgv) {
				t.Fatalf("helper argv=%q, want %q", os.Args[1:], wantArgv)
			}
			if slices.Contains(stdflag.Args(), "--kubeconfig="+wantPath) {
				t.Fatalf("materialized credential path leaked into run args: %q", stdflag.Args())
			}
			fmt.Println("alias helper received private materialized kubeconfig")
			return
		}

		cmd := CmdAlias(nil)
		cmd.SetArgs([]string{"--kubevpnconfig", os.Getenv(aliasExecutionConfigEnv), "dev"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return
	}

	home := t.TempDir()
	raw := validTestKubeconfigJSON(t)
	aliasYAML, err := yaml.Marshal(Config{
		Name:        "dev",
		Description: "self-contained helper execution",
		Flags: []string{
			"-test.run=^TestAliasExecutionMaterializesInlineKubeconfig$",
			"-alias-helper-child",
			"--kubeconfig-json",
			string(raw),
			"--",
			"container-arg",
			"--kubeconfig-json=container-owned-value",
			"--kubeconfig=/container/config",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(home, "aliases.yaml")
	if err = os.WriteFile(aliasPath, aliasYAML, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAliasExecutionMaterializesInlineKubeconfig$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"),
		"KUBEVPNCONFIG=",
		aliasExecutionHelperEnv+"=1",
		aliasExecutionConfigEnv+"="+aliasPath,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("alias execution helper failed: %v\n%s", err, output)
	}
	got := string(output)
	wantPath := filepath.Join(home, config.HOME, config.TempDir, "dev")
	for _, want := range []string{"Command:", "--kubeconfig=" + wantPath, "alias helper received private materialized kubeconfig"} {
		if !strings.Contains(got, want) {
			t.Fatalf("alias execution output missing %q:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{string(raw), "secret-token", "certificate-authority-data"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("alias execution output leaked %q:\n%s", forbidden, got)
		}
	}
	assertMaterializedKubeconfig(t, wantPath, raw)
}

func TestAliasDependencyValidationPreventsAllChildExecution(t *testing.T) {
	if os.Getenv(aliasDependencyHelperEnv) == "1" {
		if *aliasExecutionChild {
			if err := os.WriteFile(os.Getenv(aliasDependencyMarkerEnv), []byte("jumper started"), 0600); err != nil {
				t.Fatal(err)
			}
			return
		}

		cmd := CmdAlias(nil)
		cmd.SetArgs([]string{"--kubevpnconfig", os.Getenv(aliasExecutionConfigEnv), "dev"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), `alias "dev": invalid inline kubeconfig`) {
			t.Fatalf("dependency execution error=%v, want sanitized dev parse failure", err)
		}
		if strings.Contains(err.Error(), "secret-dependency-token") {
			t.Fatalf("dependency error leaked malformed inline value: %v", err)
		}
		if _, statErr := os.Stat(os.Getenv(aliasDependencyMarkerEnv)); !os.IsNotExist(statErr) {
			t.Fatalf("jumper child started before dev validation: stat error=%v", statErr)
		}
		return
	}

	home := t.TempDir()
	jumperYAML, err := yaml.Marshal(Config{
		Name: "jumper",
		Flags: []string{
			"-test.run=^TestAliasDependencyValidationPreventsAllChildExecution$",
			"-alias-helper-child",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	devYAML, err := yaml.Marshal(Config{
		Name:  "dev",
		Needs: "jumper",
		Flags: []string{
			"-test.run=^TestAliasDependencyValidationPreventsAllChildExecution$",
			"-alias-helper-child",
			"--kubeconfig-json={secret-dependency-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	aliasYAML := append(jumperYAML, []byte("---\n")...)
	aliasYAML = append(aliasYAML, devYAML...)
	aliasPath := filepath.Join(home, "aliases.yaml")
	if err = os.WriteFile(aliasPath, aliasYAML, 0600); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(home, "jumper-started")
	cmd := exec.Command(os.Args[0], "-test.run=^TestAliasDependencyValidationPreventsAllChildExecution$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"),
		aliasDependencyHelperEnv+"=1",
		aliasDependencyMarkerEnv+"="+markerPath,
		aliasExecutionConfigEnv+"="+aliasPath,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dependency validation helper failed: %v\n%s", err, output)
	}
	if strings.Contains(string(output), "Command:") {
		t.Fatalf("a child command was printed before all dependencies validated:\n%s", output)
	}
	if _, err = os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("jumper marker exists or stat failed: %v", err)
	}
}

func TestAliasProcessReferencesSurviveForcedQuit(t *testing.T) {
	mode := os.Getenv(aliasReferenceModeEnv)
	if mode == "quit" {
		logFile := &lumberjack.Logger{Filename: filepath.Join(config.GetTempPath(), "..", "alias-quit.log")}
		svr := &daemonaction.Server{LogFile: logFile}
		if err := svr.Quit(nil); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		if err := logFile.Close(); err != nil {
			t.Fatal(err)
		}
		references, err := lifecycle.ProcessFileReferences(config.GetProcessReferencePath())
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"jumper", "dev"} {
			path := filepath.Join(config.GetTempPath(), name)
			if _, err = os.Lstat(path); err != nil {
				t.Fatalf("forced quit removed active alias file %s: %v", name, err)
			}
			if _, ok := references[filepath.Clean(path)]; !ok {
				t.Fatalf("active alias file %s is not referenced: %v", name, references)
			}
		}
		assertNoProcessSessionStoreRecords(t)
		return
	}
	if mode == "alias" {
		if *aliasExecutionChild {
			path := *aliasExecutionKubeconfig
			if path == "" {
				t.Fatal("alias child did not receive a materialized kubeconfig")
			}
			if *aliasExecutionName == "jumper" {
				if err := os.WriteFile(os.Getenv(aliasReferenceMarkerEnv), []byte("jumper running"), 0o600); err != nil {
					t.Fatal(err)
				}
				waitForAliasTestFile(t, os.Getenv(aliasReferenceReleaseEnv))
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("alias file %s vanished before child execution: %v", path, err)
			}
			return
		}
		cmd := CmdAlias(nil)
		cmd.SetArgs([]string{"--kubevpnconfig", os.Getenv(aliasExecutionConfigEnv), "dev"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return
	}

	home := t.TempDir()
	raw := validTestKubeconfigJSON(t)
	newAliasConfig := func(name string) Config {
		return Config{Name: name, Flags: []string{
			"-test.run=^TestAliasProcessReferencesSurviveForcedQuit$",
			"-alias-helper-child", "-alias-helper-name=" + name,
			"--kubeconfig-json=" + string(raw),
		}}
	}
	jumper := newAliasConfig("jumper")
	dev := newAliasConfig("dev")
	dev.Needs = "jumper"
	jumperYAML, err := yaml.Marshal(jumper)
	if err != nil {
		t.Fatal(err)
	}
	devYAML, err := yaml.Marshal(dev)
	if err != nil {
		t.Fatal(err)
	}
	aliasYAML := append(jumperYAML, []byte("---\n")...)
	aliasYAML = append(aliasYAML, devYAML...)
	aliasPath := filepath.Join(home, "aliases.yaml")
	if err = os.WriteFile(aliasPath, aliasYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, "jumper-started")
	release := filepath.Join(home, "release-jumper")
	aliasCmd := exec.Command(os.Args[0], "-test.run=^TestAliasProcessReferencesSurviveForcedQuit$", "-test.v")
	aliasCmd.Env = append(os.Environ(),
		"HOME="+home, "USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"), "KUBEVPNCONFIG=",
		aliasReferenceModeEnv+"=alias", aliasExecutionConfigEnv+"="+aliasPath,
		aliasReferenceMarkerEnv+"="+marker, aliasReferenceReleaseEnv+"="+release,
	)
	if err = aliasCmd.Start(); err != nil {
		t.Fatal(err)
	}
	aliasDone := make(chan error, 1)
	go func() { aliasDone <- aliasCmd.Wait() }()
	finished := false
	defer func() {
		if !finished {
			_ = os.WriteFile(release, []byte("release"), 0o600)
			_ = aliasCmd.Process.Kill()
			<-aliasDone
		}
	}()
	waitForAliasTestFile(t, marker)

	quitCmd := exec.Command(os.Args[0], "-test.run=^TestAliasProcessReferencesSurviveForcedQuit$", "-test.v")
	quitCmd.Env = append(os.Environ(),
		"HOME="+home, "USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"), "KUBEVPNCONFIG=",
		aliasReferenceModeEnv+"=quit",
	)
	output, err := quitCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("forced quit failed while alias chain was active: %v\n%s", err, output)
	}
	for _, name := range []string{"jumper", "dev"} {
		if _, err = os.Lstat(filepath.Join(home, config.HOME, config.TempDir, name)); err != nil {
			t.Fatalf("later dependency %s did not survive forced quit: %v", name, err)
		}
	}

	if err = os.WriteFile(release, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-aliasDone:
		finished = true
		if err != nil {
			t.Fatalf("alias execution failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("alias chain did not exit")
	}
	references, err := lifecycle.ProcessFileReferences(filepath.Join(home, config.HOME, config.TempDir, "process-references"))
	if err != nil {
		t.Fatal(err)
	}
	if len(references) != 0 {
		t.Fatalf("alias Close did not release process references: %v", references)
	}
}

func waitForAliasTestFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertNoProcessSessionStoreRecords(t *testing.T) {
	t.Helper()
	state, err := lifecyclestore.Read(config.GetLifecycleStorePath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for key, record := range state.Resources {
		if key.Kind == lifecycle.KindProcessSession && record.Phase != lifecycle.PhaseRemoved {
			t.Fatalf("process session leaked into daemon Store: %s", key.String())
		}
	}
}

func assertMaterializedKubeconfig(t *testing.T, path string, want []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != config.FileModePrivateFile {
		t.Fatalf("mode=%o, want %o", info.Mode().Perm(), config.FileModePrivateFile)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("materialized kubeconfig bytes differ from inline value")
	}
	if _, err = clientcmd.Load(got); err != nil {
		t.Fatalf("materialized kubeconfig cannot be loaded: %v", err)
	}
}

func validTestKubeconfigJSON(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": "test",
		"clusters": []any{map[string]any{
			"name": "test",
			"cluster": map[string]any{
				"server":                     "https://127.0.0.1:6443",
				"certificate-authority-data": "c2VjcmV0LWNlcnRpZmljYXRl",
			},
		}},
		"contexts": []any{map[string]any{
			"name":    "test",
			"context": map[string]any{"cluster": "test", "user": "test", "namespace": "default"},
		}},
		"users": []any{map[string]any{
			"name": "test",
			"user": map[string]any{"token": "secret-token"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func aliasTestYAML(namespace string) string {
	return fmt.Sprintf("Name: dev\nFlags:\n  - connect\n  - --namespace=%s\n", namespace)
}

func writeAliasTestFile(t *testing.T, path, namespace string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(aliasTestYAML(namespace)), 0600); err != nil {
		t.Fatal(err)
	}
}

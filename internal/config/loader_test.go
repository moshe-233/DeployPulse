package config

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const testSecret = "injected-secret-must-never-appear"

func configFixture(t *testing.T) Config {
	t.Helper()
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c.Storage.Path = filepath.Join(dir, "data", "deploypulse.sqlite")
	c.Nginx.HostConfigDir = filepath.Join(dir, "nginx")
	c.Nginx.TargetsDir = filepath.Join(dir, "targets")
	c.Services[0].ContextDir = dir
	c.Management.TokenEnv = "ADMIN_TOKEN"
	return c
}

func configEnv() map[string]string {
	return map[string]string{"ADMIN_TOKEN": testSecret, "DEPLOYPULSE_GIT_SECRET": testSecret}
}

func configJSON(t *testing.T, c Config) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func configYAML(t *testing.T, c Config) string {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(configJSON(t, c)), &node); err != nil {
		t.Fatal(err)
	}
	var clearStyle func(*yaml.Node)
	clearStyle = func(n *yaml.Node) {
		n.Style = 0
		for _, child := range n.Content {
			clearStyle(child)
		}
	}
	clearStyle(&node)
	b, err := yaml.Marshal(&node)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertConfigError(t *testing.T, err error, location string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected rejection at %s, got success", location)
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatal("error disclosed injected secret")
	}
	if !strings.Contains(err.Error(), location) {
		t.Fatalf("error lacks location %q: %v", location, err)
	}
}

// Losing a JSON tag, accepting rounding, or parsing ordinary strings as durations breaks this test.
func TestLoaderPreservesAllFields(t *testing.T) {
	c := configFixture(t)
	c.Docker.Network = "0s"
	c.Services[0].MemoryBytes = 9007199254740993
	c.Services[0].MemorySwapBytes = 9223372036854775807
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			input := configJSON(t, c)
			if format == "yaml" {
				input = configYAML(t, c)
			}
			got, err := NewLoader().Load(context.Background(), strings.NewReader(input), configEnv())
			if err != nil {
				t.Fatalf("valid config: %v", err)
			}
			if !reflect.DeepEqual(got, c) {
				t.Fatal("loader lost or altered configuration fields")
			}
		})
	}
}

func TestStrictYAMLRejectsMalformedDocuments(t *testing.T) {
	c := configFixture(t)
	jsonInput, yamlInput := configJSON(t, c), configYAML(t, c)
	cases := []struct{ name, input, location string }{
		{"unknown root", strings.Replace(jsonInput, `"version":1`, `"version":1,"typo":2`, 1), "root.typo"},
		{"unknown nested", strings.Replace(jsonInput, `"token_env":`, `"typo":2,"token_env":`, 1), "management.typo"},
		{"case folded key", strings.Replace(jsonInput, `"version":`, `"Version":`, 1), "root.Version"},
		{"duplicate root", strings.Replace(jsonInput, `"version":1`, `"version":1,"version":1`, 1), "version"},
		{"duplicate nested", strings.Replace(jsonInput, `"token_env":`, `"listen":"ignored","token_env":`, 1), "management.listen"},
		{"second document", yamlInput + "\n---\nversion: 1\n", "yaml_strict"},
		{"empty second", yamlInput + "\n---\n", "yaml_strict"},
		{"third document", yamlInput + "\n---\n---\nversion: 1\n", "yaml_strict"},
		{"malformed", "version: [\n", "yaml_strict"},
		{"empty", "", "root"},
		{"scalar", "hello", "root"},
		{"sequence", "[1, 2]", "root"},
		{"complex key", "? [a, b]\n: 1", "yaml_strict"},
		{"recursive alias", "&loop {version: *loop}", "yaml_strict"},
		{"invalid numeric", strings.Replace(jsonInput, `"memory_bytes":33554432`, `"memory_bytes":9223372036854775808`, 1), "memory_bytes"},
		{"float integer", strings.Replace(jsonInput, `"capacity":60`, `"capacity":60.5`, 1), "sampling.capacity"},
		{"wrong scalar type", strings.Replace(jsonInput, `"token_env":"ADMIN_TOKEN"`, `"token_env":123`, 1), "management.token_env"},
		{"tagged scalar", strings.Replace(yamlInput, "network: deploypulse-net", "network: !custom value", 1), "docker.network"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewLoader().Load(context.Background(), strings.NewReader(tc.input), configEnv())
			assertConfigError(t, err, tc.location)
			if !reflect.DeepEqual(got, Config{}) {
				t.Fatal("failure returned partially usable config")
			}
		})
	}
}

// Every schema field is required, including empty-allowed *_env fields; null never means empty.
func TestStrictYAMLRequiredAndNull(t *testing.T) {
	c := configFixture(t)
	var root map[string]any
	if err := json.Unmarshal([]byte(configJSON(t, c)), &root); err != nil {
		t.Fatal(err)
	}
	var visit func(map[string]any, string)
	visit = func(obj map[string]any, prefix string) {
		for key, value := range obj {
			path := prefix + key
			for _, mode := range []string{"missing", "null"} {
				t.Run(path+"/"+mode, func(t *testing.T) {
					if mode == "missing" {
						delete(obj, key)
					} else {
						obj[key] = nil
					}
					defer func() { obj[key] = value }()
					b, err := json.Marshal(root)
					if err != nil {
						t.Fatal(err)
					}
					_, err = NewLoader().Load(context.Background(), strings.NewReader(string(b)), configEnv())
					assertConfigError(t, err, path)
				})
			}
			if nested, ok := value.(map[string]any); ok {
				visit(nested, path+".")
			}
			if arr, ok := value.([]any); ok {
				for i, item := range arr {
					if nested, ok := item.(map[string]any); ok {
						visit(nested, path+"["+string(rune('0'+i))+"].")
					}
				}
			}
		}
	}
	visit(root, "")
}

func TestStrictYAMLAliasesAndMerges(t *testing.T) {
	c := configFixture(t)
	input := configYAML(t, c)
	// Use a known string field as an anchor without introducing undeclared helper fields.
	input = strings.Replace(input, "network: deploypulse-net", "network: &name deploypulse-net", 1)
	input = strings.Replace(input, "container: deploypulse-nginx", "container: *name", 1)
	got, err := NewLoader().Load(context.Background(), strings.NewReader(input), configEnv())
	if err != nil || got.Nginx.Container != "deploypulse-net" {
		t.Fatalf("safe scalar alias: %v", err)
	}

	probe := "kind: http\npath: /healthz\nsingle_timeout: 1s\ninterval: 2s\nsuccess_threshold: 3\nprecheck_timeout: 30s\n"
	// Flow mappings exercise merge expansion at a typed object, including duplicate merged keys.
	base := configYAML(t, c)
	probeBlock := "      probe:\n        kind: http\n        path: /healthz\n        single_timeout: 1s\n        interval: 2s\n        success_threshold: 3\n        precheck_timeout: 30s\n"
	for _, tc := range []struct {
		name, replacement string
		valid             bool
	}{
		{"merge", `{<<: &p {kind: http, path: /healthz, single_timeout: 1s, interval: 2s, success_threshold: 3, precheck_timeout: 30s}}`, true},
		{"merge override", `{<<: &p {kind: http, path: /healthz, single_timeout: 1s, interval: 2s, success_threshold: 3, precheck_timeout: 30s}, kind: tcp}`, false},
		{"merge sequence", `{<<: [{kind: http, path: /healthz}, {single_timeout: 1s, interval: 2s, success_threshold: 3, precheck_timeout: 30s}]}`, true},
		{"merge collision", `{<<: [{kind: http}, {kind: tcp}]}`, false},
		{"invalid merge", `{<<: [1, 2]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = probe
			replacement := "      probe: " + tc.replacement + "\n"
			input := strings.Replace(base, probeBlock, replacement, 1)
			got, err := NewLoader().Load(context.Background(), strings.NewReader(input), configEnv())
			if tc.valid {
				if err != nil || !reflect.DeepEqual(got, c) {
					t.Fatalf("safe merge: %v", err)
				}
			} else {
				assertConfigError(t, err, "yaml_strict")
			}
		})
	}
}

// A child process bounds both stack overflow and hangs in adversarial traversal.
func TestLoaderRejectsRecursiveAliases(t *testing.T) {
	if input := os.Getenv("DEPLOYPULSE_TEST_RECURSIVE_YAML"); input != "" {
		debug.SetMaxStack(128 << 10)
		var previous string
		for i := 0; i < 2; i++ {
			_, err := NewLoader().Load(context.Background(), strings.NewReader(input), nil)
			assertConfigError(t, err, "yaml_strict: recursive alias")
			if i > 0 && err.Error() != previous {
				t.Fatalf("non-deterministic alias error: %q != %q", err, previous)
			}
			previous = err.Error()
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, input string }{
		{"self merge", "&self {version: 1, <<: *self}"},
		{"merge sequence mapping cycle", "&self {version: 1, <<: [*self]}"},
		{"merge sequence alias cycle", "{version: 1, <<: &seq [*seq]}"},
		{"nested mapping cycle", "&outer {version: 1, child: {<<: *outer}}"},
		{"mapping sequence cycle", "&outer {version: 1, child: [*outer]}"},
		{"sequence cycle", "{version: 1, child: &seq [*seq]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestLoaderRejectsRecursiveAliases$", "-test.timeout=4s")
			cmd.Env = append(os.Environ(), "DEPLOYPULSE_TEST_RECURSIVE_YAML="+tc.input)
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("recursive alias did not return within bound: %v", ctx.Err())
			}
			if err != nil {
				// Keep crash diagnostics bounded without hiding the failure reason.
				if len(output) > 1024 {
					output = output[:1024]
				}
				t.Fatalf("loader crashed or failed to reject recursive alias: %v\n%s", err, output)
			}
		})
	}
}

func TestLoaderPreservesRepeatedNonRecursiveAliases(t *testing.T) {
	c := configFixture(t)
	input := configYAML(t, c)
	input = strings.Replace(input, "network: deploypulse-net", "network: &name deploypulse-net", 1)
	input = strings.Replace(input, "container: deploypulse-nginx", "container: *name", 1)
	input = strings.Replace(input, "image_prefix: "+c.Services[0].ImagePrefix, "image_prefix: *name", 1)
	c.Nginx.Container = "deploypulse-net"
	c.Services[0].ImagePrefix = "deploypulse-net"
	got, err := NewLoader().Load(context.Background(), strings.NewReader(input), configEnv())
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("repeated scalar alias changed config: %v", err)
	}
	// An anchored mapping is expanded by two merges in different typed objects.
	input = configYAML(t, c)
	input = strings.Replace(input, "interval: 1s", "<<: &interval {interval: 1s}", 1)
	input = strings.Replace(input, "interval: 2s", "<<: *interval", 1)
	c.Services[0].Probe.Interval = "1s"
	got, err = NewLoader().Load(context.Background(), strings.NewReader(input), configEnv())
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("repeated non-recursive merge changed config: %v", err)
	}
}

type cancelReader struct {
	cancel context.CancelFunc
	reader io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) { r.cancel(); return r.reader.Read(p) }

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New(testSecret) }

func TestLoaderCancellationAndReaderErrors(t *testing.T) {
	c := configFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewLoader().Load(ctx, errorReader{}, configEnv())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	_, err = NewLoader().Load(ctx, cancelReader{cancel, strings.NewReader(configJSON(t, c))}, configEnv())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation during read: %v", err)
	}
	_, err = NewLoader().Load(context.Background(), errorReader{}, configEnv())
	assertConfigError(t, err, "yaml_strict")
}

func TestLoaderEnforcesSemanticsAndSecrets(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		mutate      func(*Config, map[string]string)
	}{
		{"semantic timing", "A1", func(c *Config, _ map[string]string) { c.Timing.MaxRequestDuration = "10s" }},
		{"missing admin", "management.token_env", func(_ *Config, e map[string]string) { delete(e, "ADMIN_TOKEN") }},
		{"empty admin", "management.token_env", func(_ *Config, e map[string]string) { e["ADMIN_TOKEN"] = "" }},
		{"missing webhook", "webhooks.git_secret_env", func(_ *Config, e map[string]string) { delete(e, "DEPLOYPULSE_GIT_SECRET") }},
		{"empty webhook", "webhooks.git_secret_env", func(_ *Config, e map[string]string) { e["DEPLOYPULSE_GIT_SECRET"] = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, env := configFixture(t), configEnv()
			tc.mutate(&c, env)
			_, err := NewLoader().Load(context.Background(), strings.NewReader(configJSON(t, c)), env)
			assertConfigError(t, err, tc.field)
		})
	}
	c := configFixture(t)
	c.Management.TokenEnv = ""
	c.Webhooks.GitSecretEnv = ""
	if _, err := NewLoader().Load(context.Background(), strings.NewReader(configJSON(t, c)), nil); err != nil {
		t.Fatalf("explicit empty secret names: %v", err)
	}
}

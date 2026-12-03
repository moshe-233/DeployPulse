package observability

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

func targetIdentity(service, deployID, version string, slot domain.Slot) domain.Identity {
	return domain.Identity{
		Service:  service,
		DeployID: deployID,
		Version:  version,
		Slot:     slot,
	}
}

func testTargetIdentity() domain.Identity {
	return targetIdentity("demo", "d_11111111111111111111111111111111", "v2", domain.Green)
}

func testTargetWriter(t *testing.T) (*targetWriter, string) {
	t.Helper()
	dir := t.TempDir()
	value := NewTargetWriter(dir)
	writer, ok := value.(*targetWriter)
	if !ok {
		t.Fatalf("NewTargetWriter returned %T, want *targetWriter", value)
	}
	return writer, dir
}

func targetFilePath(dir string) string {
	return filepath.Join(dir, "targets.json")
}

func readTargets(t *testing.T, dir string) []fileSDTarget {
	t.Helper()
	data, err := os.ReadFile(targetFilePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var targets []fileSDTarget
	if err := json.Unmarshal(data, &targets); err != nil {
		t.Fatal(err)
	}
	return targets
}

func TestRegisterWritesCompleteIdentityTarget(t *testing.T) {
	writer, dir := testTargetWriter(t)
	identity := testTargetIdentity()
	if err := writer.Register(context.Background(), identity, "127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}

	targets := readTargets(t, dir)
	if len(targets) != 1 || len(targets[0].Targets) != 1 {
		t.Fatalf("targets = %#v", targets)
	}
	if targets[0].Targets[0] != "127.0.0.1:8080" {
		t.Fatalf("address = %q", targets[0].Targets[0])
	}
	want := fileSDLabels{
		Service:  identity.Service,
		DeployID: identity.DeployID,
		Version:  identity.Version,
		Slot:     identity.Slot,
	}
	if targets[0].Labels != want {
		t.Fatalf("labels = %#v, want %#v", targets[0].Labels, want)
	}
}

func TestRegisterReplacesSameIdentity(t *testing.T) {
	writer, dir := testTargetWriter(t)
	identity := testTargetIdentity()
	if err := writer.Register(context.Background(), identity, "127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Register(context.Background(), identity, "127.0.0.2:9090"); err != nil {
		t.Fatal(err)
	}
	targets := readTargets(t, dir)
	if len(targets) != 1 || targets[0].Targets[0] != "127.0.0.2:9090" {
		t.Fatalf("targets after replacement = %#v", targets)
	}
}

func TestRemoveMatchesCompleteIdentity(t *testing.T) {
	writer, dir := testTargetWriter(t)
	first := testTargetIdentity()
	second := targetIdentity("demo", "d_22222222222222222222222222222222", "v2", domain.Green)
	third := targetIdentity("demo", "d_11111111111111111111111111111111", "v3", domain.Green)
	for index, item := range []struct {
		identity domain.Identity
		address  string
	}{
		{first, "127.0.0.1:8080"},
		{second, "127.0.0.2:8080"},
		{third, "127.0.0.3:8080"},
	} {
		if err := writer.Register(context.Background(), item.identity, item.address); err != nil {
			t.Fatalf("register %d: %v", index, err)
		}
	}
	if err := writer.Remove(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	targets := readTargets(t, dir)
	if len(targets) != 2 {
		t.Fatalf("targets after remove = %#v", targets)
	}
	for _, target := range targets {
		if target.Labels == (fileSDLabels{
			Service: first.Service, DeployID: first.DeployID, Version: first.Version, Slot: first.Slot,
		}) {
			t.Fatal("removed identity remains")
		}
	}
}

func TestConcurrentWritersPreserveTargets(t *testing.T) {
	_, dir := testTargetWriter(t)
	left := NewTargetWriter(dir)
	right := NewTargetWriter(dir)
	identities := []domain.Identity{
		targetIdentity("alpha", "d_11111111111111111111111111111111", "v1", domain.Blue),
		targetIdentity("beta", "d_22222222222222222222222222222222", "v2", domain.Green),
	}
	var group sync.WaitGroup
	for index := 0; index < 40; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			writer := left
			identity := identities[0]
			address := "127.0.0.1:8000"
			if index%2 == 1 {
				writer = right
				identity = identities[1]
				address = "127.0.0.2:9000"
			}
			if err := writer.Register(context.Background(), identity, address); err != nil {
				t.Errorf("register: %v", err)
			}
		}(index)
	}
	group.Wait()

	targets := readTargets(t, dir)
	if len(targets) != 2 {
		t.Fatalf("concurrent targets = %#v, want two identities", targets)
	}
}

func TestAtomicWriteFailureKeepsPreviousFile(t *testing.T) {
	writer, dir := testTargetWriter(t)
	identity := testTargetIdentity()
	if err := writer.Register(context.Background(), identity, "127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(targetFilePath(dir))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		setup func(*targetWriter)
	}{
		{
			name: "file sync",
			setup: func(writer *targetWriter) {
				writer.hooks.syncFile = func(*os.File) error { return errors.New("injected file sync failure") }
			},
		},
		{
			name: "rename",
			setup: func(writer *targetWriter) {
				writer.hooks.rename = func(string, string) error { return errors.New("injected rename failure") }
			},
		},
		{
			name: "directory sync",
			setup: func(writer *targetWriter) {
				writer.hooks.syncDir = func(string) error { return errors.New("injected directory sync failure") }
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(targetFilePath(dir), before, 0o600); err != nil {
				t.Fatal(err)
			}
			writer.resetHooks()
			test.setup(writer)
			if err := writer.Register(context.Background(), identity, "127.0.0.2:9090"); err == nil {
				t.Fatal("Register succeeded across injected failure")
			}
			after, err := os.ReadFile(targetFilePath(dir))
			if err != nil {
				t.Fatal(err)
			}
			var decoded []fileSDTarget
			if err := json.Unmarshal(after, &decoded); err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) && test.name != "directory sync" {
				t.Fatal("pre-rename failure replaced canonical target file")
			}
		})
	}
}

func TestTargetValidation(t *testing.T) {
	writer, dir := testTargetWriter(t)
	valid := testTargetIdentity()
	tests := []struct {
		name     string
		identity domain.Identity
		address  string
	}{
		{"service", targetIdentity("Bad", valid.DeployID, valid.Version, valid.Slot), "127.0.0.1:8080"},
		{"deploy id", targetIdentity(valid.Service, "deployment", valid.Version, valid.Slot), "127.0.0.1:8080"},
		{"version", targetIdentity(valid.Service, valid.DeployID, "bad version", valid.Slot), "127.0.0.1:8080"},
		{"slot", targetIdentity(valid.Service, valid.DeployID, valid.Version, domain.Slot("purple")), "127.0.0.1:8080"},
		{"ipv6", valid, "[::1]:8080"},
		{"port text", valid, "127.0.0.1:http"},
		{"port zero", valid, "127.0.0.1:0"},
		{"port overflow", valid, "127.0.0.1:65536"},
		{"ipv4 malformed", valid, "999.1.1.1:8080"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := writer.Register(context.Background(), test.identity, test.address); err == nil {
				t.Fatalf("Register accepted identity=%#v address=%q", test.identity, test.address)
			}
			if _, err := os.Stat(targetFilePath(dir)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid registration mutated canonical file")
			}
		})
	}
}

func TestTargetJSONIsAlwaysComplete(t *testing.T) {
	_, dir := testTargetWriter(t)
	writer := NewTargetWriter(dir)
	var group sync.WaitGroup
	var malformed atomic.Int32
	for index := 0; index < 20; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			identity := targetIdentity(
				"demo",
				"d_11111111111111111111111111111111",
				"v"+string(rune('a'+index%3)),
				domain.Slot([]string{"blue", "green"}[index%2]),
			)
			if err := writer.Register(context.Background(), identity, "127.0.0.1:8080"); err != nil {
				t.Errorf("register: %v", err)
			}
			data, err := os.ReadFile(targetFilePath(dir))
			if err != nil {
				return
			}
			var decoded []fileSDTarget
			if err := json.Unmarshal(data, &decoded); err != nil {
				malformed.Add(1)
			}
		}(index)
	}
	group.Wait()
	if malformed.Load() != 0 {
		t.Fatal("observed malformed canonical JSON")
	}
}

func TestRemoveMissingFileIsIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	writer := NewTargetWriter(dir)
	if err := writer.Remove(context.Background(), testTargetIdentity()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove created directory, err=%v", err)
	}
}

func TestTargetIgnoresTemporaryFiles(t *testing.T) {
	writer, dir := testTargetWriter(t)
	if err := os.WriteFile(filepath.Join(dir, ".targets.json.tmp-leftover"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writer.Register(context.Background(), testTargetIdentity(), "127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mustReadFile(t, targetFilePath(dir))), "tmp-leftover") {
		t.Fatal("temporary file name leaked into canonical JSON")
	}
}

func TestRegisterWritesContainerReadableTargetsFile(t *testing.T) {
	writer, dir := testTargetWriter(t)
	if err := writer.Register(context.Background(), testTargetIdentity(), "172.30.0.5:8080"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(targetFilePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o444 != 0o444 {
		t.Fatalf("targets.json mode = %04o, want container-readable (0444 bits set)", perm)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

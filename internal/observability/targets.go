package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

type targetWriter struct {
	dir   string
	hooks targetHooks
}

type targetHooks struct {
	syncFile func(*os.File) error
	rename   func(string, string) error
	syncDir  func(string) error
}

type fileSDTarget struct {
	Targets []string     `json:"targets"`
	Labels  fileSDLabels `json:"labels"`
}

type fileSDLabels struct {
	Service  string      `json:"service"`
	DeployID string      `json:"deploy_id"`
	Version  string      `json:"version"`
	Slot     domain.Slot `json:"slot"`
}

var targetDirectoryMutexes sync.Map

func NewTargetWriter(dir string) Targets {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		absolute = filepath.Clean(dir)
	}
	if real, err := filepath.EvalSymlinks(absolute); err == nil {
		absolute = real
	}
	writer := &targetWriter{dir: absolute}
	writer.resetHooks()
	return writer
}

func (w *targetWriter) Register(ctx context.Context, identity domain.Identity, address string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateIdentity(identity); err != nil {
		return err
	}
	if err := validateTargetAddress(address); err != nil {
		return err
	}
	mutex := targetDirectoryMutex(w.dir)
	mutex.Lock()
	defer mutex.Unlock()

	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return fmt.Errorf("create target directory: %w", err)
	}
	path := filepath.Join(w.dir, "targets.json")
	targets, err := loadTargets(path)
	if err != nil {
		return err
	}
	replacement := fileSDTarget{
		Targets: []string{address},
		Labels:  labelsForIdentity(identity),
	}
	replaced := false
	for index := range targets {
		if identityFromTarget(targets[index]) == identity {
			if replaced {
				return errors.New("canonical target file contains duplicate identity")
			}
			targets[index] = replacement
			replaced = true
		}
	}
	if !replaced {
		targets = append(targets, replacement)
	}
	sortTargets(targets)
	data, err := json.MarshalIndent(targets, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal targets: %w", err)
	}
	data = append(data, '\n')
	if err := w.atomicWrite(path, data); err != nil {
		return err
	}
	return nil
}

func (w *targetWriter) Remove(ctx context.Context, identity domain.Identity) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateIdentity(identity); err != nil {
		return err
	}
	mutex := targetDirectoryMutex(w.dir)
	mutex.Lock()
	defer mutex.Unlock()

	path := filepath.Join(w.dir, "targets.json")
	targets, err := loadTargets(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	filtered := targets[:0]
	removed := false
	for _, target := range targets {
		if identityFromTarget(target) == identity {
			removed = true
			continue
		}
		filtered = append(filtered, target)
	}
	if !removed {
		return nil
	}
	sortTargets(filtered)
	data, err := json.MarshalIndent(filtered, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal targets: %w", err)
	}
	data = append(data, '\n')
	return w.atomicWrite(path, data)
}

func loadTargets(path string) ([]fileSDTarget, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []fileSDTarget{}, nil
		}
		return nil, fmt.Errorf("read targets: %w", err)
	}
	var targets []fileSDTarget
	if err := decodeStrict(data, &targets); err != nil {
		return nil, fmt.Errorf("decode targets: %w", err)
	}
	seen := make(map[domain.Identity]struct{}, len(targets))
	for index, target := range targets {
		if err := validateFileSDTarget(target); err != nil {
			return nil, fmt.Errorf("target %d: %w", index, err)
		}
		identity := identityFromTarget(target)
		if _, exists := seen[identity]; exists {
			return nil, errors.New("canonical target file contains duplicate identity")
		}
		seen[identity] = struct{}{}
	}
	sortTargets(targets)
	return targets, nil
}

func validateFileSDTarget(target fileSDTarget) error {
	if len(target.Targets) != 1 {
		return errors.New("target must contain exactly one address")
	}
	if err := validateIdentity(identityFromTarget(target)); err != nil {
		return err
	}
	return validateTargetAddress(target.Targets[0])
}

func validateTargetAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid target address %q: %w", address, err)
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n") || strings.Contains(address, "[") || strings.Contains(address, "]") {
		return fmt.Errorf("target address must be an unbracketed IPv4 address: %q", address)
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil || !parsed.Is4() || parsed.IsUnspecified() {
		return fmt.Errorf("target address must contain a real IPv4 address: %q", address)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("target address has invalid port: %q", address)
	}
	if net.JoinHostPort(host, strconv.Itoa(port)) != host+":"+strconv.Itoa(port) {
		return fmt.Errorf("target address is not canonical IPv4 host-port: %q", address)
	}
	return nil
}

func labelsForIdentity(identity domain.Identity) fileSDLabels {
	return fileSDLabels{
		Service:  identity.Service,
		DeployID: identity.DeployID,
		Version:  identity.Version,
		Slot:     identity.Slot,
	}
}

func identityFromTarget(target fileSDTarget) domain.Identity {
	return domain.Identity{
		Service:  target.Labels.Service,
		DeployID: target.Labels.DeployID,
		Version:  target.Labels.Version,
		Slot:     target.Labels.Slot,
	}
}

func sortTargets(targets []fileSDTarget) {
	sort.Slice(targets, func(left, right int) bool {
		leftIdentity := identityFromTarget(targets[left])
		rightIdentity := identityFromTarget(targets[right])
		if leftIdentity.Service != rightIdentity.Service {
			return leftIdentity.Service < rightIdentity.Service
		}
		if leftIdentity.DeployID != rightIdentity.DeployID {
			return leftIdentity.DeployID < rightIdentity.DeployID
		}
		if leftIdentity.Version != rightIdentity.Version {
			return leftIdentity.Version < rightIdentity.Version
		}
		return leftIdentity.Slot < rightIdentity.Slot
	})
}

func targetDirectoryMutex(dir string) *sync.Mutex {
	mutex, _ := targetDirectoryMutexes.LoadOrStore(dir, &sync.Mutex{})
	return mutex.(*sync.Mutex)
}

func (w *targetWriter) atomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return fmt.Errorf("create target directory: %w", err)
	}
	file, err := os.CreateTemp(w.dir, ".targets.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create target temporary file: %w", err)
	}
	tempPath := file.Name()
	renamed := false
	defer func() {
		_ = file.Close()
		if !renamed {
			_ = os.Remove(tempPath)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("set target temporary permissions: %w", err)
	}
	written, err := file.Write(data)
	if err != nil {
		return fmt.Errorf("write target temporary file: %w", err)
	}
	if written != len(data) {
		return fmt.Errorf("short write to target temporary file: %d/%d", written, len(data))
	}
	if err := w.hooks.syncFile(file); err != nil {
		return fmt.Errorf("sync target temporary file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close target temporary file: %w", err)
	}
	if err := w.hooks.rename(tempPath, path); err != nil {
		return fmt.Errorf("rename target file: %w", err)
	}
	renamed = true
	if err := w.hooks.syncDir(w.dir); err != nil {
		return fmt.Errorf("sync target directory: %w", err)
	}
	return nil
}

func (w *targetWriter) resetHooks() {
	w.hooks = targetHooks{
		syncFile: func(file *os.File) error { return file.Sync() },
		rename:   os.Rename,
		syncDir: func(path string) error {
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()
			return file.Sync()
		},
	}
}

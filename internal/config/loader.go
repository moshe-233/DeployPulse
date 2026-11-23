package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

type loader struct{}

func NewLoader() Loader { return loader{} }

func (loader) Load(ctx context.Context, r io.Reader, env map[string]string) (Config, error) {
	var zero Config
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	dec := yaml.NewDecoder(r)
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return zero, err
		}
		if err == io.EOF {
			return zero, fmt.Errorf("root: empty YAML document")
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, fmt.Errorf("yaml_strict: malformed YAML")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, fmt.Errorf("yaml_strict: multiple YAML documents")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := checkDocument(doc); err != nil {
		return zero, err
	}
	value, err := yamlValue(doc.Content[0], "root", make(map[*yaml.Node]bool))
	if err != nil {
		return zero, err
	}
	if err := checkKnownFields(value); err != nil {
		return zero, err
	}
	if err := checkRequired(value); err != nil {
		return zero, err
	}
	b, err := json.Marshal(value)
	if err != nil {
		return zero, fmt.Errorf("yaml_strict: cannot convert document")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	var cfg Config
	jd := json.NewDecoder(strings.NewReader(string(b)))
	jd.DisallowUnknownFields()
	if err := jd.Decode(&cfg); err != nil {
		return zero, fmt.Errorf("yaml_strict: decode: %s", safeDecodeError(err))
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := validateConfig(cfg, env); err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return cfg, nil
}

func safeDecodeError(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, ": "); i >= 0 {
		return msg[i+2:]
	}
	return msg
}

func checkDocument(doc yaml.Node) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0] == nil {
		return fmt.Errorf("root: expected one non-empty YAML document")
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("root: expected mapping")
	}
	return nil
}

var decimalInteger = regexp.MustCompile(`^-?[0-9]+$`)

func yamlValue(node *yaml.Node, path string, active map[*yaml.Node]bool) (any, error) {
	if node == nil {
		return nil, fmt.Errorf("%s: null is not allowed", path)
	}
	if active[node] {
		return nil, fmt.Errorf("yaml_strict: recursive alias at %s", path)
	}
	active[node] = true
	defer delete(active, node)
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return nil, fmt.Errorf("yaml_strict: recursive alias at %s", path)
		}
		return yamlValue(node.Alias, path, active)
	}
	switch node.Kind {
	case yaml.MappingNode:
		out := make(map[string]any, len(node.Content)/2)
		seen := make(map[string]bool)
		merged := make(map[string]bool)
		for i := 0; i < len(node.Content); i += 2 {
			keyNode, valueNode := node.Content[i], node.Content[i+1]
			if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" || keyNode.Value == "<<" {
				if keyNode.Kind != yaml.ScalarNode || keyNode.Value != "<<" {
					return nil, fmt.Errorf("yaml_strict: %s: mapping key must be a string", path)
				}
				maps, err := mergeMaps(valueNode, path, active)
				if err != nil {
					return nil, err
				}
				for k, v := range maps {
					if merged[k] || seen[k] {
						return nil, fmt.Errorf("yaml_strict: %s.%s: merge collision", path, k)
					}
					merged[k], out[k] = true, v
				}
				continue
			}
			key := keyNode.Value
			if seen[key] || merged[key] {
				return nil, fmt.Errorf("yaml_strict: %s.%s: duplicate or merge-overridden key", path, key)
			}
			seen[key] = true
			v, err := yamlValue(valueNode, path+"."+key, active)
			if err != nil {
				return nil, err
			}
			out[key] = v
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, len(node.Content))
		for i, child := range node.Content {
			v, err := yamlValue(child, fmt.Sprintf("%s[%d]", path, i), active)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return nil, fmt.Errorf("%s: null is not allowed", path)
		}
		if node.Tag != "!!str" && node.Tag != "!!bool" && node.Tag != "!!int" && node.Tag != "!!float" {
			return nil, fmt.Errorf("yaml_strict: %s: custom YAML tags are not allowed", path)
		}
		switch node.Tag {
		case "!!str":
			return node.Value, nil
		case "!!bool":
			if node.Value != "true" && node.Value != "false" {
				return nil, fmt.Errorf("%s: invalid boolean", path)
			}
			return node.Value == "true", nil
		case "!!int":
			if !decimalInteger.MatchString(node.Value) {
				return nil, fmt.Errorf("%s: integer must be decimal", path)
			}
			if strings.HasPrefix(node.Value, "-") {
				if _, err := strconv.ParseInt(node.Value, 10, 64); err != nil {
					return nil, fmt.Errorf("%s: integer out of range", path)
				}
			} else if _, err := strconv.ParseUint(node.Value, 10, 64); err != nil {
				return nil, fmt.Errorf("%s: integer out of range", path)
			}
			return json.Number(node.Value), nil
		case "!!float":
			return nil, fmt.Errorf("%s: floating point values are not allowed", path)
		default:
			return nil, fmt.Errorf("yaml_strict: %s: unsupported YAML tag", path)
		}
	default:
		return nil, fmt.Errorf("yaml_strict: %s: unsupported YAML node", path)
	}
}

func mergeMaps(node *yaml.Node, path string, active map[*yaml.Node]bool) (map[string]any, error) {
	if node == nil {
		return nil, fmt.Errorf("yaml_strict: %s: invalid merge value", path)
	}
	// Mappings are guarded by yamlValue; aliases and merge sequences recurse here.
	if node.Kind == yaml.AliasNode || node.Kind == yaml.SequenceNode {
		if active[node] {
			return nil, fmt.Errorf("yaml_strict: recursive alias at %s", path)
		}
		active[node] = true
		defer delete(active, node)
	}
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return nil, fmt.Errorf("yaml_strict: %s: invalid merge alias", path)
		}
		return mergeMaps(node.Alias, path, active)
	}
	if node.Kind == yaml.SequenceNode {
		out := map[string]any{}
		for _, child := range node.Content {
			m, err := mergeMaps(child, path, active)
			if err != nil {
				return nil, err
			}
			for k, v := range m {
				if _, exists := out[k]; exists {
					return nil, fmt.Errorf("yaml_strict: %s.%s: merge collision", path, k)
				}
				out[k] = v
			}
		}
		return out, nil
	}
	v, err := yamlValue(node, path, active)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("yaml_strict: %s: merge value must be a mapping", path)
	}
	return m, nil
}

func checkRequired(value any) error {
	root, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("root: expected mapping")
	}
	required := map[string][]string{
		"root":       {"version", "management", "webhooks", "docker", "storage", "nginx", "timing", "sampling", "services"},
		"management": {"listen", "token_env"}, "webhooks": {"listen", "allowed_cidrs", "git_secret_env", "dedup_window", "max_body_bytes"},
		"docker": {"host", "network"}, "storage": {"path", "busy_timeout_ms", "max_read_connections"},
		"nginx":    {"container", "host_config_dir", "container_config_dir", "traffic_url", "targets_dir"},
		"timing":   {"max_request_duration", "app_shutdown_timeout", "drain_timeout", "docker_stop_timeout", "observe_duration", "scrape_interval", "eval_interval", "alert_for", "group_wait", "delivery_margin", "cooldown", "failure_threshold"},
		"sampling": {"interval", "capacity", "max_bytes"},
		"service":  {"name", "repository", "context_dir", "dockerfile", "branches", "image_prefix", "memory_bytes", "memory_swap_bytes", "container_port", "fault_modes", "probe"},
		"probe":    {"kind", "path", "single_timeout", "interval", "success_threshold", "precheck_timeout"},
	}
	for _, k := range required["root"] {
		if _, exists := root[k]; !exists {
			return fmt.Errorf("%s: required field missing", k)
		}
	}
	for _, name := range []string{"management", "webhooks", "docker", "storage", "nginx", "timing", "sampling"} {
		if err := checkMapRequired(root[name], name, required[name]); err != nil {
			return err
		}
	}
	services, ok := root["services"].([]any)
	if !ok {
		return fmt.Errorf("services: expected array")
	}
	for i, raw := range services {
		if err := checkMapRequired(raw, fmt.Sprintf("services[%d]", i), required["service"]); err != nil {
			return err
		}
		svc := raw.(map[string]any)
		if err := checkMapRequired(svc["probe"], fmt.Sprintf("services[%d].probe", i), required["probe"]); err != nil {
			return err
		}
	}
	return nil
}

func checkKnownFields(value any) error {
	root, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("root: expected mapping")
	}
	allowedRoot := map[string]bool{"version": true, "management": true, "webhooks": true, "docker": true, "storage": true, "nginx": true, "timing": true, "sampling": true, "services": true}
	if err := checkObjectKeys(root, "root", allowedRoot); err != nil {
		return err
	}
	allowed := map[string]map[string]bool{
		"management": {"listen": true, "token_env": true},
		"webhooks":   {"listen": true, "allowed_cidrs": true, "git_secret_env": true, "dedup_window": true, "max_body_bytes": true},
		"docker":     {"host": true, "network": true},
		"storage":    {"path": true, "busy_timeout_ms": true, "max_read_connections": true},
		"nginx":      {"container": true, "host_config_dir": true, "container_config_dir": true, "traffic_url": true, "targets_dir": true},
		"timing":     {"max_request_duration": true, "app_shutdown_timeout": true, "drain_timeout": true, "docker_stop_timeout": true, "observe_duration": true, "scrape_interval": true, "eval_interval": true, "alert_for": true, "group_wait": true, "delivery_margin": true, "cooldown": true, "failure_threshold": true},
		"sampling":   {"interval": true, "capacity": true, "max_bytes": true},
		"service":    {"name": true, "repository": true, "context_dir": true, "dockerfile": true, "branches": true, "image_prefix": true, "memory_bytes": true, "memory_swap_bytes": true, "container_port": true, "fault_modes": true, "probe": true},
		"probe":      {"kind": true, "path": true, "single_timeout": true, "interval": true, "success_threshold": true, "precheck_timeout": true},
	}
	for _, name := range []string{"management", "webhooks", "docker", "storage", "nginx", "timing", "sampling"} {
		if m, ok := root[name].(map[string]any); ok {
			if err := checkObjectKeys(m, name, allowed[name]); err != nil {
				return err
			}
		}
	}
	services, ok := root["services"].([]any)
	if !ok {
		return nil
	}
	for i, raw := range services {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path := fmt.Sprintf("services[%d]", i)
		if err := checkObjectKeys(m, path, allowed["service"]); err != nil {
			return err
		}
		if p, ok := m["probe"].(map[string]any); ok {
			if err := checkObjectKeys(p, path+".probe", allowed["probe"]); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkObjectKeys(object map[string]any, path string, allowed map[string]bool) error {
	for key := range object {
		if !allowed[key] {
			return fmt.Errorf("%s.%s: unknown field", path, key)
		}
	}
	return nil
}

func checkMapRequired(raw any, path string, fields []string) error {
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: expected object", path)
	}
	for _, field := range fields {
		if _, exists := m[field]; !exists {
			return fmt.Errorf("%s.%s: required field missing", path, field)
		}
	}
	return nil
}

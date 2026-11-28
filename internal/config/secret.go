package config

import (
	"github.com/gazon1/quota-router/internal/settings"

	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"

	"github.com/knadh/koanf/v2"
)

// Secret is defined in internal/settings; config keeps Secret-file loading
// and config-file rejection behavior.

// loadSecretFiles applies values mounted as files so a container can use
// Docker/Kubernetes secrets instead of environment values: an environment
// variable ending in _FILE names a readable file whose trimmed contents become
// the setting. For example
// QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE=/run/secrets/minimax_api_key
// sets providers.minimax.api_key. Only Secret fields are accepted, so no
// arbitrary variable is ever read as a path; the file must exist and be
// readable, and its path is never used as the value itself. A plain variable
// that is already set wins, so an unusable file never fails a configured value.
//
// The name of a _FILE variable is normalized like any other environment name:
// the case is folded and a hyphen in one segment is written as _H_, so
// QUOTA_ROUTER_PROVIDERS__MY_H_PROVIDER__API_KEY_FILE sets
// providers.my-provider.api_key.
func loadSecretFiles(k *koanf.Koanf, src []string) error {
	allowed := secretPaths()
	for _, kv := range src {
		name, path, ok := strings.Cut(kv, "=")
		if !ok || path == "" || name == ConfigFileEnv || !strings.HasPrefix(name, EnvPrefix) || !strings.HasSuffix(name, "_FILE") {
			continue
		}
		key := secretKey(name)
		// The allowlist is checked first: a _FILE naming a non-secret setting is
		// a configuration mistake and stays an error even when its plain
		// counterpart is set, so it never goes silent.
		if !matches(allowed, key) {
			return fmt.Errorf("%s: not a secret setting; only %s can be set from a file", name, strings.Join(setKeys(allowed), ", "))
		}
		if envKeySet(src, key) {
			continue // the plain variable overrides this file
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := k.Set(key, strings.TrimSpace(string(b))); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// secretKey returns the configuration key a _FILE variable addresses. It is
// the plain counterpart of the variable name, normalized the way the ordinary
// loader normalizes an environment name: the case is folded and the _H_
// escape is decoded per segment.
func secretKey(name string) string {
	raw := strings.TrimSuffix(strings.TrimPrefix(name, EnvPrefix), "_FILE")
	return strings.Join(decodeEnvHyphens(strings.ToLower(raw)), ".")
}

// envKeySet reports whether a plain environment variable sets the given
// configuration key. The comparison uses the same normalization as the
// ordinary loader, so a mixed-case spelling of the plain variable still
// overrides its _FILE counterpart.
func envKeySet(src []string, key string) bool {
	for _, kv := range src {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || value == "" || !strings.HasPrefix(name, EnvPrefix) || name == ConfigFileEnv || strings.HasSuffix(name, "_FILE") {
			continue
		}
		raw := strings.ToLower(strings.TrimPrefix(name, EnvPrefix))
		if strings.Join(decodeEnvHyphens(raw), ".") == key {
			return true
		}
	}
	return false
}

// secretPaths lists every Secret field path, e.g. auth.token. Map values such as
// providers.<name>.api_key are listed under their wildcard parent.
func secretPaths() map[string]bool {
	paths := map[string]bool{}
	var walk func(t reflect.Type, prefix string)
	walk = func(t reflect.Type, prefix string) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("koanf"), ",")[0]
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			switch f.Type.Kind() {
			case reflect.Struct:
				walk(f.Type, prefix+name+".")
			case reflect.Map:
				if f.Type.Elem().Kind() == reflect.Struct {
					walk(f.Type.Elem(), prefix+name+".*.")
				}
			default:
				if f.Type == reflect.TypeOf(settings.Secret("")) {
					paths[prefix+name] = true
				}
			}
		}
	}
	walk(reflect.TypeOf(Config{}), "")
	return paths
}

// matches reports whether key is a listed path, treating * as one level.
func matches(m map[string]bool, key string) bool {
	if m[key] {
		return true
	}
	parts := strings.Split(key, ".")
	for p := range m {
		pattern := strings.Split(p, ".")
		if len(pattern) != len(parts) {
			continue
		}
		ok := true
		for i := range pattern {
			if pattern[i] != "*" && pattern[i] != parts[i] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func setKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rejectSecretsInFile keeps credentials out of a committed artifact: the config
// file may be copied into a deployment or a repository, so a Secret there is a
// startup error that names the setting, never the value. Use the environment or
// a mounted secret file instead.
func rejectSecretsInFile(k *koanf.Koanf, path string) error {
	allowed := secretPaths()
	for _, key := range k.Keys() {
		if !matches(allowed, key) || k.Get(key) == nil {
			continue
		}
		return fmt.Errorf("config file %s: %s must not be set there; use the environment or a mounted secret file", path, key)
	}
	return nil
}

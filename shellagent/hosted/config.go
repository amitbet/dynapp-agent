package hosted

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// configFile is config.json: {values:{...}}.
type configFile struct {
	Values map[string]any `json:"values"`
}

func readConfigFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var file configFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("config.json is invalid: %w", err)
	}
	if file.Values == nil {
		file.Values = map[string]any{}
	}
	return file.Values, nil
}

func writeConfigFile(path string, values map[string]any) error {
	if values == nil {
		values = map[string]any{}
	}
	data, err := json.MarshalIndent(configFile{Values: values}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// effectiveConfig applies defaults and drops stored values the schema no
// longer accepts (after an update). Secrets are included.
func effectiveConfig(schema []ConfigField, stored map[string]any) map[string]any {
	result := map[string]any{}
	for _, field := range schema {
		if value, ok := stored[field.Key]; ok {
			if normalized, err := field.normalize(value); err == nil {
				result[field.Key] = normalized
				continue
			}
		}
		if field.Default != nil && !field.ownerOnly() {
			result[field.Key] = field.Default
		} else {
			switch field.Type {
			case "string", "secret":
				result[field.Key] = ""
			case "boolean":
				result[field.Key] = false
			case "number":
				result[field.Key] = float64(0)
			case "enum":
				result[field.Key] = field.Values[0]
			case "paths":
				result[field.Key] = []string{}
			}
		}
	}
	return result
}

// ownerOnly reports config entries whose value only the machine owner may
// set (never a package default): `paths` folder grants and ffmpegPath.
func (field ConfigField) ownerOnly() bool {
	return field.Type == "paths" || field.Key == FFmpegPathConfigKey
}

// ConfigView is the getConfig / setConfig result.
type ConfigView struct {
	Schema     []ConfigField  `json:"schema"`
	Values     map[string]any `json:"values"`
	SecretsSet []string       `json:"secretsSet"`
}

func configView(schema []ConfigField, stored map[string]any) ConfigView {
	effective := effectiveConfig(schema, stored)
	view := ConfigView{Schema: append([]ConfigField{}, schema...), Values: map[string]any{}, SecretsSet: []string{}}
	for _, field := range schema {
		if field.Type == "secret" {
			if text, _ := stored[field.Key].(string); text != "" {
				view.SecretsSet = append(view.SecretsSet, field.Key)
			}
			continue
		}
		view.Values[field.Key] = effective[field.Key]
	}
	sort.Strings(view.SecretsSet)
	return view
}

// mergeConfig validates updates against schema and returns the new stored
// values. A null value resets a key to its default (or unsets a secret).
func mergeConfig(schema []ConfigField, stored, updates map[string]any) (map[string]any, error) {
	fields := map[string]ConfigField{}
	for _, field := range schema {
		fields[field.Key] = field
	}
	result := map[string]any{}
	for key, value := range stored {
		if _, ok := fields[key]; ok {
			result[key] = value
		}
	}
	keys := make([]string, 0, len(updates))
	for key := range updates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		field, ok := fields[key]
		if !ok {
			return nil, fmt.Errorf("unknown config key %q", key)
		}
		value := updates[key]
		if value == nil {
			delete(result, key)
			continue
		}
		normalized, err := field.normalize(value)
		if err != nil {
			return nil, fmt.Errorf("%s %v", field.Label, err)
		}
		result[key] = normalized
	}
	return result, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		// Windows cannot rename over an open file; retry after removing.
		_ = os.Remove(path)
		return os.Rename(name, path)
	}
	return nil
}

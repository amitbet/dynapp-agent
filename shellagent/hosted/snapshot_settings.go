package hosted

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
)

type snapshotSetting struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type SettingsSuggestion struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value any    `json:"value"`
}

type SettingsReview struct {
	Suggestions    []SettingsSuggestion `json:"suggestions,omitempty"`
	Skipped        []string             `json:"skipped,omitempty"`
	MissingSecrets []string             `json:"missingSecrets,omitempty"`
}

// Apply this policy on both ends. An uploaded archive is untrusted and a
// config key may have gained authority in a newer version of the package.
func (spec *Spec) portable(field ConfigField) bool {
	return field.Type != "secret" && !slices.Contains(spec.NetConfigKeys(), field.Key) &&
		(spec.HTTP == nil || spec.HTTP.LANConfigKey != field.Key)
}

func (s *server) snapshotSettings() (map[string]snapshotSetting, error) {
	spec := s.packageSpec().Server
	stored, err := readConfigFile(filepath.Join(s.dir, "config.json"))
	if err != nil {
		return nil, err
	}
	values := effectiveConfig(spec.Config, stored)
	settings := map[string]snapshotSetting{}
	for _, field := range spec.Config {
		if spec.portable(field) {
			settings[field.Key] = snapshotSetting{field.Type, values[field.Key]}
		}
	}
	return settings, nil
}

func validLocalSetting(value any) bool {
	switch v := value.(type) {
	case []string:
		for _, p := range v {
			if !filepath.IsAbs(p) || validateNamespace(p, nil, runtime.GOOS) != nil {
				return false
			}
			info, err := os.Stat(p)
			if err != nil || !info.IsDir() {
				return false
			}
		}
		return len(v) > 0
	case string:
		_, err := validToolPath(v)
		return err == nil
	}
	return false
}

func (s *server) applySnapshotSettings(settings map[string]snapshotSetting, review *SettingsReview) error {
	if settings == nil {
		return nil
	}
	spec := s.packageSpec().Server
	path := filepath.Join(s.dir, "config.json")
	stored, err := readConfigFile(path)
	if err != nil {
		return err
	}
	current := effectiveConfig(spec.Config, stored)
	updates := map[string]any{}
	for _, field := range spec.Config {
		if field.Type == "secret" && current[field.Key] == "" {
			review.MissingSecrets = append(review.MissingSecrets, field.Label)
		}
		item, ok := settings[field.Key]
		if !ok || !spec.portable(field) {
			continue
		}
		value, err := field.normalize(item.Value)
		if item.Type != field.Type || err != nil {
			review.Skipped = append(review.Skipped, field.Label)
			continue
		}
		if reflect.DeepEqual(value, current[field.Key]) {
			continue
		}
		if field.ownerOnly() {
			if validLocalSetting(value) {
				review.Suggestions = append(review.Suggestions, SettingsSuggestion{field.Key, field.Label, value})
			} else {
				review.Skipped = append(review.Skipped, field.Label)
			}
			continue
		}
		updates[field.Key] = value
	}
	if len(updates) == 0 {
		return nil
	}
	// data.previous is the commit marker for both files. Keep the rollback
	// copy private on this host, outside data and the portable archive.
	if err = writeConfigFile(filepath.Join(s.dir, "config.previous"), stored); err != nil {
		return err
	}
	for k, v := range updates {
		stored[k] = v
	}
	return writeConfigFile(path, stored)
}

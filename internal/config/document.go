package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
	worktreetemplate "go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

const sanitizeCharsKey = "naming.sanitize_chars"

// configDocument is a config file with the user's own keys. Viper lower-cases
// keys and splits them at dots, so kwt reads settings through Viper but edits
// this form.
type configDocument map[string]any

func parseConfigDocument(data []byte) (configDocument, error) {
	document := map[string]any{}
	if err := toml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	return document, nil
}

func (d configDocument) encode() ([]byte, error) {
	data, err := toml.Marshal(map[string]any(d))
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return data, nil
}

// Set replaces one setting. It reuses an existing key that differs only in
// case, because kwt reads both spellings as the same setting.
func (d configDocument) Set(key string, value any) error {
	table, name, err := d.locate(key, true)
	if err != nil {
		return err
	}
	table[name] = value
	return nil
}

// locate returns the table that holds key and the spelling key has there. The
// table is nil when it is missing and create is false.
func (d configDocument) locate(key string, create bool) (map[string]any, string, error) {
	setting := resolveSetting(key)
	table := map[string]any(d)
	last := len(setting.path) - 1
	for _, segment := range setting.path[:last] {
		name, err := existingKey(table, segment)
		if err != nil {
			return nil, "", err
		}
		value, exists := table[name]
		if !exists {
			if !create {
				return nil, "", nil
			}
			value = map[string]any{}
			table[name] = value
		}
		next, ok := value.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("%s is not a table in the config file", name)
		}
		table = next
	}
	if setting.caseSensitive {
		return table, setting.path[last], nil
	}
	name, err := existingKey(table, setting.path[last])
	return table, name, err
}

// entries returns the raw tables of a registry such as projects.
func (d configDocument) entries(key string) ([]map[string]any, error) {
	name, err := existingKey(d, key)
	if err != nil {
		return nil, err
	}
	if d[name] == encodedEmptyList {
		return nil, nil
	}
	var entries []map[string]any
	if err := mapstructure.WeakDecode(d[name], &entries); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", key, err)
	}
	return entries, nil
}

// existingKey returns the spelling of name that table already uses, or name
// itself. Two spellings of one name are an error: kwt cannot tell which one a
// reader uses.
func existingKey(table map[string]any, name string) (string, error) {
	var found []string
	for key := range table {
		if strings.EqualFold(key, name) {
			found = append(found, key)
		}
	}
	switch len(found) {
	case 0:
		return name, nil
	case 1:
		return found[0], nil
	default:
		slices.Sort(found)
		return "", fmt.Errorf("the config file has keys that differ only in case: %s; keep one", strings.Join(found, ", "))
	}
}

// setEntryField updates one field of a registry entry, keeping the spelling
// the entry already uses.
func setEntryField(entry map[string]any, name string, value any) {
	for key := range entry {
		if key != name && strings.EqualFold(key, name) {
			if _, exact := entry[name]; !exact {
				entry[key] = value
				return
			}
		}
	}
	entry[name] = value
}

// setting is a dotted key resolved against the configuration model.
type setting struct {
	path []string
	// kind is nil for a key kwt does not know.
	kind reflect.Type
	// caseSensitive marks a naming.sanitize_chars rule, whose name is literal
	// text rather than a setting name.
	caseSensitive bool
}

func resolveSetting(key string) setting {
	resolved := setting{kind: reflect.TypeFor[models.Config]()}
	rest := key
	for {
		switch {
		case resolved.kind != nil && resolved.kind.Kind() == reflect.Map:
			resolved.caseSensitive = strings.Join(resolved.path, ".") == sanitizeCharsKey
			resolved.path = append(resolved.path, rest)
			resolved.kind = resolved.kind.Elem()
			return resolved
		case resolved.kind != nil && resolved.kind.Kind() == reflect.Struct:
			name, remainder, more := strings.Cut(rest, ".")
			known, kind := settingField(resolved.kind, name)
			resolved.path = append(resolved.path, known)
			resolved.kind = kind
			if !more {
				return resolved
			}
			rest = remainder
		default:
			resolved.kind = nil
			resolved.path = append(resolved.path, strings.Split(rest, ".")...)
			return resolved
		}
	}
}

func settingField(owner reflect.Type, name string) (string, reflect.Type) {
	for field := range owner.Fields() {
		if tag := field.Tag.Get("mapstructure"); tag != "-" && strings.EqualFold(tag, name) {
			return tag, field.Type
		}
	}
	return name, nil
}

// KnownSetting reports whether key names a setting kwt reads.
func KnownSetting(key string) bool {
	return resolveSetting(key).kind != nil || strings.EqualFold(key, trustedMergeDriversKey)
}

// parseValue converts command-line text to the type of the setting.
func (s setting) parseValue(key, text string) (any, error) {
	if s.kind == nil {
		if text == "true" || text == "false" {
			return text == "true", nil
		}
		if number, err := strconv.Atoi(text); err == nil {
			return number, nil
		}
		return text, nil
	}
	if s.kind == reflect.TypeFor[time.Duration]() {
		if _, err := time.ParseDuration(text); err != nil {
			return nil, fmt.Errorf("%s must be a duration such as 2h, not %q", key, text)
		}
		return text, nil
	}
	switch s.kind.Kind() {
	case reflect.Bool:
		value, err := strconv.ParseBool(text)
		if err != nil {
			return nil, fmt.Errorf("%s must be true or false, not %q", key, text)
		}
		return value, nil
	case reflect.String:
		return text, nil
	default:
		return nil, fmt.Errorf("%s holds more than one value; edit it in the config file", key)
	}
}

// applySetting edits document after checking that the value fits the setting.
// load turns an encoded document into the configuration kwt would use.
func applySetting(
	document configDocument,
	key, text string,
	load func([]byte) (*models.Config, error),
) error {
	resolved := resolveSetting(key)
	if slices.Contains(resolved.path, "") {
		return fmt.Errorf("configuration key %q has an empty part", key)
	}
	value, err := resolved.parseValue(key, text)
	if err != nil {
		return err
	}
	table, name, err := document.locate(key, false)
	if err != nil {
		return err
	}
	switch table[name].(type) {
	case map[string]any, []any:
		return fmt.Errorf("%s holds more than one value; edit it in the config file", key)
	}

	loadDocument := func(d configDocument) (*models.Config, error) {
		data, err := d.encode()
		if err != nil {
			return nil, err
		}
		return load(data)
	}
	_, brokenBefore := loadDocument(document)
	if err := document.Set(key, value); err != nil {
		return err
	}
	result, err := loadDocument(document)
	if err != nil {
		if brokenBefore == nil {
			return err
		}
		// Another setting was already invalid. Judge this one alone, so that
		// invalid settings can be corrected one at a time.
		alone := configDocument{}
		if err := alone.Set(key, value); err != nil {
			return err
		}
		if _, err := loadDocument(alone); err != nil {
			return err
		}
	}

	switch strings.Join(resolved.path, ".") {
	case "naming.template":
		_, err := worktreetemplate.New(text, nil)
		return err
	case "layouts.default":
		if result != nil && text != "" && text != tmux.BlankLayoutName {
			_, err := tmux.FindPreset(result.Layouts, text)
			return err
		}
	}
	return nil
}

// loadSettings replaces target's config layer with the settings in data.
func loadSettings(target *viper.Viper, settings configDocument) error {
	target.SetConfigType(configType)
	if err := target.ReadConfig(strings.NewReader("")); err != nil {
		return err
	}
	if err := keepLiteralSanitizeRules(settings); err != nil {
		return err
	}
	return target.MergeConfigMap(settings)
}

// keepLiteralSanitizeRules stores the replacement rules as a map[string]string,
// which Viper treats as one opaque value. It would lower-case the characters in
// a map[string]any and split a "." rule into nested tables.
func keepLiteralSanitizeRules(settings configDocument) error {
	for section, value := range settings {
		table, ok := value.(map[string]any)
		if !ok || !strings.EqualFold(section, "naming") {
			continue
		}
		for name, value := range table {
			if !strings.EqualFold(name, "sanitize_chars") {
				continue
			}
			var rules map[string]string
			if err := mapstructure.WeakDecode(value, &rules); err != nil {
				return fmt.Errorf("%s: %w", sanitizeCharsKey, err)
			}
			table[name] = rules
		}
	}
	return nil
}

// localSetting returns the value a repository-local key gives target. Local
// replacement rules override the global ones character by character.
func localSetting(target, local *viper.Viper, key string) any {
	value := local.Get(key)
	if rules, ok := value.(map[string]string); ok {
		merged := maps.Clone(target.GetStringMapString(key))
		maps.Copy(merged, rules)
		return merged
	}
	return value
}

func newLocalViper(data []byte) (*viper.Viper, error) {
	settings, err := parseConfigDocument(data)
	if err != nil {
		return nil, err
	}
	local := viper.New()
	return local, loadSettings(local, settings)
}

// loadGlobalSettings loads a global config file into target. Values that an
// older kwt wrote, or that were left blank, yield to the defaults.
func loadGlobalSettings(target *viper.Viper, data []byte) error {
	settings, err := parseConfigDocument(data)
	if err != nil {
		return err
	}
	for section, value := range settings {
		if strings.EqualFold(section, "projects") && value == encodedEmptyList {
			delete(settings, section)
		}
		table, ok := value.(map[string]any)
		if !ok {
			continue
		}
		maps.DeleteFunc(table, func(name string, value any) bool {
			text, ok := value.(string)
			if !ok {
				return false
			}
			text = strings.TrimSpace(text)
			switch strings.ToLower(section) {
			case "agents":
				return text == "" && defaultAgents()[strings.ToLower(name)] != ""
			case "naming":
				return strings.EqualFold(name, "template") && text == legacyDefaultNamingTemplate
			}
			return false
		})
	}
	return loadSettings(target, settings)
}

// readGlobalData returns the global config file, or the starter config when
// there is none.
func readGlobalData(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return []byte(defaultConfigTOML()), nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read config: %w", err)
	}
	return data, nil
}

// SetGlobal checks a value and writes it to the global config file.
func SetGlobal(key, value string) error {
	configPath := filepath.Join(getConfigDir(), configName+"."+configType)
	_, err := (globalConfigStore{path: configPath}).mutate(
		func(document configDocument) (bool, error) {
			return true, applySetting(document, key, value, func(data []byte) (*models.Config, error) {
				global := viper.New()
				if err := loadGlobalSettings(global, data); err != nil {
					return nil, err
				}
				applyGlobalDefaults(global)
				return configFromViper(global, false, false, nil)
			})
		},
	)
	return err
}

// SetLocal checks a value and writes it to .kwt.toml in the working directory.
func SetLocal(key, value string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}
	path := filepath.Join(cwd, localConfigName+"."+configType)
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to read local config: %w", err)
	}
	document, err := parseConfigDocument(data)
	if err != nil {
		return fmt.Errorf("failed to read local config %s: %w", path, err)
	}
	globalPath := filepath.Join(getConfigDir(), configName+"."+configType)
	if err := applySetting(document, key, value, func(data []byte) (*models.Config, error) {
		local, err := newLocalViper(data)
		if err != nil {
			return nil, err
		}
		if err := resolveTargetLocalPaths(local, cwd); err != nil {
			return nil, err
		}
		effective, err := readGlobalViper(globalPath)
		if err != nil {
			return nil, err
		}
		applyGlobalDefaults(effective)
		mergeRequestLocal(effective, local)
		return configFromViper(effective, false, false, nil)
	}); err != nil {
		return err
	}
	encoded, err := document.encode()
	if err != nil {
		return err
	}
	return writeConfigFile(path, 0o644, encoded)
}

// GetValue retrieves a configuration value by key, or nil when it has none.
func GetValue(key string) any {
	resolved := resolveSetting(key)
	var value any = AllSettings()
	for index, name := range resolved.path {
		table, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		if !resolved.caseSensitive || index < len(resolved.path)-1 {
			name = strings.ToLower(name)
		}
		value = table[name]
	}
	return value
}

// AllSettings returns all configuration settings.
func AllSettings() map[string]any {
	settings := viper.AllSettings()
	if naming, ok := settings["naming"].(map[string]any); ok {
		if rules, ok := naming["sanitize_chars"].(map[string]string); ok {
			listed := make(map[string]any, len(rules))
			for name, replacement := range rules {
				listed[name] = replacement
			}
			naming["sanitize_chars"] = listed
		}
	}
	return settings
}

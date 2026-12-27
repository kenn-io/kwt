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
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
)

const (
	agentsKey        = "agents"
	sanitizeCharsKey = "naming.sanitize_chars"
)

// configDocument is a config file with the user's own keys. Viper lower-cases
// keys and splits them at dots, so kwt reads settings through Viper but edits
// this form.
type configDocument map[string]any

func parseConfigDocument(data []byte) (configDocument, error) {
	document := map[string]any{}
	err := toml.Unmarshal(data, &document)
	if syntax, ok := errors.AsType[*toml.DecodeError](err); ok {
		line, _ := syntax.Position()
		err = fmt.Errorf("line %d: %w", line, err)
	}
	return document, err
}

// inspect returns the keys kwt does not know, sorted. It fails on a duration
// without a unit: a bare number would be read as nanoseconds.
func (d configDocument) inspect() ([]string, error) {
	unknown := map[string]bool{}
	var visit func(path string, value any, kind reflect.Type) error
	visit = func(path string, value any, kind reflect.Type) error {
		switch {
		case kind == reflect.TypeFor[time.Duration]():
			valid := value == int64(0)
			if text, ok := value.(string); ok {
				_, err := time.ParseDuration(text)
				valid = err == nil
			}
			if !valid {
				return fmt.Errorf(`%s must be a duration with a unit, for example "30s", not %#v`, path, value)
			}
		case kind.Kind() == reflect.Slice:
			entries, _ := value.([]any)
			for _, entry := range entries {
				if err := visit(path, entry, kind.Elem()); err != nil {
					return err
				}
			}
		case kind.Kind() == reflect.Struct:
			table, _ := value.(map[string]any)
			for name, child := range table {
				key := strings.TrimPrefix(path+"."+name, ".")
				childKind := fieldKind(kind, name)
				if childKind == nil {
					unknown[key] = true
				} else if err := visit(key, child, childKind); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit("", map[string]any(d), reflect.TypeFor[models.Config]())
	return slices.Sorted(maps.Keys(unknown)), err
}

// spelling returns the key that table already uses for name, ignoring case as
// Viper does, or name itself.
func spelling(table map[string]any, name string) string {
	if _, exact := table[name]; exact {
		return name
	}
	for key := range table {
		if strings.EqualFold(key, name) {
			return key
		}
	}
	return name
}

// onlySpelling is spelling for a key about to be edited. It fails when the
// table spells name in more than one way: kwt reads one of them at random, so
// an edit could go to the wrong one or drop the other.
func onlySpelling(table map[string]any, name string) (string, error) {
	var found []string
	for key := range table {
		if strings.EqualFold(key, name) {
			found = append(found, key)
		}
	}
	if len(found) > 1 {
		slices.Sort(found)
		return "", fmt.Errorf(
			"the config file has keys that differ only in case (%s); keep one",
			strings.Join(found, ", "),
		)
	}
	return spelling(table, name), nil
}

func (d configDocument) section(name string) map[string]any {
	table, _ := d[spelling(d, name)].(map[string]any)
	return table
}

// entries returns the raw tables of a registry such as projects.
func (d configDocument) entries(name string) ([]map[string]any, error) {
	key, err := onlySpelling(d, name)
	if err != nil {
		return nil, err
	}
	value := d[key]
	if value == encodedEmptyList {
		return nil, nil
	}
	var entries []map[string]any
	if err := mapstructure.WeakDecode(value, &entries); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", name, err)
	}
	return entries, nil
}

// Set replaces one setting and leaves every other key as it is.
func (d configDocument) Set(key string, value any) error {
	target, err := resolveSetting(key)
	if err != nil {
		return err
	}
	table, name, err := d.locate(target)
	if err == nil {
		table[name] = value
	}
	return err
}

// locate returns the table that holds a setting, creating it if needed, and
// the setting's name there.
func (d configDocument) locate(target setting) (map[string]any, string, error) {
	table := map[string]any(d)
	last := len(target.path) - 1
	for _, segment := range target.path[:last] {
		name, err := onlySpelling(table, segment)
		if err != nil {
			return nil, "", err
		}
		if table[name] == nil {
			table[name] = map[string]any{}
		}
		next, ok := table[name].(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("%s is not a table in the config file", name)
		}
		table = next
	}
	if target.literalName {
		return table, target.path[last], nil
	}
	name, err := onlySpelling(table, target.path[last])
	return table, name, err
}

// setting is a dotted key resolved against the configuration model.
type setting struct {
	path []string
	// kind is nil for a key kwt does not know.
	kind reflect.Type
	// literalName marks a naming.sanitize_chars rule, whose name is
	// case-sensitive text rather than a setting name.
	literalName bool
}

func resolveSetting(key string) (setting, error) {
	resolved := setting{kind: reflect.TypeFor[models.Config]()}
	for rest, more := key, true; more; {
		name := rest
		switch {
		case resolved.kind != nil && resolved.kind.Kind() == reflect.Map:
			resolved.literalName = strings.EqualFold(strings.Join(resolved.path, "."), sanitizeCharsKey)
			resolved.kind = resolved.kind.Elem()
			more = false
		case resolved.kind == nil || resolved.kind.Kind() == reflect.Struct:
			name, rest, more = strings.Cut(rest, ".")
			resolved.kind = fieldKind(resolved.kind, name)
		default:
			return setting{}, fmt.Errorf("%s has no settings below it", strings.Join(resolved.path, "."))
		}
		if name == "" {
			return setting{}, fmt.Errorf("configuration key %q has an empty part", key)
		}
		resolved.path = append(resolved.path, name)
	}
	return resolved, nil
}

// pullRequestSettings is the one section that LoadTrustedMergeDrivers reads
// instead of models.Config, so that a mistake in it stops only imports.
type pullRequestSettings struct {
	TrustedMergeDrivers []string `mapstructure:"trusted_merge_drivers"`
}

func fieldKind(owner reflect.Type, name string) reflect.Type {
	if owner == nil {
		return nil
	}
	if owner == reflect.TypeFor[models.Config]() && strings.EqualFold(name, "pull_request") {
		return reflect.TypeFor[pullRequestSettings]()
	}
	for field := range owner.Fields() {
		if tag := field.Tag.Get("mapstructure"); tag != "-" && strings.EqualFold(tag, name) {
			return field.Type
		}
	}
	return nil
}

// KnownSetting reports whether key names a setting in the configuration model.
func KnownSetting(key string) bool {
	resolved, err := resolveSetting(key)
	return err == nil && resolved.kind != nil
}

// parseValue converts command-line text to the type of the setting.
func (s setting) parseValue(key, text string) (any, error) {
	switch {
	case s.kind == nil:
		if text == "true" || text == "false" {
			return text == "true", nil
		}
		if number, err := strconv.Atoi(text); err == nil {
			return number, nil
		}
		return text, nil
	case s.kind == reflect.TypeFor[time.Duration]():
		if _, err := time.ParseDuration(text); err != nil {
			return nil, fmt.Errorf("%s must be a duration such as 2h, not %q", key, text)
		}
		return text, nil
	case s.kind.Kind() == reflect.Bool:
		value, err := strconv.ParseBool(text)
		if err != nil {
			return nil, fmt.Errorf("%s must be true or false, not %q", key, text)
		}
		return value, nil
	case s.kind.Kind() == reflect.String:
		return text, nil
	default:
		return nil, fmt.Errorf("%s holds more than one value; edit it in the config file", key)
	}
}

// applySetting edits document after checking that the value fits the setting.
// check reports whether kwt could use an encoded document.
func applySetting(document configDocument, key, text string, check func([]byte) error) error {
	resolved, err := resolveSetting(key)
	if err != nil {
		return err
	}
	value, err := resolved.parseValue(key, text)
	if err != nil {
		return err
	}
	if strings.EqualFold(key, "naming.template") {
		if _, err := worktreetemplate.New(text, nil); err != nil {
			return err
		}
	}
	checkDocument := func(d configDocument) error {
		data, err := toml.Marshal(d)
		if err != nil {
			return fmt.Errorf("encode config: %w", err)
		}
		return check(data)
	}
	table, name, err := document.locate(resolved)
	if err != nil {
		return err
	}
	if resolved.kind == nil {
		switch table[name].(type) {
		case map[string]any, []any:
			return fmt.Errorf("%s holds more than one value; edit it in the config file", key)
		}
	}
	// A setting can depend on others in its section, as workspace.backend does.
	top := spelling(document, resolved.path[0])
	section := func() configDocument { return configDocument{top: document[top]} }
	documentBroken := checkDocument(document) != nil
	sectionBroken := checkDocument(section()) != nil
	table[name] = value
	err = checkDocument(document)
	if err == nil || !documentBroken {
		return err
	}
	// The file was already invalid. Judge the edit by the part that was valid,
	// so that invalid settings can be corrected one at a time.
	if !sectionBroken {
		return checkDocument(section())
	}
	alone := configDocument{}
	if err := alone.Set(key, value); err != nil {
		return err
	}
	return checkDocument(alone)
}

// loadSettings replaces target's config layer. It keeps maps with literal keys
// as map[string]string values so Viper doesn't split their keys at dots.
func loadSettings(target *viper.Viper, settings configDocument) error {
	naming := settings.section("naming")
	name := spelling(naming, "sanitize_chars")
	if value, exists := naming[name]; exists {
		var rules map[string]string
		if err := mapstructure.WeakDecode(value, &rules); err != nil {
			return fmt.Errorf("%s: %w", sanitizeCharsKey, err)
		}
		naming[name] = rules
	}
	name = spelling(settings, agentsKey)
	if value, exists := settings[name]; exists {
		var commands map[string]string
		if err := mapstructure.WeakDecode(value, &commands); err != nil {
			return fmt.Errorf("%s: %w", agentsKey, err)
		}
		// Agent names remain case-insensitive, unlike naming replacement rules.
		normalized := make(map[string]string, len(commands))
		// Of names that differ only in case, a capitalized one wins, as in Viper.
		for _, agent := range slices.Backward(slices.Sorted(maps.Keys(commands))) {
			normalized[strings.ToLower(agent)] = commands[agent]
		}
		settings[name] = normalized
	}
	target.SetConfigType(configType)
	if err := target.ReadConfig(strings.NewReader("")); err != nil {
		return err
	}
	return target.MergeConfigMap(settings)
}

func newLocalViper(data []byte) (*viper.Viper, error) {
	settings, err := parseConfigDocument(data)
	if err != nil {
		return nil, err
	}
	local := viper.New()
	return local, loadSettings(local, settings)
}

// localSetting returns the value a repository-local key gives target. Agent
// commands and replacement rules override their global maps entry by entry.
// Only global replacement rules may use environment variables, so those expand here.
func localSetting(target, local *viper.Viper, key string) any {
	rules, ok := local.Get(key).(map[string]string)
	if !ok {
		return local.Get(key)
	}
	merged := map[string]string{}
	for name, value := range target.GetStringMapString(key) {
		if key == sanitizeCharsKey {
			value = os.ExpandEnv(value)
		}
		merged[name] = value
	}
	maps.Copy(merged, rules)
	return merged
}

// loadGlobalSettings loads a global config file into target and returns the
// keys kwt does not know. Values that an older kwt wrote, or that were left
// blank, yield to the defaults.
func loadGlobalSettings(target *viper.Viper, data []byte) ([]string, error) {
	settings, err := parseConfigDocument(data)
	if err != nil {
		return nil, err
	}
	unknown, err := settings.inspect()
	if err != nil {
		return nil, err
	}
	// An empty value would put worktrees in the folder kwt runs in.
	worktree := settings.section("worktree")
	if baseDir, ok := worktree[spelling(worktree, "basedir")].(string); ok && strings.TrimSpace(baseDir) == "" {
		return nil, errors.New("worktree.basedir must not be empty")
	}
	if name := spelling(settings, "projects"); settings[name] == encodedEmptyList {
		delete(settings, name)
	}
	if agents := settings.section(agentsKey); agents != nil {
		// The literal map replaces the default map in Viper, so fill in its
		// missing default entries before loading it.
		for agent, fallback := range defaultAgents() {
			name := spelling(agents, agent)
			value, exists := agents[name]
			command, isString := value.(string)
			if !exists || (isString && strings.TrimSpace(command) == "") {
				agents[name] = fallback
			}
		}
	}
	naming := settings.section("naming")
	name := spelling(naming, "template")
	if text, ok := naming[name].(string); ok && strings.TrimSpace(text) == legacyDefaultNamingTemplate {
		delete(naming, name)
	}
	return unknown, loadSettings(target, settings)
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
			if err := applySetting(document, key, value, func(data []byte) error {
				global := viper.New()
				if _, err := loadGlobalSettings(global, data); err != nil {
					return fmt.Errorf("%s: %w", configPath, err)
				}
				applyGlobalDefaults(global)
				_, err := configFromViper(global, false, false, nil)
				return err
			}); err != nil {
				return false, err
			}
			return true, checkGlobalReference(document, key, value)
		},
	)
	return err
}

// checkGlobalReference rejects a default layout that has no preset.
func checkGlobalReference(document configDocument, key, value string) error {
	if !strings.EqualFold(key, "layouts.default") || value == "" || value == tmux.BlankLayoutName {
		return nil
	}
	var layouts models.LayoutsConfig
	if err := mapstructure.WeakDecode(document.section("layouts"), &layouts); err != nil {
		return fmt.Errorf("failed to read layouts: %w", err)
	}
	_, err := tmux.FindPreset(layouts, value)
	return err
}

// SetLocal checks a value and writes it to the .kwt.toml that applies in the
// working directory.
func SetLocal(key, value string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current directory: %w", err)
	}
	dir := LocalConfigDir(cwd)
	path := filepath.Join(dir, localConfigName+"."+configType)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is a symlink or not a regular file, so kwt does not read it", path)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to read local config: %w", err)
	}
	document, err := parseConfigDocument(data)
	if err != nil {
		return fmt.Errorf("failed to read local config %s: %w", path, err)
	}
	if err := applySetting(document, key, value, func(data []byte) error {
		local, err := newLocalViper(data)
		if err != nil {
			return err
		}
		if err := resolveTargetLocalPaths(local, dir); err != nil {
			return err
		}
		applyGlobalDefaults(local)
		_, err = configFromViper(local, false, false, nil)
		return err
	}); err != nil {
		return err
	}
	encoded, err := toml.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	return writeConfigFile(path, 0o644, encoded)
}

// GetValue retrieves a configuration value by key, or nil when it has none.
func GetValue(key string) any {
	target, err := resolveSetting(key)
	if err != nil {
		return nil
	}
	table, name, err := configDocument(AllSettings()).locate(target)
	if err != nil {
		return nil
	}
	return table[name]
}

// AllSettings returns all configuration settings for display.
func AllSettings() map[string]any {
	settings := viper.AllSettings()
	if commands, ok := settings[agentsKey].(map[string]string); ok {
		agents := make(map[string]any, len(commands))
		for name, command := range commands {
			agents[name] = command
		}
		settings[agentsKey] = agents
	}
	if projects, ok := settings["projects"].([]any); ok {
		settings["projects"] = withoutLogins(projects)
	}
	if naming := configDocument(settings).section("naming"); naming != nil {
		rules := map[string]any{}
		for name, replacement := range viper.GetStringMapString(sanitizeCharsKey) {
			rules[name] = replacement
		}
		naming["sanitize_chars"] = rules
	}
	return settings
}

// withoutLogins copies the project list. Older kwt versions saved the address
// of origin as it was, and some addresses hold a login.
func withoutLogins(projects []any) []any {
	result := slices.Clone(projects)
	for i, entry := range result {
		project, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		project = maps.Clone(project)
		if repository, ok := project["repository"].(string); ok {
			project["repository"] = url.WithoutLogin(repository)
		}
		result[i] = project
	}
	return result
}

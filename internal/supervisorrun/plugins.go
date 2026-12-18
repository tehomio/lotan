package supervisorrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/prompts"
)

// PluginDescriptor describes one supervisor plugin or skill surface.
type PluginDescriptor struct {
	Name        string
	Version     string
	Enabled     bool
	SkillPaths  []string
	Fingerprint string
}

// PluginSnapshot is the registry's view at one moment.
type PluginSnapshot struct {
	Fingerprint  string // deterministic SHA-256 hex over core supervisor skill + enabled plugins
	ActiveSkills []string
	Plugins      []PluginDescriptor
}

// PluginRegistry reports the supervisor's active skill and plugin set. A
// changed Fingerprint schedules a deferred clean recycle.
type PluginRegistry interface {
	Snapshot(ctx context.Context) (PluginSnapshot, error)
}

// ConfigLoader returns the supervisor's current effective configuration. The
// live registry calls it on every Snapshot so an operator's plugin change
// (enable, disable, new skill, edited config) is seen without a restart.
type ConfigLoader func(ctx context.Context) (config.Config, error)

// LivePluginRegistry is the supervisor-plugins registry: on every Snapshot it
// reloads the effective configuration and reports the eight built-in plugins
// (config.BuiltinSupervisorPlugins) and every custom [supervisor.plugins.<name>]
// plugin. Its fingerprint covers the whole supervisor skill surface
// (prompts.Resolve's SupervisorSkill: core skill, plugin skills, overlays and
// enabled custom skill files) plus each enabled plugin's identity, so any
// dynamic plugin change moves it and schedules the deferred clean recycle.
type LivePluginRegistry struct {
	load ConfigLoader
}

// NewLivePluginRegistry returns the live registry reading configuration
// through load.
func NewLivePluginRegistry(load ConfigLoader) *LivePluginRegistry {
	return &LivePluginRegistry{load: load}
}

const (
	skillName     = "lotan-supervisor"
	pluginVersion = "1"
	customVersion = "custom-1"
)

// Snapshot fingerprints the current skill surface and the plugin set. Active
// skills are the core supervisor skill plus the skill of every plugin the
// supervisor reads as active (the gate of `lotan supervisor plugins`).
func (r *LivePluginRegistry) Snapshot(ctx context.Context) (PluginSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return PluginSnapshot{}, err
	}
	cfg, err := r.load(ctx)
	if err != nil {
		return PluginSnapshot{}, fmt.Errorf("supervisorrun: load config: %w", err)
	}
	sup := cfg.Supervisor
	core := prompts.Resolve(cfg).SupervisorSkill

	var plugins []PluginDescriptor
	var skills []string
	if core != "" {
		skills = append(skills, skillName)
	}
	for _, b := range config.BuiltinSupervisorPlugins() {
		d := PluginDescriptor{Name: b.Name, Version: pluginVersion, Enabled: b.Enabled(sup)}
		active := b.Active(sup)
		d.Fingerprint = pluginDigest(d, active, "")
		if active {
			d.SkillPaths = []string{b.SkillRel}
			skills = append(skills, b.SkillName)
		}
		plugins = append(plugins, d)
	}

	names := make([]string, 0, len(sup.Plugins))
	for name := range sup.Plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c := sup.Plugins[name]
		d := PluginDescriptor{Name: name, Version: customVersion, Enabled: c.Enabled}
		active := c.Enabled && strings.TrimSpace(c.Skill) != ""
		fields := []any{c.Skill, c.When, c.Notes, c.Config}
		if len(c.Command) > 0 || c.IntervalSeconds != 0 {
			// The hook is part of the plugin's identity: editing it recycles.
			fields = append(fields, []string(c.Command), c.IntervalSeconds)
		}
		extra, _ := json.Marshal(fields)
		d.Fingerprint = pluginDigest(d, active, string(extra))
		if active {
			d.SkillPaths = []string{c.Skill}
			skills = append(skills, name)
		}
		plugins = append(plugins, d)
	}

	return PluginSnapshot{
		Fingerprint:  fingerprint(core, plugins),
		ActiveSkills: skills,
		Plugins:      plugins,
	}, nil
}

func pluginDigest(d PluginDescriptor, active bool, extra string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%t\x00%t\x00%s", d.Name, d.Version, d.Enabled, active, extra)))
	return hex.EncodeToString(sum[:])
}

// fingerprint is SHA-256 hex over the core skill digest and the enabled
// plugins' "name:version:digest" lines, sorted so plugin order is irrelevant.
func fingerprint(coreSkill string, plugins []PluginDescriptor) string {
	var lines []string
	for _, d := range plugins {
		if d.Enabled {
			lines = append(lines, fmt.Sprintf("%s:%s:%s", d.Name, d.Version, d.Fingerprint))
		}
	}
	sort.Strings(lines)
	h := sha256.New()
	h.Write([]byte("core:" + coreSkill + "\n"))
	h.Write([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(h.Sum(nil))
}

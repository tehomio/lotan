package supervisorrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// StaticSkillPluginRegistry is the pre-supervisor-plugins registry: the core
// supervisor skill fingerprint from internal/prompts plus the alerts and
// renovate active gates from config.
type StaticSkillPluginRegistry struct {
	cfg      config.Config
	alerts   config.SupervisorAlerts
	renovate config.SupervisorRenovate
}

// NewStaticSkillPluginRegistry returns the static registry for cfg with the
// given alerts and renovate settings. The skill fingerprint is recomputed on
// every Snapshot.
func NewStaticSkillPluginRegistry(cfg config.Config, alerts config.SupervisorAlerts, renovate config.SupervisorRenovate) *StaticSkillPluginRegistry {
	return &StaticSkillPluginRegistry{cfg: cfg, alerts: alerts, renovate: renovate}
}

const (
	skillName       = "lotan-supervisor"
	alertsSkillName = "lotan-supervisor-alerts"
	staticVersion   = "1"
)

// Snapshot fingerprints the current core skill and the enabled plugins.
func (r *StaticSkillPluginRegistry) Snapshot(ctx context.Context) (PluginSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return PluginSnapshot{}, err
	}
	p := prompts.Resolve(r.cfg)

	plugins := []PluginDescriptor{
		{Name: "alerts", Version: staticVersion, Enabled: r.alerts.Enabled},
		{Name: "renovate", Version: staticVersion, Enabled: r.renovate.Enabled},
	}
	var skills []string
	if p.SupervisorSkill != "" {
		skills = append(skills, skillName)
	}
	if r.alerts.Enabled {
		skills = append(skills, alertsSkillName)
	}
	for i := range plugins {
		plugins[i].Fingerprint = pluginDigest(plugins[i])
	}

	return PluginSnapshot{
		Fingerprint:  fingerprint(p.SupervisorSkill, plugins),
		ActiveSkills: skills,
		Plugins:      plugins,
	}, nil
}

func pluginDigest(d PluginDescriptor) string {
	sum := sha256.Sum256([]byte(d.Name + "\x00" + d.Version))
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

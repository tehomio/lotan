package hubcmd

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
)

// Release control (supervisor-release-control design §10): the trusted
// [repos."<id>".release_control] table of --supervisor-config. Only the
// operator's own file is read; a repository's files never reach it, and the
// repository file schemas have no such table to set.

var (
	// ghOwnerRepoPattern is a GitHub owner/name pair.
	ghOwnerRepoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9._-]+$`)
	// operatorTargetPattern is an operator target name such as "tf/vault-prod".
	operatorTargetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)
	// branchNamePattern is a conservative branch or ref name.
	branchNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// parseRepoReleaseControl validates one [repos."<id>".release_control] table.
// A refusal names the key and the allowed range, never the offending value.
// id is the lowercased repository key; it is the default repository of the
// table's operator targets and workflow probes.
func parseRepoReleaseControl(prefix, id string, t repoReleaseControlTable) (hubsupervisor.ReleaseControlRepoPolicy, error) {
	var p hubsupervisor.ReleaseControlRepoPolicy
	if t.Enabled != nil {
		p.Enabled = *t.Enabled
	}
	if t.ApprovalMode != "" {
		switch t.ApprovalMode {
		case hubsupervisor.ReleaseApprovalModePerStep, hubsupervisor.ReleaseApprovalModeSingleGate:
			p.ApprovalMode = t.ApprovalMode
		default:
			return p, fmt.Errorf("%s.approval_mode must be %q or %q", prefix, hubsupervisor.ReleaseApprovalModePerStep, hubsupervisor.ReleaseApprovalModeSingleGate)
		}
	}
	if t.MaxAttempts != nil {
		v := *t.MaxAttempts
		if v < releasecontrol.MinAttempts || v > releasecontrol.MaxAttemptLimit {
			return p, fmt.Errorf("%s.max_attempts must be an integer from %d to %d", prefix, releasecontrol.MinAttempts, releasecontrol.MaxAttemptLimit)
		}
		p.MaxAttempts = v
	}
	for _, m := range []struct {
		key string
		in  *int
		out *int
	}{
		{"soak_minutes", t.SoakMinutes, &p.SoakMinutes},
		{"soak_minutes_high_risk", t.SoakMinutesHighRisk, &p.SoakMinutesHighRisk},
	} {
		if m.in == nil {
			continue
		}
		if v := *m.in; v < releasecontrol.MinSoakMinutes || v > releasecontrol.MaxSoakMinutes {
			return p, fmt.Errorf("%s.%s must be an integer from %d to %d", prefix, m.key, releasecontrol.MinSoakMinutes, releasecontrol.MaxSoakMinutes)
		}
		*m.out = *m.in
	}
	normal := cmp.Or(p.SoakMinutes, releasecontrol.DefaultSoakMinutes)
	if high := cmp.Or(p.SoakMinutesHighRisk, releasecontrol.DefaultSoakMinutesHighRisk); high < normal {
		return p, fmt.Errorf("%s.soak_minutes_high_risk must not be shorter than soak_minutes", prefix)
	}
	if err := validateGlobs(prefix+".gate_paths", t.GatePaths); err != nil {
		return p, err
	}
	p.GatePaths = slices.Clone(t.GatePaths)
	if err := parseReleaseRollout(prefix, t, &p); err != nil {
		return p, err
	}
	if t.Fleet != nil {
		p.Fleet = *t.Fleet
	}
	targets, err := parseOperatorTargets(prefix+".operator_targets", id, t.OperatorTargets)
	if err != nil {
		return p, err
	}
	p.OperatorTargets = targets
	if t.RequireProbes != nil {
		v := *t.RequireProbes
		p.RequireProbes = &v
	}
	probes, err := parseReleaseProbes(prefix+".probes", id, t.Probes)
	if err != nil {
		return p, err
	}
	p.Probes = probes
	return p, nil
}

// parseReleaseRollout validates the rollout location: the GitOps repository,
// the file that holds the version and the marker of the line that carries it.
func parseReleaseRollout(prefix string, t repoReleaseControlTable, p *hubsupervisor.ReleaseControlRepoPolicy) error {
	if t.RolloutRepo != "" && !ghOwnerRepoPattern.MatchString(t.RolloutRepo) {
		return fmt.Errorf("%s.rollout_repo must be an owner/name repository", prefix)
	}
	if t.RolloutFile != "" {
		clean := path.Clean(t.RolloutFile)
		if hasControl(t.RolloutFile) || strings.TrimSpace(t.RolloutFile) != t.RolloutFile || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(t.RolloutFile, `\`) {
			return fmt.Errorf("%s.rollout_file must be a relative path inside the rollout repository", prefix)
		}
	}
	if t.RolloutMarker != "" && (hasControl(t.RolloutMarker) || strings.TrimSpace(t.RolloutMarker) != t.RolloutMarker) {
		return fmt.Errorf("%s.rollout_marker must not have leading or trailing whitespace or control characters", prefix)
	}
	if (t.RolloutFile != "" || t.RolloutMarker != "") && (t.RolloutFile == "" || t.RolloutMarker == "" || t.RolloutRepo == "") {
		return fmt.Errorf("%s.rollout_repo, rollout_file and rollout_marker must be set together", prefix)
	}
	if t.RolloutBranch != "" && (!branchNamePattern.MatchString(t.RolloutBranch) || strings.Contains(t.RolloutBranch, "..")) {
		return fmt.Errorf("%s.rollout_branch must be a branch name", prefix)
	}
	for _, w := range t.RolloutWorkflows {
		if err := checkWorkflowFile(prefix+".rollout_workflows", w); err != nil {
			return err
		}
	}
	if t.InstancePinPrefix != "" && (hasControl(t.InstancePinPrefix) || !branchNamePattern.MatchString(t.InstancePinPrefix) || strings.Contains(t.InstancePinPrefix, "..")) {
		return fmt.Errorf("%s.instance_pin_prefix must be a branch name prefix", prefix)
	}
	p.RolloutRepo, p.RolloutFile, p.RolloutMarker, p.RolloutBranch = t.RolloutRepo, t.RolloutFile, t.RolloutMarker, t.RolloutBranch
	p.RolloutWorkflows = slices.Clone(t.RolloutWorkflows)
	p.InstancePinPrefix = t.InstancePinPrefix
	return nil
}

// checkWorkflowFile refuses a workflow that is not a bare file name.
func checkWorkflowFile(key, w string) error {
	if w == "" || strings.TrimSpace(w) != w || hasControl(w) || strings.ContainsAny(w, `/\`) || strings.Contains(w, "..") {
		return fmt.Errorf("%s entries must be workflow filenames without path separators or control characters", key)
	}
	return nil
}

// parseOperatorTargets validates the operator targets of one repository. A
// target's repository defaults to the table's own repository, which must then
// be an owner/name key.
func parseOperatorTargets(prefix, id string, raw map[string]operatorTargetTable) (map[string]hubsupervisor.ReleaseOperatorTarget, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]hubsupervisor.ReleaseOperatorTarget, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		key := prefix + "." + name
		t := raw[name]
		if !operatorTargetPattern.MatchString(name) || strings.Contains(name, "..") {
			return nil, fmt.Errorf("%s: operator target names are slash-separated words such as tf/vault-prod", prefix)
		}
		if t.Workflow != "" {
			if err := checkWorkflowFile(key+".workflow", t.Workflow); err != nil {
				return nil, err
			}
		}
		repo := t.Repo
		switch {
		case repo == "" && ghOwnerRepoPattern.MatchString(id):
			repo = id
		case repo == "":
			return nil, fmt.Errorf("%s.repo is required: the repository key is not an owner/name repository", key)
		case !ghOwnerRepoPattern.MatchString(repo):
			return nil, fmt.Errorf("%s.repo must be an owner/name repository", key)
		}
		// The controller dispatches on, and the claim route matches, the full
		// ref "refs/heads/<ref>", so a ref that is already one would be
		// prefixed twice.
		if t.Ref != "" && (!branchNamePattern.MatchString(t.Ref) || strings.Contains(t.Ref, "..") || strings.HasPrefix(t.Ref, "refs/")) {
			return nil, fmt.Errorf("%s.ref must be a branch name, not a full ref", key)
		}
		out[name] = hubsupervisor.ReleaseOperatorTarget{Repo: repo, Workflow: t.Workflow, Ref: t.Ref}
	}
	return out, nil
}

// parseReleaseProbes validates the soak/rollout probes of one repository.
// Each probe must configure exactly one of url (http/https) or workflow
// (GitHub Actions workflow filename). A workflow probe's repository defaults
// to the table's own repository, which must then be an owner/name key.
func parseReleaseProbes(prefix, id string, raw map[string]releaseProbeTable) (map[string]hubsupervisor.ReleaseProbe, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]hubsupervisor.ReleaseProbe, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		key := prefix + "." + name
		t := raw[name]
		if !operatorTargetPattern.MatchString(name) || strings.Contains(name, "..") {
			return nil, fmt.Errorf("%s: probe names must start with a letter or digit and contain only letters, digits, '.', '_', '-' or '/'", prefix)
		}
		hasURL := t.URL != ""
		hasWorkflow := t.Workflow != ""
		if hasURL == hasWorkflow {
			return nil, fmt.Errorf("%s must set exactly one of url or workflow", key)
		}
		if hasURL {
			if t.Repo != "" || t.Ref != "" {
				return nil, fmt.Errorf("%s: repo and ref are only valid for workflow probes", key)
			}
			if hasControl(t.URL) || strings.TrimSpace(t.URL) != t.URL {
				return nil, fmt.Errorf("%s.url must not have leading or trailing whitespace or control characters", key)
			}
			u, err := url.Parse(t.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return nil, fmt.Errorf("%s.url must be an http or https URL with a host", key)
			}
			if u.User != nil {
				return nil, fmt.Errorf("%s.url must not contain userinfo", key)
			}
			if u.RawQuery != "" || u.ForceQuery {
				return nil, fmt.Errorf("%s.url must not contain a query string", key)
			}
			out[name] = hubsupervisor.ReleaseProbe{URL: t.URL}
			continue
		}
		if err := checkWorkflowFile(key+".workflow", t.Workflow); err != nil {
			return nil, err
		}
		repo := t.Repo
		switch {
		case repo == "" && ghOwnerRepoPattern.MatchString(id):
			repo = id
		case repo == "":
			return nil, fmt.Errorf("%s.repo is required: the repository key is not an owner/name repository", key)
		case !ghOwnerRepoPattern.MatchString(repo):
			return nil, fmt.Errorf("%s.repo must be an owner/name repository", key)
		}
		if t.Ref != "" && (!branchNamePattern.MatchString(t.Ref) || strings.Contains(t.Ref, "..") || strings.HasPrefix(t.Ref, "refs/")) {
			return nil, fmt.Errorf("%s.ref must be a branch name, not a full ref", key)
		}
		out[name] = hubsupervisor.ReleaseProbe{Workflow: t.Workflow, Repo: repo, Ref: t.Ref}
	}
	return out, nil
}

// releaseControlRepos lists the repository keys, sorted, whose release control
// is enabled.
func (c SupervisorConfig) releaseControlRepos() []string {
	var ids []string
	for id, ov := range c.Repos {
		if ov.ReleaseControl.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// releaseControlActive reports whether release control is enabled for at
// least one repository.
func (c SupervisorConfig) releaseControlActive() bool { return len(c.releaseControlRepos()) > 0 }

// ReleaseControlPolicy is repo's trusted release control policy from
// [repos."<id>".release_control], matched by hub repository id or repository
// name; the zero value (disabled) when none is configured.
func (c SupervisorConfig) ReleaseControlPolicy(repo hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return hubsupervisor.ReleaseControlRepoPolicy{}
	}
	p := ov.ReleaseControl
	p.GatePaths = slices.Clone(p.GatePaths)
	p.RolloutWorkflows = slices.Clone(p.RolloutWorkflows)
	p.OperatorTargets = maps.Clone(p.OperatorTargets)
	p.Probes = maps.Clone(p.Probes)
	if p.RequireProbes != nil {
		v := *p.RequireProbes
		p.RequireProbes = &v
	}
	return p
}

// validateReleaseControl checks what release control needs of the rest of the
// file: a repository that enables it also enables [release_pipeline], runs a
// versioned-artifact archetype when it follows the fleet, and shares its
// operator target names with no other repository that defines them
// differently (the hub's claim route resolves a target by name).
func (c *SupervisorConfig) validateReleaseControl() error {
	targets := map[string]hubserver.ReleaseOperatorTarget{}
	owners := map[string]string{}
	for _, id := range c.releaseControlRepos() {
		ov := c.Repos[id]
		prefix := "repos." + id + ".release_control"
		if !c.repoReleasePipelineEnabled(ov) {
			return fmt.Errorf("%s: enabled requires [release_pipeline] for this repository (enabled = true in [release_pipeline] or [repos.%q.release_pipeline])", prefix, id)
		}
		if ov.ReleaseControl.Fleet && ov.ReleasePipeline.Archetype != "" && ov.ReleasePipeline.Archetype != hubstore.ReleaseArchetypeVersionedArtifact {
			return fmt.Errorf("%s.fleet requires the %q release archetype", prefix, hubstore.ReleaseArchetypeVersionedArtifact)
		}
		if ov.ReleaseControl.ProbesRequired(releasecontrol.Archetype(ov.ReleasePipeline.Archetype)) && len(ov.ReleaseControl.Probes) == 0 {
			return fmt.Errorf("%s.probes: probes are required for this repository (configure at least one entry in %s.probes, or set require_probes = false)", prefix, prefix)
		}
		for name, t := range ov.ReleaseControl.OperatorTargets {
			if t.Workflow == "" {
				continue // the run pauses for a person; no job claims it
			}
			// The controller dispatches on a branch name; the job's OIDC token
			// carries the full ref.
			want := hubserver.ReleaseOperatorTarget{Repository: t.Repo, Workflow: t.Workflow, Ref: "refs/heads/" + cmp.Or(t.Ref, "main")}
			if have, dup := targets[name]; dup && !sameOperatorTarget(have, want) {
				return fmt.Errorf("repos.%s.release_control.operator_targets.%s and repos.%s.release_control.operator_targets.%s differ: a target name must mean one workflow", owners[name], name, id, name)
			}
			targets[name], owners[name] = want, id
		}
	}
	if len(targets) > 0 {
		c.ReleaseOperatorTargets = targets
	}
	return nil
}

func sameOperatorTarget(a, b hubserver.ReleaseOperatorTarget) bool {
	return strings.EqualFold(a.Repository, b.Repository) && a.Workflow == b.Workflow && a.Ref == b.Ref
}

// repoReleasePipelineEnabled reports whether the release pipeline is on for a
// repository with override ov: its own [repos."<id>".release_pipeline]
// enabled wins, else the top-level [release_pipeline].
func (c SupervisorConfig) repoReleasePipelineEnabled(ov RepoOverride) bool {
	if ov.ReleasePipeline.Enabled != nil {
		return *ov.ReleasePipeline.Enabled
	}
	return c.ReleasePipeline.Enabled
}

// releaseOperatorTargets is the hub claim route's resolver of operator
// targets by name; nil when no repository configures a workflow.
func (c SupervisorConfig) releaseOperatorTargets() func(string) (hubserver.ReleaseOperatorTarget, bool) {
	if len(c.ReleaseOperatorTargets) == 0 {
		return nil
	}
	return func(name string) (hubserver.ReleaseOperatorTarget, bool) {
		t, ok := c.ReleaseOperatorTargets[name]
		return t, ok
	}
}

package hubserver

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubversion"
)

// Fleet version target, hub side (supervisor-release-control design §7):
// the hub keeps one FleetTarget per host group, sends it in RegisterResponse
// and as a ConnectResponse and SupervisorConnectResponse message, and reports
// which live hosts still lag behind it. It sends only a version number; the
// host downloads and verifies that release itself. The release controller
// sets the target after the server soak passes (or right after the verified
// rollout for the plan's early host group) and sets it again on start from
// its stored run at the stored generation, so a hub restart neither loses
// it nor restarts its generations.

// DefaultFleetGroup is the host group of a host Options.FleetGroup does not
// place.
const DefaultFleetGroup = "default"

// FleetGroupFunc maps a host name to its host group; "" is DefaultFleetGroup.
type FleetGroupFunc func(host string) string

// fleetTargets is the Service's per-group target table. all is the target
// of every group (SetFleetTargetAll): a group without a newer target of its
// own, including one whose first host registers later, follows it.
type fleetTargets struct {
	mu      sync.Mutex
	byGroup map[string]*hubpb.FleetTarget
	all     *hubpb.FleetTarget
}

// targetLocked is group's own target, else the all-groups target.
func (f *fleetTargets) targetLocked(group string) *hubpb.FleetTarget {
	if t := f.byGroup[group]; t != nil {
		return t
	}
	return f.all
}

// fleetGroup is host's group.
func (s *Service) fleetGroup(host string) string {
	if s.opts.FleetGroup != nil {
		if g := strings.TrimSpace(s.opts.FleetGroup(host)); g != "" {
			return g
		}
	}
	return DefaultFleetGroup
}

// fleetTargetFor returns a copy of the target of host's group, nil when it
// has none.
func (s *Service) fleetTargetFor(host string) *hubpb.FleetTarget {
	return s.FleetTarget(s.fleetGroup(host))
}

// FleetTarget returns a copy of group's target (its own, else the
// all-groups target), nil when it has none.
func (s *Service) FleetTarget(group string) *hubpb.FleetTarget {
	group = cmp.Or(strings.TrimSpace(group), DefaultFleetGroup)
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	if t := s.fleet.targetLocked(group); t != nil {
		return proto.CloneOf(t)
	}
	return nil
}

// FleetTargetAll returns a copy of the all-groups target, nil when none was
// published.
func (s *Service) FleetTargetAll() *hubpb.FleetTarget {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	if s.fleet.all != nil {
		return proto.CloneOf(s.fleet.all)
	}
	return nil
}

// FleetGroups lists the groups that have a target, sorted: those with one
// of their own and, once an all-groups target is published, the groups of
// every registered host, including a group whose first host registered
// after the publish.
func (s *Service) FleetGroups() []string {
	// The registry is read before fleet.mu is taken, as SetFleetTargetAll
	// does.
	hostGroups := map[string]bool{DefaultFleetGroup: true}
	for _, c := range s.reg.List().GetClients() {
		hostGroups[s.fleetGroup(c.GetHost())] = true
	}
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	groups := map[string]bool{}
	for g := range s.fleet.byGroup {
		groups[g] = true
	}
	if s.fleet.all != nil {
		maps.Copy(groups, hostGroups)
	}
	out := make([]string, 0, len(groups))
	for g := range groups {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}

// ErrFleetTarget marks a refused fleet target.
var ErrFleetTarget = errors.New("invalid fleet target")

func validFleetVersion(v string) bool {
	_, ok := hubversion.Compare(v, v)
	return ok
}

// hostConfigSettingKeys are the host-config tuning keys (the host's own
// ~/.lotan/config.toml, scope host-wide) a fleet target may publish with no
// repo. It mirrors the host-config allowlist the client compiles in
// (lifecycleconfig's host-config settings); each host re-validates the key
// and its value range before writing anything.
var hostConfigSettingKeys = map[string]bool{
	"disk.gocache_max_gib": true,
}

// validateFleetTarget checks a target before it is published.
func validateFleetTarget(t *hubpb.FleetTarget) error {
	switch {
	case t == nil:
		return fmt.Errorf("%w: nil target", ErrFleetTarget)
	case strings.HasPrefix(t.GetVersion(), "v") || !validFleetVersion(t.GetVersion()):
		return fmt.Errorf("%w: version %q is not a release version without a leading v", ErrFleetTarget, t.GetVersion())
	case t.GetGeneration() == 0:
		return fmt.Errorf("%w: generation must be positive", ErrFleetTarget)
	}
	switch t.GetDirection() {
	case hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_UNSPECIFIED,
		hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_UP,
		hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK:
	default:
		return fmt.Errorf("%w: unknown direction %d", ErrFleetTarget, t.GetDirection())
	}
	for _, hs := range t.GetSettings() {
		key := strings.TrimSpace(hs.GetKey())
		switch {
		case key == "":
			return fmt.Errorf("%w: a host setting needs a key", ErrFleetTarget)
		case strings.TrimSpace(hs.GetRepo()) == "" && !hostConfigSettingKeys[key]:
			// Only a host-config tuning key applies to the whole host; a
			// lifecycle setting is per repository.
			return fmt.Errorf("%w: host setting %s needs a repo (only host-config keys apply host-wide)", ErrFleetTarget, key)
		case strings.TrimSpace(hs.GetRepo()) != "" && hostConfigSettingKeys[key]:
			// A host-config key tunes the whole host, never one repository.
			return fmt.Errorf("%w: host setting %s applies host-wide and takes no repo", ErrFleetTarget, key)
		case hs.GetMinVersion() != "" && !validFleetVersion(hs.GetMinVersion()):
			return fmt.Errorf("%w: host setting %s has an invalid min_version %q", ErrFleetTarget, hs.GetKey(), hs.GetMinVersion())
		}
	}
	return nil
}

// SetFleetTarget publishes t as group's target ("" is DefaultFleetGroup) and
// pushes it to every connected client and supervisor of the group's hosts; a
// host that is offline gets it when it registers again. A new target must
// raise the group's generation: a host acts once per generation, so a
// target with an equal generation is accepted only when it is the same
// target (nothing is pushed again) and a lower one is refused.
func (s *Service) SetFleetTarget(group string, t *hubpb.FleetTarget) error {
	if err := validateFleetTarget(t); err != nil {
		return err
	}
	group = cmp.Or(strings.TrimSpace(group), DefaultFleetGroup)
	t = proto.CloneOf(t)
	s.fleet.mu.Lock()
	if s.fleet.byGroup == nil {
		s.fleet.byGroup = map[string]*hubpb.FleetTarget{}
	}
	cur := s.fleet.targetLocked(group)
	switch {
	case cur != nil && proto.Equal(cur, t):
		s.fleet.mu.Unlock()
		return nil
	case cur != nil && t.GetGeneration() <= cur.GetGeneration():
		s.fleet.mu.Unlock()
		return fmt.Errorf("%w: generation %d does not raise group %s's generation %d", ErrFleetTarget, t.GetGeneration(), group, cur.GetGeneration())
	}
	s.fleet.byGroup[group] = t
	s.fleet.mu.Unlock()
	s.pushFleetTarget(group, t)
	return nil
}

// SetFleetTargetAll publishes t as the target of every host group: each
// group with a target of its own or a registered host gets it, and so does a
// group whose first host registers later. t must raise the generation of
// every such group (a host acts once per generation); the same target again
// is accepted and pushes nothing.
func (s *Service) SetFleetTargetAll(t *hubpb.FleetTarget) error {
	if err := validateFleetTarget(t); err != nil {
		return err
	}
	t = proto.CloneOf(t)
	groups := map[string]bool{DefaultFleetGroup: true}
	for _, c := range s.reg.List().GetClients() {
		groups[s.fleetGroup(c.GetHost())] = true
	}
	s.fleet.mu.Lock()
	if s.fleet.byGroup == nil {
		s.fleet.byGroup = map[string]*hubpb.FleetTarget{}
	}
	for g := range s.fleet.byGroup {
		groups[g] = true
	}
	same := s.fleet.all != nil && proto.Equal(s.fleet.all, t)
	for g := range groups {
		cur := s.fleet.targetLocked(g)
		switch {
		case cur != nil && proto.Equal(cur, t):
		case cur != nil && t.GetGeneration() <= cur.GetGeneration():
			s.fleet.mu.Unlock()
			return fmt.Errorf("%w: generation %d does not raise group %s's generation %d", ErrFleetTarget, t.GetGeneration(), g, cur.GetGeneration())
		default:
			same = false
		}
	}
	if same {
		s.fleet.mu.Unlock()
		return nil
	}
	s.fleet.all = t
	for g := range groups {
		s.fleet.byGroup[g] = t
	}
	s.fleet.mu.Unlock()
	for g := range groups {
		s.pushFleetTarget(g, t)
	}
	return nil
}

// ClearFleetTarget removes group's own target; connected hosts keep the last
// one they were sent, and newly registering hosts get the all-groups target,
// if any.
func (s *Service) ClearFleetTarget(group string) {
	group = cmp.Or(strings.TrimSpace(group), DefaultFleetGroup)
	s.fleet.mu.Lock()
	delete(s.fleet.byGroup, group)
	s.fleet.mu.Unlock()
}

// pushFleetTarget queues t on the open Connect and SupervisorConnect streams
// of group's hosts, without waiting: a full stream misses the push and gets
// the target at its next Register.
func (s *Service) pushFleetTarget(group string, t *hubpb.FleetTarget) {
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	sups := make([]*supConn, 0, len(s.sups))
	for _, c := range s.sups {
		sups = append(sups, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_, host, _, err := s.reg.Dispatched(c.clientID)
		if err != nil || s.fleetGroup(host) != group {
			continue
		}
		c.trySend(fleetConnectMsg(t))
	}
	for _, c := range sups {
		if s.fleetGroup(c.host) != group {
			continue
		}
		select {
		case c.out <- fleetSupervisorMsg(t):
		default:
		}
	}
}

func fleetConnectMsg(t *hubpb.FleetTarget) *hubpb.ConnectResponse {
	return &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_FleetTarget{FleetTarget: proto.CloneOf(t)}}
}

func fleetSupervisorMsg(t *hubpb.FleetTarget) *hubpb.SupervisorConnectResponse {
	return &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_FleetTarget{FleetTarget: proto.CloneOf(t)}}
}

// FleetHost is one host of a group as the registry sees it.
type FleetHost struct {
	Host string `json:"host"`
	// Versions are the distinct client versions the host's registered loops
	// report, sorted.
	Versions []string `json:"versions"`
	// Live is set when at least one of the host's loops is live.
	Live bool `json:"live"`
}

// FleetStatus is how far a host group is on its target: hosts whose live
// loops all run the target version, live hosts that lag behind it, and
// offline hosts, which are listed but never block (design §7).
type FleetStatus struct {
	Group    string           `json:"group"`
	Target   *FleetTargetView `json:"target,omitempty"`
	OnTarget []FleetHost      `json:"onTarget"`
	Lagging  []FleetHost      `json:"lagging"`
	Offline  []FleetHost      `json:"offline"`
}

// FleetTargetView is a FleetTarget in a JSON view.
type FleetTargetView struct {
	Version    string `json:"version"`
	Direction  string `json:"direction"`
	Generation uint32 `json:"generation"`
	Early      bool   `json:"early,omitempty"`
}

// Done reports whether every live host of the group runs the target: the
// run is released then, whatever offline hosts lag.
func (f FleetStatus) Done() bool { return f.Target != nil && len(f.Lagging) == 0 }

// FleetStatus reports group's hosts against its target. Without a target
// every host is listed as on target or offline.
func (s *Service) FleetStatus(group string) FleetStatus {
	group = cmp.Or(strings.TrimSpace(group), DefaultFleetGroup)
	t := s.FleetTarget(group)
	out := FleetStatus{Group: group, OnTarget: []FleetHost{}, Lagging: []FleetHost{}, Offline: []FleetHost{}}
	if t != nil {
		dir := "up"
		if t.GetDirection() == hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK {
			dir = "rollback"
		}
		out.Target = &FleetTargetView{Version: t.GetVersion(), Direction: dir, Generation: t.GetGeneration(), Early: t.GetEarly()}
	}
	type acc struct {
		host       FleetHost
		liveBehind bool
	}
	hosts := map[string]*acc{}
	for _, c := range s.reg.List().GetClients() {
		if s.fleetGroup(c.GetHost()) != group {
			continue
		}
		a := hosts[c.GetHost()]
		if a == nil {
			a = &acc{host: FleetHost{Host: c.GetHost()}}
			hosts[c.GetHost()] = a
		}
		if !slices.Contains(a.host.Versions, c.GetClientVersion()) {
			a.host.Versions = append(a.host.Versions, c.GetClientVersion())
		}
		if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		a.host.Live = true
		if t != nil {
			if order, ok := hubversion.Compare(c.GetClientVersion(), t.GetVersion()); !ok || order != 0 {
				a.liveBehind = true
			}
		}
	}
	names := make([]string, 0, len(hosts))
	for h := range hosts {
		names = append(names, h)
	}
	slices.Sort(names)
	for _, h := range names {
		a := hosts[h]
		slices.Sort(a.host.Versions)
		switch {
		case !a.host.Live:
			out.Offline = append(out.Offline, a.host)
		case a.liveBehind:
			out.Lagging = append(out.Lagging, a.host)
		default:
			out.OnTarget = append(out.OnTarget, a.host)
		}
	}
	return out
}

// RepoWorkersAt reports whether every live client of the repository named
// repoName ("owner/repo") runs version or later, and lists the hosts of the
// live clients that do not (a version that does not parse counts as behind).
// The hub merges a repository's asset pull request only then (design §7).
func (s *Service) RepoWorkersAt(repoName, version string) (bool, []string) {
	var behind []string
	for _, c := range s.reg.List().GetClients() {
		if !strings.EqualFold(c.GetRepoName(), repoName) || c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		if order, ok := hubversion.Compare(c.GetClientVersion(), version); !ok || order < 0 {
			if !slices.Contains(behind, c.GetHost()) {
				behind = append(behind, c.GetHost())
			}
		}
	}
	slices.Sort(behind)
	return len(behind) == 0, behind
}

// SetFleetTarget publishes group's fleet target (Service.SetFleetTarget).
func (s *Server) SetFleetTarget(group string, t *hubpb.FleetTarget) error {
	return s.svc.SetFleetTarget(group, t)
}

// SetFleetTargetAll publishes the target of every host group
// (Service.SetFleetTargetAll).
func (s *Server) SetFleetTargetAll(t *hubpb.FleetTarget) error { return s.svc.SetFleetTargetAll(t) }

// FleetGroups lists the groups with a fleet target (Service.FleetGroups).
func (s *Server) FleetGroups() []string { return s.svc.FleetGroups() }

// FleetTargetAll returns the all-groups fleet target (Service.FleetTargetAll).
func (s *Server) FleetTargetAll() *hubpb.FleetTarget { return s.svc.FleetTargetAll() }

// ClearFleetTarget removes group's fleet target (Service.ClearFleetTarget).
func (s *Server) ClearFleetTarget(group string) { s.svc.ClearFleetTarget(group) }

// FleetTarget returns group's fleet target (Service.FleetTarget).
func (s *Server) FleetTarget(group string) *hubpb.FleetTarget { return s.svc.FleetTarget(group) }

// FleetStatus reports group's hosts against its target (Service.FleetStatus).
func (s *Server) FleetStatus(group string) FleetStatus { return s.svc.FleetStatus(group) }

// RepoWorkersAt reports whether every live client of repoName runs version
// or later (Service.RepoWorkersAt).
func (s *Server) RepoWorkersAt(repoName, version string) (bool, []string) {
	return s.svc.RepoWorkersAt(repoName, version)
}

// assetPRBranchPrefix is the head branch prefix of a repository's asset pull
// request (lotan/update-assets-<version>, the branch older repo-scope
// installs published to).
const assetPRBranchPrefix = "lotan/update-assets-"

// assetPRVersion reports whether headRef is a host's asset pull request
// branch and the release version it publishes.
func assetPRVersion(headRef string) (string, bool) {
	v, ok := strings.CutPrefix(strings.TrimSpace(headRef), assetPRBranchPrefix)
	if !ok || !validFleetVersion(v) {
		return "", false
	}
	return v, true
}

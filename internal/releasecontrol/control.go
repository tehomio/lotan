// Package releasecontrol holds the pure decision logic of supervisor release
// control: the lotan.release.control/v1 plan contents an approval covers, the
// digest that binds an approval to those contents, the ordered step table of a
// release run for each repository type, the run state machine, the restart
// and ownership rule that decides the next action of a run, and the failure,
// rollback, retry and stop rules.
//
// It performs no I/O. The hub's ReleaseController, the merge gate, the HTTP
// routes and the CLI share this one contract without importing each other.
//
// Everything fails closed: an unknown field, value or operator target is
// refused, undeclared coupling blocks approval, any change to the approved
// contents changes the digest, and a retry that adds anything but the run's
// own fixes stops for a human.
package releasecontrol

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/hubversion"
)

// SchemaV1 is the schema id of the plan contents document.
const SchemaV1 = "lotan.release.control/v1"

// Coupling of a plan item: whether settings must ship with it.
const (
	// CouplingUndeclared is the zero value. A plan with an undeclared item
	// cannot be approved.
	CouplingUndeclared = ""
	// CouplingNone: the item needs no settings or companion.
	CouplingNone = "none"
	// CouplingCompanion: the item must ship with a companion pull request.
	CouplingCompanion = "companion"
)

// Companion kinds.
const (
	// CompanionRollout is the rollout pull request in the rollout repository.
	// It holds the settings and any chart change; the hub later adds the image
	// tag to it. A plan has at most one.
	CompanionRollout = "rollout"
	// CompanionChange is any other pull request in another repository that
	// must ship with the release.
	CompanionChange = "change"
)

// Database rollback proof (design §4.4). Anything but proven is unproven.
const (
	DatabaseRollbackProven   = "proven"
	DatabaseRollbackUnproven = "unproven"
)

// Soak length bounds and defaults, in minutes.
const (
	MinSoakMinutes             = 15
	MaxSoakMinutes             = 1440
	DefaultSoakMinutes         = 60
	DefaultSoakMinutesHighRisk = 120
)

// DefaultHostSettingKeys is the host settings a plan may name when the caller
// does not pass its own list: the list compiled into the client.
var DefaultHostSettingKeys = []string{"acceptance.mode"}

// Control is the lotan.release.control/v1 document a release plan carries,
// stored with the run and shown on the approval card.
type Control struct {
	Schema        string         `json:"schema,omitempty"`
	Items         []Item         `json:"items"`
	Companions    []Companion    `json:"companions,omitempty"`
	OperatorSteps []OperatorStep `json:"operatorSteps,omitempty"`
	HostSettings  []HostSetting  `json:"hostSettings,omitempty"`
	// SoakMinutes is the planned soak length; 0 takes the configured default.
	SoakMinutes      int    `json:"soakMinutes,omitempty"`
	DatabaseRollback string `json:"databaseRollback,omitempty"`
	// EarlyHostGroup names the one host group that gets the version right
	// after the rollout is verified instead of after the soak.
	EarlyHostGroup string `json:"earlyHostGroup,omitempty"`
}

// Item is one planned pull request or epic.
type Item struct {
	PR       int    `json:"pr,omitempty"`
	Epic     string `json:"epic,omitempty"`
	Coupling string `json:"coupling,omitempty"`
	// MinClientVersion makes the dispatcher give the repository's beads only to
	// workers at this version or later.
	MinClientVersion string `json:"minClientVersion,omitempty"`
}

// Name is how an item is named in refusals: "#<pr>", else the epic id.
func (i Item) Name() string {
	if i.PR > 0 {
		return "#" + strconv.Itoa(i.PR)
	}
	return i.Epic
}

// Companion is a pull request in another repository that ships with the release.
type Companion struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
	Kind string `json:"kind"`
}

// OperatorStep is an operator-only step run in a locked CI job.
type OperatorStep struct {
	// Target names an operator target from the trusted config.
	Target string `json:"target"`
	// After is the step kind the operator step runs after.
	After StepKind `json:"after"`
}

// HostSetting is a local setting hosts write when they follow the version.
type HostSetting struct {
	Repo  string `json:"repo"`
	Key   string `json:"key"`
	Value string `json:"value"`
	// MinVersion is the first client version that accepts the setting.
	MinVersion string `json:"minVersion"`
}

// Refusal codes of an *Error.
const (
	CodeInvalidControl     = "invalid-release-control"
	CodeUndeclaredCoupling = "undeclared-coupling"
	CodeUnknownTarget      = "unknown-operator-target"
	CodeUnknownHostSetting = "unknown-host-setting"
)

// Error is a refused plan contents document. Item names the offending item
// for CodeUndeclaredCoupling.
type Error struct {
	Code string
	Item string
	msg  string
}

func (e *Error) Error() string { return e.msg }

func refuse(code, format string, args ...any) error {
	return &Error{Code: code, msg: fmt.Sprintf(format, args...)}
}

// Options are the trusted facts a document is checked against.
type Options struct {
	// Archetype is the repository type; it decides which step kinds an
	// operator step may follow.
	Archetype Archetype
	// Fleet is set when the repository has a fleet update (the trusted
	// config's fleet); only then may an operator step follow it.
	Fleet bool
	// OperatorTargets are the targets configured in --supervisor-config. An
	// operator step naming anything else is refused; nil refuses every one.
	OperatorTargets []string
	// HostSettingKeys overrides DefaultHostSettingKeys when non-nil.
	HostSettingKeys []string
	// PlanVersion is the release plan's own target version, when it releases
	// a version. When set and comparable, an item's minClientVersion above
	// it is refused so a plan cannot require a version it does not ship.
	PlanVersion string
}

// Parse decodes and normalizes a document, failing closed on an unknown
// field, trailing content or a wrong schema. It does not validate; call
// Validate or CheckApprovable.
func Parse(raw []byte) (Control, error) {
	var c Control
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Control{}, refuse(CodeInvalidControl, "invalid %s document: %v", SchemaV1, err)
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		return Control{}, refuse(CodeInvalidControl, "invalid %s document: trailing content", SchemaV1)
	}
	if s := strings.TrimSpace(c.Schema); s != "" && s != SchemaV1 {
		return Control{}, refuse(CodeInvalidControl, "release control schema %q, want %q", s, SchemaV1)
	}
	return c.Normalize(), nil
}

// Marshal returns the normalized document as JSON, with its schema set.
func Marshal(c Control) ([]byte, error) {
	return json.Marshal(c.Normalize())
}

// Normalize trims every string, lowercases repositories, coupling and kinds,
// sets the schema and turns an empty database rollback into unproven. It
// keeps the order of items and operator steps, which is their run order.
func (c Control) Normalize() Control {
	out := Control{
		Schema:         SchemaV1,
		SoakMinutes:    c.SoakMinutes,
		EarlyHostGroup: strings.TrimSpace(c.EarlyHostGroup),
	}
	out.DatabaseRollback = strings.ToLower(strings.TrimSpace(c.DatabaseRollback))
	if out.DatabaseRollback == "" {
		out.DatabaseRollback = DatabaseRollbackUnproven
	}
	out.Items = make([]Item, len(c.Items))
	for i, it := range c.Items {
		out.Items[i] = Item{
			PR:               it.PR,
			Epic:             strings.TrimSpace(it.Epic),
			Coupling:         strings.ToLower(strings.TrimSpace(it.Coupling)),
			MinClientVersion: strings.TrimSpace(it.MinClientVersion),
		}
	}
	for _, cp := range c.Companions {
		out.Companions = append(out.Companions, Companion{
			Repo: normRepo(cp.Repo), PR: cp.PR, Kind: strings.ToLower(strings.TrimSpace(cp.Kind)),
		})
	}
	for _, op := range c.OperatorSteps {
		out.OperatorSteps = append(out.OperatorSteps, OperatorStep{
			Target: strings.TrimSpace(op.Target), After: StepKind(strings.ToLower(strings.TrimSpace(string(op.After)))),
		})
	}
	for _, hs := range c.HostSettings {
		out.HostSettings = append(out.HostSettings, HostSetting{
			Repo: normRepo(hs.Repo), Key: strings.TrimSpace(hs.Key), Value: strings.TrimSpace(hs.Value),
			MinVersion: strings.TrimSpace(hs.MinVersion),
		})
	}
	return out
}

func normRepo(r string) string { return strings.ToLower(strings.TrimSpace(r)) }

// Validate checks a document's structure against the trusted options. An
// undeclared coupling passes here, so a draft can be stored and shown;
// CheckApprovable refuses it.
func Validate(c Control, o Options) error {
	c = c.Normalize()
	if len(c.Items) == 0 {
		return refuse(CodeInvalidControl, "release control names no items")
	}
	seen := map[string]bool{}
	for i, it := range c.Items {
		switch {
		case it.PR < 0 || (it.PR == 0 && it.Epic == ""):
			return refuse(CodeInvalidControl, "items[%d] needs a pull request number or an epic", i)
		case seen[it.Name()]:
			return refuse(CodeInvalidControl, "item %s is listed twice", it.Name())
		case it.Coupling != CouplingUndeclared && it.Coupling != CouplingNone && it.Coupling != CouplingCompanion:
			return refuse(CodeInvalidControl, "item %s has coupling %q, want %q or %q", it.Name(), it.Coupling, CouplingNone, CouplingCompanion)
		case it.MinClientVersion != "" && !validVersion(it.MinClientVersion):
			return refuse(CodeInvalidControl, "item %s has invalid minClientVersion %q", it.Name(), it.MinClientVersion)
		case it.MinClientVersion != "" && strings.TrimSpace(o.PlanVersion) != "":
			if order, ok := hubversion.Compare(it.MinClientVersion, strings.TrimSpace(o.PlanVersion)); ok && order > 0 {
				return refuse(CodeInvalidControl, "item %s has minClientVersion %q above the plan's version %q", it.Name(), it.MinClientVersion, strings.TrimSpace(o.PlanVersion))
			}
		}
		seen[it.Name()] = true
	}
	if err := validateCompanions(c.Companions); err != nil {
		return err
	}
	if err := validateOperatorSteps(c.OperatorSteps, o); err != nil {
		return err
	}
	if err := validateHostSettings(c.HostSettings, o); err != nil {
		return err
	}
	if c.SoakMinutes != 0 && (c.SoakMinutes < MinSoakMinutes || c.SoakMinutes > MaxSoakMinutes) {
		return refuse(CodeInvalidControl, "soakMinutes %d is outside %d..%d", c.SoakMinutes, MinSoakMinutes, MaxSoakMinutes)
	}
	if c.DatabaseRollback != DatabaseRollbackProven && c.DatabaseRollback != DatabaseRollbackUnproven {
		return refuse(CodeInvalidControl, "databaseRollback %q, want %q or %q", c.DatabaseRollback, DatabaseRollbackProven, DatabaseRollbackUnproven)
	}
	return nil
}

func validateCompanions(cs []Companion) error {
	seen, rollouts := map[string]bool{}, 0
	for i, cp := range cs {
		key := cp.Repo + "#" + strconv.Itoa(cp.PR)
		switch {
		case !validRepo(cp.Repo):
			return refuse(CodeInvalidControl, "companions[%d] repo %q is not owner/name", i, cp.Repo)
		case cp.PR <= 0:
			return refuse(CodeInvalidControl, "companions[%d] needs a pull request number", i)
		case cp.Kind != CompanionRollout && cp.Kind != CompanionChange:
			return refuse(CodeInvalidControl, "companions[%d] kind %q, want %q or %q", i, cp.Kind, CompanionRollout, CompanionChange)
		case seen[key]:
			return refuse(CodeInvalidControl, "companion %s is listed twice", key)
		}
		seen[key] = true
		if cp.Kind == CompanionRollout {
			rollouts++
		}
	}
	if rollouts > 1 {
		return refuse(CodeInvalidControl, "release control names %d rollout companions, at most 1", rollouts)
	}
	return nil
}

func validateOperatorSteps(ops []OperatorStep, o Options) error {
	afters := operatorAfters(o.Archetype, o.Fleet)
	seen := map[string]bool{}
	for i, op := range ops {
		switch {
		case op.Target == "":
			return refuse(CodeInvalidControl, "operatorSteps[%d] names no target", i)
		case !slices.Contains(o.OperatorTargets, op.Target):
			return &Error{Code: CodeUnknownTarget, Item: op.Target,
				msg: fmt.Sprintf("operator target %q is not configured in the trusted config", op.Target)}
		case seen[op.Target]:
			return refuse(CodeInvalidControl, "operator target %q is listed twice", op.Target)
		case !slices.Contains(afters, op.After):
			return refuse(CodeInvalidControl, "operator target %q runs after %q, which a %s repository does not have", op.Target, op.After, archetypeName(o.Archetype))
		}
		seen[op.Target] = true
	}
	return nil
}

func validateHostSettings(hs []HostSetting, o Options) error {
	keys := o.HostSettingKeys
	if keys == nil {
		keys = DefaultHostSettingKeys
	}
	seen := map[string]bool{}
	for i, s := range hs {
		key := s.Repo + " " + s.Key
		switch {
		case !validRepo(s.Repo):
			return refuse(CodeInvalidControl, "hostSettings[%d] repo %q is not owner/name", i, s.Repo)
		case !slices.Contains(keys, s.Key):
			return &Error{Code: CodeUnknownHostSetting, Item: s.Key,
				msg: fmt.Sprintf("host setting %q is not on the client's settings list", s.Key)}
		case s.Value == "":
			return refuse(CodeInvalidControl, "host setting %q has no value", s.Key)
		case !validVersion(s.MinVersion):
			return refuse(CodeInvalidControl, "host setting %q has invalid minVersion %q", s.Key, s.MinVersion)
		case seen[key]:
			return refuse(CodeInvalidControl, "host setting %q for %s is listed twice", s.Key, s.Repo)
		}
		seen[key] = true
	}
	return nil
}

func validRepo(r string) bool {
	owner, name, ok := strings.Cut(r, "/")
	return ok && owner != "" && name != "" && !strings.ContainsAny(name, "/ ") && !strings.Contains(owner, " ")
}

func validVersion(v string) bool {
	_, ok := hubversion.Compare(v, v)
	return ok
}

// CheckApprovable validates c and refuses it when any item does not declare
// its coupling. The refusal names the first such item (the hub answers 409).
func CheckApprovable(c Control, o Options) error {
	if err := Validate(c, o); err != nil {
		return err
	}
	for _, it := range c.Normalize().Items {
		if it.Coupling == CouplingUndeclared {
			return &Error{Code: CodeUndeclaredCoupling, Item: it.Name(),
				msg: fmt.Sprintf("item %s does not declare whether settings must ship with it", it.Name())}
		}
	}
	return nil
}

// CoversPR reports whether the plan names the pull request as an item or,
// for another repository, as a companion. repo is empty for the plan's own
// repository.
func (c Control) CoversPR(repo string, pr int) bool {
	if pr <= 0 {
		return false
	}
	c = c.Normalize()
	if repo = normRepo(repo); repo == "" {
		return slices.ContainsFunc(c.Items, func(i Item) bool { return i.PR == pr })
	}
	return slices.ContainsFunc(c.Companions, func(cp Companion) bool { return cp.Repo == repo && cp.PR == pr })
}

// CoversEpic reports whether the plan names the epic as an item.
func (c Control) CoversEpic(epic string) bool {
	epic = strings.TrimSpace(epic)
	return epic != "" && slices.ContainsFunc(c.Items, func(i Item) bool { return strings.EqualFold(strings.TrimSpace(i.Epic), epic) })
}

// CoversOperatorTarget reports whether the plan names the operator target.
func (c Control) CoversOperatorTarget(target string) bool {
	target = strings.TrimSpace(target)
	return target != "" && slices.ContainsFunc(c.OperatorSteps, func(o OperatorStep) bool { return strings.TrimSpace(o.Target) == target })
}

// OperatorStepState is the run state while the plan's operator step for
// target is current: the state of the step kind it runs after. It is false
// when the plan does not name target or the step follows a kind no operator
// step may follow (prepare, promote, rollback), so a caller failing closed
// on false never treats a rolling-back, retrying or waiting run as at the
// step.
func (c Control) OperatorStepState(target string) (RunState, bool) {
	target = strings.TrimSpace(target)
	i := slices.IndexFunc(c.OperatorSteps, func(o OperatorStep) bool { return target != "" && strings.TrimSpace(o.Target) == target })
	if i < 0 {
		return RunStateNone, false
	}
	after := c.OperatorSteps[i].After
	for _, a := range []Archetype{ArchetypeVersionedArtifact, ArchetypeStagedMonorepo, ArchetypeContinuousGitOps} {
		if slices.Contains(operatorAfters(a, true), after) {
			return stateOfKind(after), true
		}
	}
	return RunStateNone, false
}

// EffectiveSoakMinutes is the soak length of a run: the configured length for
// the risk (DefaultSoakMinutes or DefaultSoakMinutesHighRisk when a
// configured value is 0), raised to the plan's SoakMinutes when that is
// longer. A plan can only make a soak stricter, never shorter.
func EffectiveSoakMinutes(c Control, configured, configuredHighRisk int, highRisk bool) int {
	base := configured
	if base <= 0 {
		base = DefaultSoakMinutes
	}
	if highRisk {
		base = configuredHighRisk
		if base <= 0 {
			base = DefaultSoakMinutesHighRisk
		}
	}
	return max(base, c.SoakMinutes)
}

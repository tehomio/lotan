package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// Provider names a subscription family. Its value is the stock base provider
// id and the label the snapshot carries.
type Provider string

const (
	// Anthropic is the Claude subscription family.
	Anthropic Provider = "anthropic"
	// Codex is the Codex (ChatGPT) subscription family.
	Codex Provider = "openai-codex"
	// ProviderGoogleAIUltra is the native Pi Google AI Ultra provider. It has
	// no OAuth rotation: its quota is the optional agy Gemini section of the
	// snapshot (gemini-5h and gemini-weekly).
	ProviderGoogleAIUltra Provider = "google-ai-ultra"
)

// MaxRotationMembers bounds one family's rotation. A longer configured
// rotation is refused, never truncated.
const MaxRotationMembers = 16

// MemberID names one rotation member. AccountID is a stable, non-secret
// configured slot label unique within its family; PiProvider is the exact
// public Pi model provider id the stock selection resolves to. Neither is
// derived from a credential.
type MemberID struct {
	AccountID  string
	PiProvider string
}

// Rotation is one family's effective members in stock order.
type Rotation struct {
	Provider Provider
	Members  []MemberID
}

// Rotations holds the OAuth-polled families in snapshot order. The order is a
// wire order only; the primary provider and weights come from configuration.
// ResolveRotations answers Claude, then Codex.
type Rotations []Rotation

// StockPolicySource resolves one family's effective stock rotation without
// access to any credential store. A nil error means the rotation is known; the
// stock source (NewStockPolicy) never answers an empty one, because a family
// that no enabled pool names rotates its base login alone. ResolveRotations
// still accepts an empty slice with a nil error from another source as an
// authoritative empty rotation; any error means the rotation is unknown.
type StockPolicySource interface {
	EffectiveRotation(ctx context.Context, projectRoot string, provider Provider) ([]MemberID, error)
}

// ErrRotationUnresolved is wrapped by every refusal to name a rotation. An
// unresolved rotation is unknown, never empty: it proves no match and
// discovers no provider.
var ErrRotationUnresolved = errors.New("usage: effective rotation unresolved")

// The classes below wrap ErrRotationUnresolved. None carries a path or file
// content.
var (
	// ErrRotationMalformed reports a policy file or member that cannot be read
	// as the stock schema.
	ErrRotationMalformed = fmt.Errorf("%w: malformed policy", ErrRotationUnresolved)
	// ErrRotationAmbiguous reports a policy with more than one candidate
	// effective pool, or a repeated selector.
	ErrRotationAmbiguous = fmt.Errorf("%w: ambiguous pool selection", ErrRotationUnresolved)
	// ErrRotationUnsupported reports a pool whose member order is not the
	// stored order (any strategy other than round-robin).
	ErrRotationUnsupported = fmt.Errorf("%w: unsupported pool strategy", ErrRotationUnresolved)
	// ErrRotationUnproven reports a member that the stored policy does not
	// prove belongs to its family.
	ErrRotationUnproven = fmt.Errorf("%w: member not proved by policy", ErrRotationUnresolved)
	// ErrRotationOverLimit reports a rotation longer than MaxRotationMembers.
	ErrRotationOverLimit = fmt.Errorf("%w: more than %d members", ErrRotationUnresolved, MaxRotationMembers)
	// ErrRotationUnreadable reports a policy file that exists but cannot be
	// read within bounds.
	ErrRotationUnreadable = fmt.Errorf("%w: policy unreadable", ErrRotationUnresolved)
)

var memberLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func validLabel(s string) bool { return memberLabel.MatchString(s) }

// ResolveRotations resolves both families through inputs, Claude first. It
// never reads a credential. It fails when either family fails or when the
// result is over the limit or ambiguous: a partial answer is never returned.
// A source that can resolve both families from one read of the policy
// (NewStockPolicy's) is asked once, so the two rotations come from one view.
func ResolveRotations(ctx context.Context, projectRoot string, inputs StockPolicySource) (Rotations, error) {
	var out Rotations
	if err := ctx.Err(); err != nil {
		return Rotations{}, err
	}
	if inputs == nil {
		return Rotations{}, ErrRotationUnresolved
	}
	if both, ok := inputs.(interface {
		resolveBoth(ctx context.Context, projectRoot string) (Rotations, error)
	}); ok {
		var err error
		if out, err = both.resolveBoth(ctx, projectRoot); err != nil {
			return Rotations{}, err
		}
	} else {
		for _, p := range []Provider{Anthropic, Codex} {
			members, err := inputs.EffectiveRotation(ctx, projectRoot, p)
			if err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return Rotations{}, cerr
				}
				if errors.Is(err, ErrRotationUnresolved) {
					return Rotations{}, err
				}
				return Rotations{}, ErrRotationUnresolved
			}
			out = append(out, Rotation{Provider: p, Members: append([]MemberID{}, members...)})
		}
	}
	if err := validateRotations(out); err != nil {
		return Rotations{}, err
	}
	return out, nil
}

// validateRotations checks that there is at least one family, each with a safe
// and distinct provider label, and every member: at most MaxRotationMembers,
// safe labels, and no AccountID or PiProvider repeated within a family.
func validateRotations(r Rotations) error {
	if len(r) == 0 {
		return ErrRotationMalformed
	}
	providers := map[Provider]bool{}
	for _, rot := range r {
		if !validLabel(string(rot.Provider)) || providers[rot.Provider] || rot.Members == nil {
			return ErrRotationMalformed
		}
		providers[rot.Provider] = true
		if len(rot.Members) > MaxRotationMembers {
			return ErrRotationOverLimit
		}
		accounts := map[string]bool{}
		selectors := map[string]bool{}
		for _, m := range rot.Members {
			if !validLabel(m.AccountID) || !validLabel(m.PiProvider) {
				return ErrRotationMalformed
			}
			if accounts[m.AccountID] || selectors[m.PiProvider] {
				return ErrRotationAmbiguous
			}
			accounts[m.AccountID], selectors[m.PiProvider] = true, true
		}
	}
	return nil
}

const (
	// PolicyFileName is the stock global policy file inside the agent
	// directory; the project copy is <project>/.pi/PolicyFileName.
	PolicyFileName = "multi-pass.json"
	// maxPolicyBytes bounds one policy file read.
	maxPolicyBytes = 256 << 10
)

// NewStockPolicy returns the production StockPolicySource. It reads only
// <agentDir>/multi-pass.json and <projectRoot>/.pi/multi-pass.json, the two
// non-credential policy files of pi-multi-pass 1.14.0, and applies that
// extension's own precedence: a project pools list replaces the global one,
// and a project allowlist filters pool members. agentDir is Pi's agent
// directory and is an explicit input, never inferred; the credential store in
// it is never opened.
//
// The policy the stock extension also takes from the MULTI_SUB environment
// variable of the Pi process is invisible here; a pool member that only that
// variable proves is refused as unproven.
//
// It is conservative where the stock extension is lenient: a malformed file,
// a wrongly typed field, more than one enabled pool for a family, a member
// shared between pools, a repeated pool name and any strategy other than
// round-robin are errors, never a guessed rotation. A family that no enabled
// pool names resolves to its base login alone.
func NewStockPolicy(agentDir string) StockPolicySource {
	return &filePolicy{agentDir: agentDir, read: readPolicyFile}
}

type filePolicy struct {
	agentDir string
	// read returns a policy file's bytes; found is false for a missing file.
	read func(path string) (raw []byte, found bool, err error)
}

// EffectiveRotation returns the members of provider's single static rotation
// under the policy files of agentDir and projectRoot, or the ErrRotation* error
// that says why the family has none.
func (p *filePolicy) EffectiveRotation(ctx context.Context, projectRoot string, provider Provider) ([]MemberID, error) {
	both, err := p.resolveBoth(ctx, projectRoot)
	if err != nil {
		return nil, err
	}
	for _, r := range both {
		if r.Provider == provider {
			return r.Members, nil
		}
	}
	return nil, ErrRotationMalformed
}

func (p *filePolicy) resolveBoth(ctx context.Context, projectRoot string) (Rotations, error) {
	if err := ctx.Err(); err != nil {
		return Rotations{}, err
	}
	view, err := p.load(projectRoot)
	if err != nil {
		return Rotations{}, err
	}
	var out Rotations
	for _, fam := range []Provider{Anthropic, Codex} {
		members, err := view.rotation(fam)
		if err != nil {
			return Rotations{}, err
		}
		out = append(out, Rotation{Provider: fam, Members: members})
	}
	return out, nil
}

// subEntry is one stored subscription: provider plus index (0 when unset).
type subEntry struct {
	provider string
	index    int
}

type poolEntry struct {
	name, baseProvider string
	members            []string
	enabled            bool
	strategy           string
}

// policyView is the effective stock policy of one pass.
type policyView struct {
	subs  []subEntry
	pools []poolEntry
}

func (p *filePolicy) load(projectRoot string) (policyView, error) {
	global, _, err := p.readDoc(filepath.Join(p.agentDir, PolicyFileName), false)
	if err != nil {
		return policyView{}, err
	}
	project, haveProject, err := p.readDoc(filepath.Join(projectRoot, ".pi", PolicyFileName), true)
	if err != nil {
		return policyView{}, err
	}
	subs := normalizeSubs(global.subs)
	pools := global.pools
	if haveProject {
		subs, pools = applyProject(subs, pools, project)
	}
	return policyView{subs: subs, pools: pools}, nil
}

// readDoc reads and parses one policy file; found is false, with an empty
// document, for a missing file.
func (p *filePolicy) readDoc(path string, project bool) (doc policyDoc, found bool, err error) {
	raw, found, err := p.read(path)
	if err != nil || !found {
		return policyDoc{}, false, err
	}
	doc, err = parsePolicy(raw, project)
	if err != nil {
		return policyDoc{}, false, err
	}
	return doc, true, nil
}

// applyProject applies the project file's precedence: its pools list replaces
// the global one and its allowlist filters subscriptions and pool members.
func applyProject(subs []subEntry, pools []poolEntry, project policyDoc) ([]subEntry, []poolEntry) {
	allowed := normalizeAllowed(project.allowed)
	if allowed != nil {
		subs = filterSubs(subs, allowed)
	}
	if project.havePools {
		pools = project.pools
	}
	if allowed != nil {
		pools = filterPools(pools, allowed)
	}
	return subs, pools
}

func filterSubs(subs []subEntry, allowed map[string]bool) []subEntry {
	keep := make([]subEntry, 0, len(subs))
	for _, s := range subs {
		if allowed[s.name()] {
			keep = append(keep, s)
		}
	}
	return keep
}

func (s subEntry) name() string { return fmt.Sprintf("%s-%d", s.provider, s.index) }

// normalizeSubs numbers every entry without a positive index from 2 upward
// within its provider, in list order, skipping indexes already used: the
// stock normalizeEntries.
func normalizeSubs(in []subEntry) []subEntry {
	used := map[string]map[int]bool{}
	for _, e := range in {
		if e.index > 0 {
			if used[e.provider] == nil {
				used[e.provider] = map[int]bool{}
			}
			used[e.provider][e.index] = true
		}
	}
	next := map[string]int{}
	out := make([]subEntry, 0, len(in))
	for _, e := range in {
		if e.index <= 0 {
			n := next[e.provider]
			if n == 0 {
				n = 2
			}
			if used[e.provider] == nil {
				used[e.provider] = map[int]bool{}
			}
			for used[e.provider][n] {
				n++
			}
			e.index = n
			used[e.provider][n] = true
			next[e.provider] = n + 1
		}
		out = append(out, e)
	}
	return out
}

// normalizeAllowed is the stock normalizeAllowedProviderNames: trimmed, de-duplicated,
// blanks dropped; nil when nothing remains (no restriction).
func normalizeAllowed(in []string) map[string]bool {
	var out map[string]bool
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[v] = true
	}
	return out
}

// filterPools keeps each pool's allowed members and drops pools left empty:
// the stock filterPoolsByAllowedProviders.
func filterPools(pools []poolEntry, allowed map[string]bool) []poolEntry {
	var out []poolEntry
	for _, p := range pools {
		kept := make([]string, 0, len(p.members))
		for _, m := range p.members {
			if allowed[m] {
				kept = append(kept, m)
			}
		}
		if len(kept) == 0 {
			continue
		}
		p.members = kept
		out = append(out, p)
	}
	return out
}

// rotation returns family fam's members.
//
// A family that no enabled pool names is not empty: stock then uses the
// family's base login alone, so the rotation is that one member (the same
// MemberID provenMembers yields for the base login inside a pool). The pool
// checks in familyPools still run first, so an ambiguous policy is refused
// even when this family has no pool. The base login is not proved to hold a
// credential here; the resolver never opens a credential store.
//
// The stock PoolManager maps each member to a pool (the last enabled pool
// naming it wins) and keys pools by name, then picks the pool of the session's
// live provider. A family therefore has a single static rotation only when
// exactly one enabled pool names it, no member or pool name is shared, and the
// pool keeps round-robin order.
func (v policyView) rotation(fam Provider) ([]MemberID, error) {
	mine, err := v.familyPools(fam)
	if err != nil {
		return nil, err
	}
	if len(mine) == 0 {
		return []MemberID{{AccountID: string(fam), PiProvider: string(fam)}}, nil
	}
	if len(mine) > 1 {
		return nil, ErrRotationAmbiguous
	}
	pool := mine[0]
	if pool.strategy != "" && pool.strategy != "round-robin" {
		return nil, ErrRotationUnsupported
	}
	return v.provenMembers(pool, fam)
}

// familyPools returns the enabled pools of fam, after checking that no enabled
// pool name or member is repeated anywhere in the policy.
func (v policyView) familyPools(fam Provider) ([]poolEntry, error) {
	names := map[string]bool{}
	owners := map[string]bool{}
	var mine []poolEntry
	for _, p := range v.pools {
		if !p.enabled {
			continue
		}
		if names[p.name] {
			return nil, ErrRotationAmbiguous
		}
		names[p.name] = true
		if err := claimMembers(p, owners); err != nil {
			return nil, err
		}
		if p.baseProvider == string(fam) {
			mine = append(mine, p)
		}
	}
	return mine, nil
}

// claimMembers records p's members in owners, refusing a member that p repeats
// or that an earlier pool already owns.
func claimMembers(p poolEntry, owners map[string]bool) error {
	seen := map[string]bool{}
	for _, m := range p.members {
		if seen[m] || owners[m] {
			return ErrRotationAmbiguous
		}
		seen[m] = true
	}
	for m := range seen {
		owners[m] = true
	}
	return nil
}

// provenMembers returns pool's members in order, each proved to exist: the
// family's own login or one of its stored subscriptions.
func (v policyView) provenMembers(pool poolEntry, fam Provider) ([]MemberID, error) {
	proved := map[string]bool{string(fam): true}
	for _, s := range v.subs {
		if s.provider == string(fam) {
			proved[s.name()] = true
		}
	}
	out := make([]MemberID, 0, len(pool.members))
	for _, m := range pool.members {
		if !proved[m] {
			return nil, ErrRotationUnproven
		}
		out = append(out, MemberID{AccountID: m, PiProvider: m})
	}
	return out, nil
}

// policyDoc is one parsed policy file.
type policyDoc struct {
	subs      []subEntry
	pools     []poolEntry
	havePools bool
	allowed   []string
}

// parsePolicy decodes the fields of a policy file this package uses. Fields it
// does not use are ignored; a used field of the wrong type is an error.
func parsePolicy(raw []byte, project bool) (policyDoc, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return policyDoc{}, ErrRotationMalformed
	}
	var doc policyDoc
	if err := doc.readPools(top); err != nil {
		return policyDoc{}, err
	}
	if project {
		if err := doc.readAllowed(top); err != nil {
			return policyDoc{}, err
		}
	} else if err := doc.readSubs(top); err != nil {
		return policyDoc{}, err
	}
	return doc, nil
}

func (d *policyDoc) readPools(top map[string]json.RawMessage) error {
	v, ok := top["pools"]
	if !ok {
		return nil
	}
	pools, err := parsePools(v)
	if err != nil {
		return err
	}
	d.pools, d.havePools = pools, true
	return nil
}

func (d *policyDoc) readSubs(top map[string]json.RawMessage) error {
	v, ok := top["subscriptions"]
	if !ok {
		return nil
	}
	subs, err := parseSubs(v)
	if err != nil {
		return err
	}
	d.subs = subs
	return nil
}

func (d *policyDoc) readAllowed(top map[string]json.RawMessage) error {
	v, ok := top["allowedSubs"]
	if !ok {
		return nil
	}
	var allowed []string
	if err := json.Unmarshal(v, &allowed); err != nil {
		return ErrRotationMalformed
	}
	d.allowed = allowed
	return nil
}

func parseSubs(raw json.RawMessage) ([]subEntry, error) {
	var items []struct {
		Provider *string `json:"provider"`
		Index    *int    `json:"index"`
	}
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, ErrRotationMalformed
	}
	out := make([]subEntry, 0, len(items))
	for _, it := range items {
		if it.Provider == nil || *it.Provider == "" || (it.Index != nil && *it.Index < 0) {
			return nil, ErrRotationMalformed
		}
		e := subEntry{provider: *it.Provider}
		if it.Index != nil {
			e.index = *it.Index
		}
		out = append(out, e)
	}
	return out, nil
}

func parsePools(raw json.RawMessage) ([]poolEntry, error) {
	var items []struct {
		Name         *string   `json:"name"`
		BaseProvider *string   `json:"baseProvider"`
		Members      *[]string `json:"members"`
		Enabled      *bool     `json:"enabled"`
		Strategy     *string   `json:"strategy"`
	}
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, ErrRotationMalformed
	}
	out := make([]poolEntry, 0, len(items))
	for _, it := range items {
		if it.Name == nil || it.BaseProvider == nil || it.Members == nil {
			return nil, ErrRotationMalformed
		}
		p := poolEntry{name: *it.Name, baseProvider: *it.BaseProvider, members: *it.Members}
		if it.Enabled != nil {
			p.enabled = *it.Enabled
		}
		if it.Strategy != nil {
			p.strategy = *it.Strategy
		}
		out = append(out, p)
	}
	return out, nil
}

// readPolicyFile reads one policy file: opened non-blocking so a FIFO cannot
// stall it, required to be a regular file, and read in at most maxPolicyBytes.
func readPolicyFile(path string) ([]byte, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, false, nil
		}
		return nil, false, ErrRotationUnreadable
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, ErrRotationUnreadable
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPolicyBytes+1))
	if err != nil || len(raw) > maxPolicyBytes {
		return nil, false, ErrRotationUnreadable
	}
	return bytes.Clone(raw), true, nil
}

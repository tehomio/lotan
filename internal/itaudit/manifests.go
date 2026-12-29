// manifests.go holds the structural coverage manifests and the parsers that
// read the real surfaces they must match: built-in supervisor plugins, hub
// HTTP routes and gRPC RPCs, top-level CLI commands and the committed-config
// trust boundary. doc.go owns this package's doc comment; the blank line
// below keeps this header out of package-doc position.

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Sources the structural checks read.
const (
	configDir      = "internal/config"
	pluginsFunc    = "BuiltinSupervisorPlugins"
	routesFile     = "internal/hubserver/http.go"
	protoFile      = "proto/lotan/hub/v1/hub.proto"
	cliDir         = "internal/cli"
	dispatchFile   = "internal/cli/dispatch.go"
	cliMainFile    = "internal/cli/main.go"
	handlersFunc   = "commandHandlers"
	commandVar     = "command"
	enterpriseFile = "internal/config/enterprise.go"
	allowlistVar   = "committableKeys"
	configStruct   = "Config"
)

// Hub auth tiers.
const (
	AuthPublic  = "public"
	AuthWorker  = "worker"
	AuthAdmin   = "admin"
	AuthWebhook = "webhook"
	// AuthOIDC: only a GitHub Actions OIDC token for the hub (the release
	// step claim and result routes); hub tokens are refused there.
	AuthOIDC = "oidc"
)

// Trust classes of a top-level config key, derived from committableKeys.
const (
	// TrustLocalOnly: no committed layer may set anything below the key.
	TrustLocalOnly = "local-only"
	// TrustMixed: some keys below it are allowlisted, the rest local-only.
	TrustMixed = "mixed"
	// TrustCommittable: the key itself is allowlisted, with all it holds.
	TrustCommittable = "committable"
)

// Coverage forms. A coverage is "it:<IT-ID>[,<IT-ID>...]", "offline-audited"
// (commands a mise offline audit runs) or "unit-only:<reason>". The manifest
// is sealed: the Wave-1 "pending:<task>" waiver is rejected, so every surface
// is bound to a scenario or explicitly classified.
const (
	coverIT      = "it:"
	coverOffline = "offline-audited"
	coverUnit    = "unit-only:"
	coverPending = "pending:"
)

// Entry is an auth-tiered surface (an HTTP route or a gRPC RPC).
type Entry struct {
	Auth     string
	Coverage string
}

// Manifest is the structural coverage the audit holds the repository to.
type Manifest struct {
	// Plugins maps each built-in supervisor plugin name to its coverage;
	// an it: coverage must name IT-SUP-* scenarios.
	Plugins map[string]string
	// Routes maps each hub mux pattern ("GET /healthz") to its entry.
	Routes map[string]Entry
	// RPCs maps each HubService RPC name to its entry.
	RPCs map[string]Entry
	// Commands maps each top-level CLI command to its coverage.
	Commands map[string]string
	// ConfigTables maps each top-level Config key to its trust class.
	ConfigTables map[string]string
}

// checkManifest compares m to the repository's real surfaces and validates
// every coverage. It returns the findings; an error means a surface could not
// be read at all.
func checkManifest(fsys fs.FS, m Manifest, scenarios []scenario) ([]Finding, error) {
	ids := map[string]bool{}
	for _, s := range scenarios {
		ids[s.ID] = true
	}
	var out []Finding
	coverage := func(file, kind, key, cov, idPrefix string, offlineOK bool) {
		if problem := validCoverage(cov, ids, idPrefix, offlineOK); problem != "" {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("%s %q: %s", kind, key, problem)})
		}
	}
	auth := func(file, kind, key, tier string) {
		if tier != AuthPublic && tier != AuthWorker && tier != AuthAdmin && tier != AuthWebhook && tier != AuthOIDC {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("%s %q: auth tier %q must be public, worker, admin, webhook or oidc", kind, key, tier)})
		}
	}

	plugins, err := readPlugins(fsys)
	if err != nil {
		return nil, err
	}
	out = append(out, compareSets(configDir, "supervisor plugin", plugins, slices.Collect(maps.Keys(m.Plugins)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Plugins)) {
		coverage(configDir, "supervisor plugin", k, m.Plugins[k], "IT-SUP-", false)
	}

	routes, err := readRoutes(fsys)
	if err != nil {
		return nil, err
	}
	out = append(out, compareSets(routesFile, "hub route", routes, slices.Collect(maps.Keys(m.Routes)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Routes)) {
		auth(routesFile, "hub route", k, m.Routes[k].Auth)
		coverage(routesFile, "hub route", k, m.Routes[k].Coverage, "IT-", false)
	}

	rpcs, err := readRPCs(fsys)
	if err != nil {
		return nil, err
	}
	out = append(out, compareSets(protoFile, "hub RPC", rpcs, slices.Collect(maps.Keys(m.RPCs)))...)
	for _, k := range slices.Sorted(maps.Keys(m.RPCs)) {
		auth(protoFile, "hub RPC", k, m.RPCs[k].Auth)
		coverage(protoFile, "hub RPC", k, m.RPCs[k].Coverage, "IT-", false)
	}

	commands, err := readCommands(fsys)
	if err != nil {
		return nil, err
	}
	out = append(out, compareSets(dispatchFile, "CLI command", commands, slices.Collect(maps.Keys(m.Commands)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Commands)) {
		coverage(dispatchFile, "CLI command", k, m.Commands[k], "IT-", true)
	}

	classes, stale, err := readTrustClasses(fsys)
	if err != nil {
		return nil, err
	}
	for _, s := range stale {
		out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: enterpriseFile,
			Message: fmt.Sprintf("%s entry %q names no top-level %s key", allowlistVar, s, configStruct)})
	}
	out = append(out, compareSets(configDir, "config table", slices.Collect(maps.Keys(classes)), slices.Collect(maps.Keys(m.ConfigTables)))...)
	for _, k := range slices.Sorted(maps.Keys(m.ConfigTables)) {
		want, ok := classes[k]
		if ok && m.ConfigTables[k] != want {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: enterpriseFile,
				Message: fmt.Sprintf("config table %q is %s under %s but the manifest classifies it %s; review the trust boundary and update the manifest", k, want, allowlistVar, m.ConfigTables[k])})
		}
	}
	return out, nil
}

// compareSets reports what the source has that the manifest lacks
// (missing) and what the manifest lists that the source no longer has
// (stale).
func compareSets(file, kind string, source, manifest []string) []Finding {
	var out []Finding
	for _, s := range sortedUnique(source) {
		if !slices.Contains(manifest, s) {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("%s %q is missing from internal/itaudit/manifests.go", kind, s)})
		}
	}
	for _, s := range sortedUnique(manifest) {
		if !slices.Contains(source, s) {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("stale manifest entry: %s %q no longer exists", kind, s)})
		}
	}
	return out
}

func sortedUnique(s []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(s)))
}

// validCoverage checks one coverage string and returns the problem with it,
// or "". it: IDs must be registered scenarios starting with idPrefix.
func validCoverage(cov string, ids map[string]bool, idPrefix string, offlineOK bool) string {
	switch {
	case strings.HasPrefix(cov, coverIT):
		for id := range strings.SplitSeq(strings.TrimPrefix(cov, coverIT), ",") {
			id = strings.TrimSpace(id)
			switch {
			case !strings.HasPrefix(id, idPrefix) || !idPattern.MatchString(id):
				return fmt.Sprintf("coverage %q must name %s* scenario IDs", cov, idPrefix)
			case !ids[id]:
				return fmt.Sprintf("coverage names %s, which no itest.Register call registers", id)
			}
		}
		return ""
	case cov == coverOffline && offlineOK:
		return ""
	case strings.HasPrefix(cov, coverUnit) && strings.TrimSpace(strings.TrimPrefix(cov, coverUnit)) != "":
		return ""
	case strings.HasPrefix(cov, coverPending):
		return fmt.Sprintf("coverage %q is a pending waiver, which the sealed manifest rejects; bind it to an it: scenario or classify it unit-only:<reason>", cov)
	}
	forms := "it:<IT-ID> or unit-only:<reason>"
	if offlineOK {
		forms = "it:<IT-ID>, offline-audited or unit-only:<reason>"
	}
	return fmt.Sprintf("coverage %q must be %s", cov, forms)
}

// goFile is one parsed Go file.
type goFile struct {
	name string
	file *ast.File
}

// parseDir parses every non-test .go file directly in dir.
func parseDir(fsys fs.FS, dir string) ([]goFile, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []goFile
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parseFile(fsys, path.Join(dir, n))
		if err != nil {
			return nil, err
		}
		out = append(out, goFile{name: path.Join(dir, n), file: f})
	}
	return out, nil
}

func parseFile(fsys fs.FS, name string) (*ast.File, error) {
	src, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	return parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
}

// stringValue unquotes a string literal.
func stringValue(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}

// findFunc finds a package-level function declaration by name.
func findFunc(files []goFile, name string) *ast.FuncDecl {
	for _, f := range files {
		for _, d := range f.file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == name {
				return fd
			}
		}
	}
	return nil
}

// readPlugins reads the built-in plugin names: the leading string literal of
// each element of the slice literal BuiltinSupervisorPlugins returns.
func readPlugins(fsys fs.FS) ([]string, error) {
	files, err := parseDir(fsys, configDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", configDir, err)
	}
	fn := findFunc(files, pluginsFunc)
	if fn == nil || fn.Body == nil {
		return nil, fmt.Errorf("%s: no func %s", configDir, pluginsFunc)
	}
	var names []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		for _, r := range ret.Results {
			lit, ok := r.(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, el := range lit.Elts {
				if call, ok := el.(*ast.CallExpr); ok && len(call.Args) > 0 {
					if s, ok := stringValue(call.Args[0]); ok {
						names = append(names, s)
					}
				}
			}
		}
		return true
	})
	if len(names) == 0 {
		return nil, fmt.Errorf("%s: found no plugin names in %s", configDir, pluginsFunc)
	}
	return names, nil
}

// readRoutes reads every literal pattern registered with HandleFunc or
// Handle in the hub's HTTP routes file.
func readRoutes(fsys fs.FS) ([]string, error) {
	f, err := parseFile(fsys, routesFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", routesFile, err)
	}
	var routes []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		if s, ok := stringValue(call.Args[0]); ok {
			routes = append(routes, s)
		}
		return true
	})
	if len(routes) == 0 {
		return nil, fmt.Errorf("%s: found no HandleFunc/Handle routes", routesFile)
	}
	return routes, nil
}

var rpcPattern = regexp.MustCompile(`(?m)^\s*rpc\s+(\w+)\s*\(`)

// readRPCs reads the rpc names declared in the hub proto.
func readRPCs(fsys fs.FS) ([]string, error) {
	src, err := fs.ReadFile(fsys, protoFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", protoFile, err)
	}
	var rpcs []string
	for _, m := range rpcPattern.FindAllStringSubmatch(string(src), -1) {
		rpcs = append(rpcs, m[1])
	}
	if len(rpcs) == 0 {
		return nil, fmt.Errorf("%s: found no rpc declarations", protoFile)
	}
	return rpcs, nil
}

// packageConsts collects a package's package-level string constants.
func packageConsts(files []goFile) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		for _, d := range f.file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := stringValue(vs.Values[i]); ok {
							out[name.Name] = s
						}
					}
				}
			}
		}
	}
	return out
}

// modulePath reads go.mod's module path.
func modulePath(fsys fs.FS) (string, error) {
	src, err := fs.ReadFile(fsys, "go.mod")
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	for line := range strings.SplitSeq(string(src), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", fmt.Errorf("go.mod declares no module")
}

// readCommands reads the top-level commands: every key of the map
// commandHandlers returns, resolved through internal/cli's package-level
// string constants, plus each command main.go dispatches before the registry
// (a `command == <const>` comparison, the constant possibly in another
// module package).
func readCommands(fsys fs.FS) ([]string, error) {
	files, err := parseDir(fsys, cliDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cliDir, err)
	}
	consts := packageConsts(files)
	resolve := func(e ast.Expr, imports map[string]string) (string, error) {
		switch v := e.(type) {
		case *ast.BasicLit:
			if s, ok := stringValue(v); ok {
				return s, nil
			}
		case *ast.Ident:
			if s, ok := consts[v.Name]; ok {
				return s, nil
			}
			return "", fmt.Errorf("cannot resolve command constant %s in %s", v.Name, cliDir)
		case *ast.SelectorExpr:
			x, ok := v.X.(*ast.Ident)
			if !ok || imports[x.Name] == "" {
				break
			}
			pkgFiles, err := parseDir(fsys, imports[x.Name])
			if err != nil {
				return "", fmt.Errorf("resolve %s.%s: %w", x.Name, v.Sel.Name, err)
			}
			if s, ok := packageConsts(pkgFiles)[v.Sel.Name]; ok {
				return s, nil
			}
			return "", fmt.Errorf("cannot resolve %s.%s in %s", x.Name, v.Sel.Name, imports[x.Name])
		}
		return "", fmt.Errorf("unsupported command key expression %T", e)
	}

	fn := findFunc(files, handlersFunc)
	if fn == nil || fn.Body == nil {
		return nil, fmt.Errorf("%s: no func %s", dispatchFile, handlersFunc)
	}
	var commands []string
	var rerr error
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return true
		}
		lit, ok := ret.Results[0].(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isMap := lit.Type.(*ast.MapType); !isMap {
			return true
		}
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			s, err := resolve(kv.Key, nil)
			if err != nil && rerr == nil {
				rerr = err
			}
			commands = append(commands, s)
		}
		return false
	})
	if rerr != nil {
		return nil, rerr
	}
	if len(commands) == 0 {
		return nil, fmt.Errorf("%s: found no command keys in %s", dispatchFile, handlersFunc)
	}

	mod, err := modulePath(fsys)
	if err != nil {
		return nil, err
	}
	mainAST, err := parseFile(fsys, cliMainFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cliMainFile, err)
	}
	imports := map[string]string{}
	for _, imp := range mainAST.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		rel, ok := strings.CutPrefix(p, mod+"/")
		if !ok {
			continue
		}
		name := path.Base(p)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = rel
	}
	ast.Inspect(mainAST, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok || be.Op != token.EQL {
			return true
		}
		other := be.Y
		if id, ok := be.Y.(*ast.Ident); ok && id.Name == commandVar {
			other = be.X
		} else if id, ok := be.X.(*ast.Ident); !ok || id.Name != commandVar {
			return true
		}
		s, err := resolve(other, imports)
		if err != nil {
			if rerr == nil {
				rerr = err
			}
			return true
		}
		commands = append(commands, s)
		return true
	})
	return commands, rerr
}

// readTrustClasses derives each top-level Config key's trust class from the
// committableKeys allowlist, and reports allowlist entries whose top-level
// key Config does not have.
func readTrustClasses(fsys fs.FS) (map[string]string, []string, error) {
	files, err := parseDir(fsys, configDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", configDir, err)
	}
	var top []string
	var allow []string
	for _, f := range files {
		for _, d := range f.file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					st, ok := s.Type.(*ast.StructType)
					if ok && s.Name.Name == configStruct {
						top = append(top, tomlKeys(st)...)
					}
				case *ast.ValueSpec:
					if f.name != enterpriseFile || len(s.Names) != 1 || s.Names[0].Name != allowlistVar {
						continue
					}
					allow = append(allow, stringSliceLits(s)...)
				}
			}
		}
	}
	if len(top) == 0 {
		return nil, nil, fmt.Errorf("%s: no type %s struct with keys", configDir, configStruct)
	}
	if len(allow) == 0 {
		return nil, nil, fmt.Errorf("%s: no %s entries", enterpriseFile, allowlistVar)
	}
	classes := map[string]string{}
	for _, k := range top {
		classes[k] = TrustLocalOnly
	}
	var stale []string
	for _, entry := range allow {
		head, _, dotted := strings.Cut(entry, ".")
		if _, ok := classes[head]; !ok {
			stale = append(stale, entry)
			continue
		}
		if !dotted {
			classes[head] = TrustCommittable
		} else if classes[head] != TrustCommittable {
			classes[head] = TrustMixed
		}
	}
	return classes, stale, nil
}

// tomlKeys are a struct's exported fields' TOML keys (the tag's name, else
// the field name lowercased).
func tomlKeys(st *ast.StructType) []string {
	var out []string
	for _, field := range st.Fields.List {
		tag := ""
		if field.Tag != nil {
			if t, err := strconv.Unquote(field.Tag.Value); err == nil {
				tag, _, _ = strings.Cut(reflect.StructTag(t).Get("toml"), ",")
			}
		}
		for _, name := range field.Names {
			if !name.IsExported() || tag == "-" {
				continue
			}
			if tag != "" {
				out = append(out, tag)
			} else {
				out = append(out, strings.ToLower(name.Name))
			}
		}
	}
	return out
}

// stringSliceLits collects the string elements of every []string{...}
// literal under n.
func stringSliceLits(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		at, ok := lit.Type.(*ast.ArrayType)
		if !ok {
			return true
		}
		if elt, ok := at.Elt.(*ast.Ident); !ok || elt.Name != "string" {
			return true
		}
		for _, el := range lit.Elts {
			if v, ok := stringValue(el); ok {
				out = append(out, v)
			}
		}
		return false
	})
	return out
}

// repoManifest is this repository's sealed structural coverage: every entry
// is bound to the Tier-1 scenarios that exercise it end to end, is audited
// offline by a mise task, or is classified unit-only with the reason its
// behavior is owned by unit tests instead (docs/testing.md).
var repoManifest = Manifest{
	Plugins: map[string]string{
		"alerts":       "it:IT-SUP-01,IT-SUP-05",
		"closeout":     "it:IT-SUP-01,IT-SUP-04",
		"defects":      "it:IT-SUP-09",
		"deploy":       "it:IT-SUP-01,IT-SUP-02",
		"devops":       "it:IT-SUP-08",
		"host_hygiene": "it:IT-SUP-01",
		"renovate":     "it:IT-SUP-01,IT-SUP-04",
		"security":     "it:IT-SUP-10",
		"self_release": "it:IT-SUP-01,IT-SUP-04",
		"unblock":      "it:IT-SUP-01",
		"vault":        "it:IT-SUP-01,IT-SUP-05",
	},
	Routes: map[string]Entry{
		"/":                                                {Auth: AuthPublic, Coverage: unitStaticUI},
		"/api/":                                            {Auth: AuthAdmin, Coverage: "unit-only:unknown-API-route 404 catch-all; internal/hubserver server_test.go"},
		"GET /healthz":                                     {Auth: AuthPublic, Coverage: "it:IT-HUB-01"},
		"POST /api/v1/auth/session":                        {Auth: AuthPublic, Coverage: unitSession},
		"DELETE /api/v1/auth/session":                      {Auth: AuthPublic, Coverage: unitSession},
		"GET /api/v1/auth/methods":                         {Auth: AuthPublic, Coverage: "it:IT-HUB-22"},
		"GET /api/v1/auth/oidc/login":                      {Auth: AuthPublic, Coverage: "it:IT-HUB-22"},
		"GET /api/v1/auth/oidc/callback":                   {Auth: AuthPublic, Coverage: "it:IT-HUB-22"},
		"GET /api/v1/sessions":                             {Auth: AuthAdmin, Coverage: "unit-only:OIDC session listing; internal/hubserver oidc_test.go"},
		"POST /api/v1/sessions/revoke":                     {Auth: AuthAdmin, Coverage: "it:IT-HUB-22"},
		"GET /api/v1/hub":                                  {Auth: AuthAdmin, Coverage: "unit-only:hub summary read; internal/hubserver auth_test.go and server_test.go"},
		"GET /api/v1/clients":                              {Auth: AuthAdmin, Coverage: "it:IT-HUB-01,IT-HUB-24"},
		"GET /api/v1/clients/{clientId}/state":             {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
		"DELETE /api/v1/clients/{clientId}":                {Auth: AuthAdmin, Coverage: "unit-only:forget a disconnected client; internal/hubserver server_test.go"},
		"POST /api/v1/supervisors/heartbeat":               {Auth: AuthAdmin, Coverage: unitSupRelay},
		"GET /api/v1/supervisors":                          {Auth: AuthAdmin, Coverage: "it:IT-SUP-04,IT-HUB-20"},
		"DELETE /api/v1/supervisors/{supervisorId}":        {Auth: AuthAdmin, Coverage: unitSupRelay},
		"GET /api/v1/supervisors/{supervisorId}/runtime":   {Auth: AuthAdmin, Coverage: "it:IT-SUP-04"},
		"GET /api/v1/supervisors/{supervisorId}/events":    {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/messages": {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/approvals/{approvalId}":             {Auth: AuthAdmin, Coverage: "it:IT-SUP-04"},
		"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/resolve": {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/answer":  {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/park":    {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/unpark":  {Auth: AuthAdmin, Coverage: unitSupRelay},
		"POST /api/v1/supervisors/{supervisorId}/control":                            {Auth: AuthAdmin, Coverage: unitSupRelay},
		"GET /api/v1/tokens":                                                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"POST /api/v1/tokens":                                                     {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"DELETE /api/v1/tokens/{tokenId}":                                         {Auth: AuthAdmin, Coverage: "unit-only:token revocation; internal/hubserver tokens_test.go"},
		"GET /api/v1/repos":                                                       {Auth: AuthAdmin, Coverage: "unit-only:repo list; internal/hubserver dispatch_api_test.go"},
		"GET /api/v1/repos/{repoId}/drains":                                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-01,IT-HUB-03,IT-HUB-10"},
		"POST /api/v1/repos/{repoId}/drains":                                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-01,IT-HUB-02,IT-HUB-03,IT-HUB-10"},
		"DELETE /api/v1/repos/{repoId}/drains/{beadId}":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-03"},
		"POST /api/v1/repos/{repoId}/drains/{beadId}/allow":                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-03"},
		"GET /api/v1/repos/{repoId}/beads":                                        {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"POST /api/v1/repos/{repoId}/beads":                                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"GET /api/v1/repos/{repoId}/beads/{beadId}":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"PATCH /api/v1/repos/{repoId}/beads/{beadId}":                             {Auth: AuthAdmin, Coverage: unitSupActions},
		"POST /api/v1/repos/{repoId}/beads/{beadId}/close":                        {Auth: AuthAdmin, Coverage: unitSupActions},
		"POST /api/v1/repos/{repoId}/beads/{beadId}/unblock":                      {Auth: AuthAdmin, Coverage: unitSupActions},
		"GET /api/v1/repos/{repoId}/prs":                                          {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"POST /api/v1/repos/{repoId}/prs/{number}/merge":                          {Auth: AuthAdmin, Coverage: "it:IT-HUB-02,IT-HUB-21,IT-HUB-24"},
		"POST /api/v1/repos/{repoId}/prs/{number}/closeout":                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"POST /api/v1/repos/{repoId}/prs/{number}/update-branch":                  {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"POST /api/v1/repos/{repoId}/prs/{number}/ready":                          {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive":             {Auth: AuthAdmin, Coverage: "it:IT-HUB-13"},
		"GET /api/v1/repos/{repoId}/release-train":                                {Auth: AuthAdmin, Coverage: "it:IT-HUB-02,IT-HUB-21"},
		"POST /api/v1/repos/{repoId}/release-train/open":                          {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"POST /api/v1/repos/{repoId}/release-train/holds":                         {Auth: AuthAdmin, Coverage: "it:IT-HUB-02,IT-HUB-12"},
		"GET /api/v1/repos/{repoId}/release-plans":                                {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-plans":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21"},
		"GET /api/v1/repos/{repoId}/release-plans/{planId}":                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-plans/{planId}/promote":              {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze":               {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze":             {Auth: AuthAdmin, Coverage: unitReleasePlanUnfreeze},
		"POST /api/v1/repos/{repoId}/release-plans/{planId}/control":              {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21,IT-HUB-24"},
		"GET /api/v1/repos/{repoId}/release-qualifications":                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-qualifications":                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive":       {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"GET /api/v1/repos/{repoId}/release-promotions":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result":    {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21"},
		"GET /api/v1/repos/{repoId}/release-runs":                                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-21"},
		"GET /api/v1/repos/{repoId}/release-runs/{runId}":                         {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21,IT-HUB-24"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/reviews":                {Auth: AuthAdmin, Coverage: "it:IT-HUB-21"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/soak":                   {Auth: AuthAdmin, Coverage: "it:IT-HUB-21,IT-HUB-24"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/resume":                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-21,IT-HUB-25"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs":      {Auth: AuthAdmin, Coverage: "it:IT-HUB-25"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/cancel":                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-12"},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/unfreeze":               {Auth: AuthAdmin, Coverage: unitReleaseRunUnfreeze},
		"POST /api/v1/repos/{repoId}/release-runs/{runId}/steps/{stepId}/confirm": {Auth: AuthAdmin, Coverage: unitReleaseRuns},
		"POST /api/v1/release-steps/{stepId}/claim":                               {Auth: AuthOIDC, Coverage: "it:IT-HUB-21"},
		"POST /api/v1/release-steps/{stepId}/result":                              {Auth: AuthOIDC, Coverage: "it:IT-HUB-21"},
		"GET /api/v1/repos/{repoId}/release-owner":                                {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"PUT /api/v1/repos/{repoId}/release-owner":                                {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"DELETE /api/v1/repos/{repoId}/release-owner":                             {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"POST /api/v1/repos/{repoId}/deploy":                                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-15,IT-SUP-02"},
		"GET /api/v1/repos/{repoId}/deploy-auth":                                  {Auth: AuthWorker, Coverage: "it:IT-HUB-01"},
		"PUT /api/v1/repos/{repoId}/deploy-auth":                                  {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"DELETE /api/v1/repos/{repoId}/deploy-auth":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-01"},
		"POST /api/v1/repos/{repoId}/devops/ingest":                               {Auth: AuthWebhook, Coverage: "it:IT-HUB-09"},
		"GET /api/v1/repos/{repoId}/devops/summary":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-09,IT-HUB-20"},
		"GET /api/v1/repos/{repoId}/devops/series":                                {Auth: AuthAdmin, Coverage: "it:IT-HUB-09"},
		"GET /api/v1/repos/{repoId}/devops/regressions":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-09,IT-HUB-20"},
		"GET /api/v1/approvals":                                                   {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-20"},
		"POST /api/v1/approvals/{approvalId}/decide":                              {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21"},
		"GET /api/v1/release-prs":                                                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-21"},
		"GET /api/v1/audit":                                                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-12,IT-HUB-20,IT-HUB-21"},
		"POST /api/v1/alerts/webhook/{source}":                                    {Auth: AuthWebhook, Coverage: "it:IT-HUB-09"},
		"POST /api/v1/defects/ingest/{source}":                                    {Auth: AuthWebhook, Coverage: "it:IT-HUB-15"},
		"GET /api/v1/repos/{repoId}/defects":                                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"GET /api/v1/repos/{repoId}/defects/{defectId}":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"POST /api/v1/repos/{repoId}/defects/{defectId}/retro":                    {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"POST /api/v1/repos/{repoId}/defects/resume":                              {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"GET /api/v1/repos/{repoId}/soaks":                                        {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"POST /api/v1/repos/{repoId}/rollback":                                    {Auth: AuthAdmin, Coverage: "it:IT-HUB-15"},
		"POST /api/v1/security/ingest/{source}":                                   {Auth: AuthWebhook, Coverage: "it:IT-HUB-16"},
		"GET /api/v1/repos/{repoId}/security/summary":                             {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"GET /api/v1/repos/{repoId}/security/findings":                            {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"GET /api/v1/repos/{repoId}/security/findings/{findingId}":                {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"GET /api/v1/repos/{repoId}/security/rotations":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"POST /api/v1/repos/{repoId}/security/rotate":                             {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"POST /api/v1/repos/{repoId}/security/audit":                              {Auth: AuthAdmin, Coverage: "it:IT-HUB-16"},
		"GET /api/v1/repos/{repoId}/incidents":                                    {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"GET /api/v1/repos/{repoId}/incidents/{incidentId}":                       {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"GET /api/v1/repos/{repoId}/watcher/checks":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"GET /api/v1/watcher/runners":                                             {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve":              {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress":             {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"POST /api/v1/repos/{repoId}/watcher/run-check":                           {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate":            {Auth: AuthAdmin, Coverage: "it:IT-HUB-26"},
		"GET /api/v1/repos/{repoId}/vault/status":                                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-19"},
		"POST /api/v1/repos/{repoId}/vault/probe":                                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-19"},
		"POST /api/v1/repos/{repoId}/vault/seed":                                  {Auth: AuthAdmin, Coverage: "it:IT-HUB-19"},
		"GET /api/v1/leases":                                                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-02,IT-HUB-10,IT-HUB-20"},
		"POST /api/v1/leases/{leaseId}/abort":                                     {Auth: AuthAdmin, Coverage: "it:IT-HUB-02"},
		"GET /api/v1/events":                                                      {Auth: AuthAdmin, Coverage: "unit-only:dashboard SSE stream; internal/hubserver dispatch_api_test.go and server_test.go"},
		"GET /api/v1/clients/{clientId}/backlog":                                  {Auth: AuthAdmin, Coverage: unitClientRelay},
		"GET /api/v1/clients/{clientId}/benchmarks":                               {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
		"GET /api/v1/clients/{clientId}/benchmarks/runs/{runId}":                  {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
		"GET /api/v1/clients/{clientId}/benchmarks/compare":                       {Auth: AuthAdmin, Coverage: "unit-only:benchmark projection; internal/hubserver bench_test.go"},
		"POST /api/v1/clients/{clientId}/answers":                                 {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
		"POST /api/v1/clients/{clientId}/research":                                {Auth: AuthAdmin, Coverage: unitClientRelay},
		"POST /api/v1/clients/{clientId}/clear-exhausted":                         {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"POST /api/v1/clients/{clientId}/drain-add":                               {Auth: AuthAdmin, Coverage: unitClientRelay},
		"POST /api/v1/clients/{clientId}/kill-pane":                               {Auth: AuthAdmin, Coverage: unitClientRelay},
		"POST /api/v1/clients/{clientId}/reset-branch":                            {Auth: AuthAdmin, Coverage: unitSupActions},
		"GET /api/v1/clients/{clientId}/pane-digests":                             {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
		"GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail":                   {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"GET /api/v1/clients/{clientId}/runs/{runId}/events":                      {Auth: AuthAdmin, Coverage: "it:IT-HUB-20"},
		"GET /api/v1/clients/{clientId}/terminals":                                {Auth: AuthAdmin, Coverage: unitTerminals},
		"POST /api/v1/clients/{clientId}/terminals":                               {Auth: AuthAdmin, Coverage: unitTerminals},
		"POST /api/v1/clients/{clientId}/terminals/kill":                          {Auth: AuthAdmin, Coverage: unitTerminals},
		"POST /api/v1/clients/{clientId}/terminals/remove":                        {Auth: AuthAdmin, Coverage: unitTerminals},
		"GET /api/v1/clients/{clientId}/terminals/attach":                         {Auth: AuthAdmin, Coverage: unitTerminals},
	},
	RPCs: map[string]Entry{
		"Register":          {Auth: AuthWorker, Coverage: "it:IT-HUB-01"},
		"Connect":           {Auth: AuthWorker, Coverage: "it:IT-HUB-02"},
		"SupervisorConnect": {Auth: AuthAdmin, Coverage: "it:IT-SUP-04"},
		"PaneDigest":        {Auth: AuthAdmin, Coverage: "it:IT-HUB-04"},
	},
	Commands: map[string]string{
		"_sandbox-proxy-bridge": "it:IT-TRUST-04",
		"_supervisor-exec":      "unit-only:hidden supervisor launch env wrapper; internal/cli supervisor_launch_exec_cmd_test.go",
		"activate":              "it:IT-THR-02",
		"adherence":             "unit-only:offline adherence report; internal/cli adherence_cmd_test.go",
		"adopt":                 "unit-only:adopts an existing run; internal/cli lifecycle_cmd_part2_test.go",
		"answer":                "it:IT-COND-02",
		"archive":               "unit-only:run archival verb; internal/cli lifecycle_archive_summary_test.go (the tick-time archive is IT-COND-01)",
		"ask":                   "it:IT-COND-02,IT-HUB-04",
		"attach":                "unit-only:interactive pane attach; internal/cli conduct_session_test.go",
		"baseline":              "unit-only:offline baseline compare; internal/cli baseline_cmd_test.go",
		"bench":                 coverOffline,
		"blocked":               "unit-only:agent report verb; internal/cli report_cmd_test.go",
		"brief":                 "unit-only:renders a run brief; internal/cli main_part3_test.go",
		"compact":               "unit-only:session compaction; internal/cli compact_cmd_test.go",
		"config":                "it:IT-TRUST-01",
		"context":               coverOffline,
		"devops":                "it:IT-SUP-08",
		"defect":                "it:IT-SUP-09",
		"doctor":                "unit-only:offline local environment doctor; internal/cli doctor_cmd_test.go",
		"disk":                  "it:IT-THR-03",
		"done":                  "it:IT-COND-01",
		"down":                  "it:IT-ISO-03",
		"drain":                 "it:IT-COND-07,IT-HUB-03,IT-ISO-03",
		"exhausted":             "unit-only:agent report verb; internal/cli report_cmd_test.go",
		"fallback":              "it:IT-THR-02",
		"focus":                 "unit-only:transitional drain alias; internal/cli focus_guards_test.go",
		"import":                "unit-only:harness import; internal/cli import_cmd_test.go",
		"init":                  "it:IT-TRUST-01",
		"loop":                  "it:IT-HUB-02,IT-HUB-06",
		"molecule":              "unit-only:admission molecule verb; internal/cli admission_cmd_test.go",
		"pause":                 "unit-only:pause toggle; internal/cli pause_cmd_test.go",
		"persona":               coverOffline,
		"pr":                    "it:IT-COND-01",
		"questions":             "it:IT-COND-02",
		"refresh-hold":          "it:IT-COND-04",
		// `release owner` is covered by IT-SUP-01, release pipeline sub-verbs by IT-SUP-08, `release run status` by IT-HUB-21, `release run rerun-failed-jobs` and supervisor `resume` by IT-HUB-25; `release --run` is unit-only (lifecycle_release_record_test.go).
		"release":    "it:IT-SUP-01,IT-SUP-08,IT-HUB-21,IT-HUB-25",
		"repo":       "it:IT-ISO-03",
		"report":     "it:IT-COND-01",
		"rollback":   "it:IT-SUP-09",
		"security":   "it:IT-SUP-10",
		"serve":      "it:IT-ISO-04",
		"service":    "unit-only:OS service unit install; internal/cli service_cmd_test.go",
		"skill":      coverOffline,
		"spec":       "it:IT-COND-09",
		"standards":  coverOffline,
		"status":     "it:IT-THR-02",
		"supervisor": "it:IT-SUP-01",
		"tick":       "it:IT-COND-01",
		"tiers":      "it:IT-THR-02",
		"tracker":    "it:IT-COND-11",
		"up":         "it:IT-ISO-03",
		"update":     "unit-only:payload update; internal/cli update_cmd_test.go",
		"verify":     "unit-only:installation verification; internal/cli verify_cmd_test.go",
		"watcher":    "it:IT-SUP-15",
		"worker":     "it:IT-COND-01,IT-TRUST-04",
		"vault":      "it:IT-HUB-19",
		"worktrees":  "unit-only:worktree maintenance; internal/cli worktrees_cmd_test.go",
	},
	ConfigTables: map[string]string{
		"antigravity":           TrustMixed,
		"compact":               TrustLocalOnly,
		"disk":                  TrustLocalOnly,
		"fleet":                 TrustLocalOnly,
		"fleets":                TrustLocalOnly,
		"forge":                 TrustMixed,
		"git":                   TrustMixed,
		"guardrails":            TrustLocalOnly,
		"multiplexer":           TrustLocalOnly,
		"notifications":         TrustLocalOnly,
		"release_pipeline":      TrustLocalOnly,
		"poll_interval_seconds": TrustCommittable,
		"prompts":               TrustMixed,
		"reap":                  TrustMixed,
		"refresh":               TrustMixed,
		"reload":                TrustMixed,
		"repo_root":             TrustLocalOnly,
		"selection":             TrustMixed,
		"server":                TrustLocalOnly,
		"spawn_budget":          TrustMixed,
		"stall":                 TrustMixed,
		"state_dir":             TrustLocalOnly,
		"supervisor":            TrustLocalOnly,
		"telemetry":             TrustMixed,
		"top_tier":              TrustMixed,
		"tracker":               TrustMixed,
		"update":                TrustLocalOnly,
		"usage":                 TrustMixed,
		"worker":                TrustMixed,
		"worktree":              TrustMixed,
		"zellij":                TrustMixed,
	},
}

// Shared unit-only reasons.
const (
	unitStaticUI    = "unit-only:static dashboard bundle served by the SPA fallback; internal/hubserver server_test.go"
	unitSession     = "unit-only:dashboard cookie session exchange; internal/hubserver auth_test.go"
	unitSupRelay    = "unit-only:supervisor relay verb beyond the IT-SUP-04 round trip; internal/hubserver supervisor_relay_test.go"
	unitClientRelay = "unit-only:dashboard-to-conductor relay verb; internal/hubserver server_test.go"
	unitSupActions  = "unit-only:server-backed supervisor action API and audit/RBAC; internal/hubserver supervisor_actions_test.go"
	// IT-HUB-21 walks a release run to released; it never cancels a run, and
	// its operator step has a workflow, so nobody confirms it.
	unitReleaseRuns = "unit-only:the confirm of an operator step without a workflow, which no release run journey needs; internal/hubserver release_runs_test.go"
	unitTerminals   = "unit-only:dashboard terminal relay; internal/hubserver server_test.go"
	// unitReleaseRunUnfreeze: undoing the freeze of a cancelled run is a
	// person's recovery that no release run journey reaches (IT-HUB-21 ends
	// released, which thaws by itself).
	unitReleaseRunUnfreeze = "unit-only:the admin unfreeze of a cancelled run, which no release run journey needs; internal/hubserver release_runs_test.go and internal/hubsupervisor release_control_freeze_test.go"
	// unitReleasePlanUnfreeze: an admin's way out of a plan's freeze is a
	// person's recovery that no release run journey reaches.
	unitReleasePlanUnfreeze = "unit-only:the admin unfreeze of a frozen release plan, which no release run journey needs; internal/hubserver release_runs_test.go and internal/hubsupervisor release_control_unfreeze_test.go"
)

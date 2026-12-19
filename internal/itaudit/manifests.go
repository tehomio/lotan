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
	AuthPublic = "public"
	AuthWorker = "worker"
	AuthAdmin  = "admin"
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
// (commands a mise offline audit runs), "unit-only:<reason>", or the
// transitional "pending:<task>" waiver the Wave-2 seams replace.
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
// every coverage. It returns the findings and the number of pending waivers;
// an error means a surface could not be read at all.
func checkManifest(fsys fs.FS, m Manifest, scenarios []scenario) ([]Finding, int, error) {
	ids := map[string]bool{}
	for _, s := range scenarios {
		ids[s.ID] = true
	}
	var out []Finding
	pending := 0
	coverage := func(file, kind, key, cov, idPrefix string, offlineOK bool) {
		isPending, problem := validCoverage(cov, ids, idPrefix, offlineOK)
		if isPending {
			pending++
		}
		if problem != "" {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("%s %q: %s", kind, key, problem)})
		}
	}
	auth := func(file, kind, key, tier string) {
		if tier != AuthPublic && tier != AuthWorker && tier != AuthAdmin {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleManifest, File: file,
				Message: fmt.Sprintf("%s %q: auth tier %q must be public, worker or admin", kind, key, tier)})
		}
	}

	plugins, err := readPlugins(fsys)
	if err != nil {
		return nil, 0, err
	}
	out = append(out, compareSets(configDir, "supervisor plugin", plugins, slices.Collect(maps.Keys(m.Plugins)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Plugins)) {
		coverage(configDir, "supervisor plugin", k, m.Plugins[k], "IT-SUP-", false)
	}

	routes, err := readRoutes(fsys)
	if err != nil {
		return nil, 0, err
	}
	out = append(out, compareSets(routesFile, "hub route", routes, slices.Collect(maps.Keys(m.Routes)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Routes)) {
		auth(routesFile, "hub route", k, m.Routes[k].Auth)
		coverage(routesFile, "hub route", k, m.Routes[k].Coverage, "IT-", false)
	}

	rpcs, err := readRPCs(fsys)
	if err != nil {
		return nil, 0, err
	}
	out = append(out, compareSets(protoFile, "hub RPC", rpcs, slices.Collect(maps.Keys(m.RPCs)))...)
	for _, k := range slices.Sorted(maps.Keys(m.RPCs)) {
		auth(protoFile, "hub RPC", k, m.RPCs[k].Auth)
		coverage(protoFile, "hub RPC", k, m.RPCs[k].Coverage, "IT-", false)
	}

	commands, err := readCommands(fsys)
	if err != nil {
		return nil, 0, err
	}
	out = append(out, compareSets(dispatchFile, "CLI command", commands, slices.Collect(maps.Keys(m.Commands)))...)
	for _, k := range slices.Sorted(maps.Keys(m.Commands)) {
		coverage(dispatchFile, "CLI command", k, m.Commands[k], "IT-", true)
	}

	classes, stale, err := readTrustClasses(fsys)
	if err != nil {
		return nil, 0, err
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
	return out, pending, nil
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

// validCoverage checks one coverage string. it: IDs must be registered
// scenarios starting with idPrefix.
func validCoverage(cov string, ids map[string]bool, idPrefix string, offlineOK bool) (pending bool, problem string) {
	switch {
	case strings.HasPrefix(cov, coverIT):
		list := strings.Split(strings.TrimPrefix(cov, coverIT), ",")
		for _, id := range list {
			id = strings.TrimSpace(id)
			switch {
			case !strings.HasPrefix(id, idPrefix) || !idPattern.MatchString(id):
				return false, fmt.Sprintf("coverage %q must name %s* scenario IDs", cov, idPrefix)
			case !ids[id]:
				return false, fmt.Sprintf("coverage names %s, which no itest.Register call registers", id)
			}
		}
		return false, ""
	case cov == coverOffline && offlineOK:
		return false, ""
	case strings.HasPrefix(cov, coverUnit) && strings.TrimSpace(strings.TrimPrefix(cov, coverUnit)) != "":
		return false, ""
	case strings.HasPrefix(cov, coverPending) && strings.TrimSpace(strings.TrimPrefix(cov, coverPending)) != "":
		return true, ""
	}
	forms := "it:<IT-ID>, unit-only:<reason> or pending:<task>"
	if offlineOK {
		forms = "it:<IT-ID>, offline-audited, unit-only:<reason> or pending:<task>"
	}
	return false, fmt.Sprintf("coverage %q must be %s", cov, forms)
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

// repoManifest is this repository's structural coverage. The "pending:"
// waivers name the Wave-2 task (and planned scenario) that replaces each
// with an it: coverage, or T3.1, which seals the manifest by binding or
// classifying every remaining entry as unit-only.
var repoManifest = Manifest{
	Plugins: map[string]string{
		"alerts":       "pending:T2.3 IT-SUP-05",
		"closeout":     "pending:T2.3 IT-SUP-07",
		"deploy":       "pending:T2.3 IT-SUP-02",
		"host_hygiene": "pending:T2.3 IT-SUP-01",
		"renovate":     "pending:T2.3 IT-SUP-07",
		"self_release": "pending:T2.3 IT-SUP-06",
		"unblock":      "pending:T2.3 IT-SUP-01",
		"vault":        "pending:T2.3 IT-SUP-05",
	},
	Routes: map[string]Entry{
		"/":                                                {Auth: AuthPublic, Coverage: "pending:T3.1"},
		"/api/":                                            {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /healthz":                                     {Auth: AuthPublic, Coverage: "pending:T2.2 IT-HUB-06"},
		"POST /api/v1/auth/session":                        {Auth: AuthPublic, Coverage: "pending:T3.1"},
		"DELETE /api/v1/auth/session":                      {Auth: AuthPublic, Coverage: "pending:T3.1"},
		"GET /api/v1/hub":                                  {Auth: AuthAdmin, Coverage: "pending:T2.2"},
		"GET /api/v1/clients":                              {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-01"},
		"GET /api/v1/clients/{clientId}/state":             {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-04"},
		"DELETE /api/v1/clients/{clientId}":                {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/supervisors/heartbeat":               {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"GET /api/v1/supervisors":                          {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"DELETE /api/v1/supervisors/{supervisorId}":        {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"GET /api/v1/supervisors/{supervisorId}/runtime":   {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"GET /api/v1/supervisors/{supervisorId}/events":    {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"POST /api/v1/supervisors/{supervisorId}/messages": {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"POST /api/v1/supervisors/{supervisorId}/approvals/{approvalId}":             {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/resolve": {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"POST /api/v1/supervisors/{supervisorId}/control":                            {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"GET /api/v1/tokens":                                     {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-01"},
		"POST /api/v1/tokens":                                    {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-01"},
		"DELETE /api/v1/tokens/{tokenId}":                        {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-01"},
		"GET /api/v1/repos":                                      {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-03"},
		"GET /api/v1/repos/{repoId}/drains":                      {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-03"},
		"POST /api/v1/repos/{repoId}/drains":                     {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-03"},
		"DELETE /api/v1/repos/{repoId}/drains/{beadId}":          {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-03"},
		"POST /api/v1/repos/{repoId}/drains/{beadId}/allow":      {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-03"},
		"GET /api/v1/leases":                                     {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-02"},
		"POST /api/v1/leases/{leaseId}/abort":                    {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-02"},
		"GET /api/v1/events":                                     {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/backlog":                 {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/benchmarks":              {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/benchmarks/runs/{runId}": {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/benchmarks/compare":      {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/answers":                {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-04"},
		"POST /api/v1/clients/{clientId}/research":               {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/clear-exhausted":        {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/drain-add":              {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/kill-pane":              {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/pane-digests":            {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-05"},
		"GET /api/v1/clients/{clientId}/terminals":               {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/terminals":              {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/terminals/kill":         {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"POST /api/v1/clients/{clientId}/terminals/remove":       {Auth: AuthAdmin, Coverage: "pending:T3.1"},
		"GET /api/v1/clients/{clientId}/terminals/attach":        {Auth: AuthAdmin, Coverage: "pending:T3.1"},
	},
	RPCs: map[string]Entry{
		"Register":          {Auth: AuthWorker, Coverage: "pending:T2.2 IT-HUB-01"},
		"Connect":           {Auth: AuthWorker, Coverage: "pending:T2.2 IT-HUB-02"},
		"SupervisorConnect": {Auth: AuthAdmin, Coverage: "pending:T2.3 IT-SUP-04"},
		"PaneDigest":        {Auth: AuthAdmin, Coverage: "pending:T2.2 IT-HUB-05"},
	},
	Commands: map[string]string{
		"_sandbox-proxy-bridge": "pending:T2.5 IT-TRUST-04",
		"activate":              "pending:T3.1",
		"adherence":             "pending:T3.1",
		"adopt":                 "pending:T3.1",
		"answer":                "pending:T2.1 IT-COND-02",
		"archive":               "pending:T3.1",
		"ask":                   "pending:T2.1 IT-COND-02",
		"attach":                "pending:T3.1",
		"baseline":              "pending:T3.1",
		"bench":                 coverOffline,
		"blocked":               "pending:T2.1 IT-COND-01",
		"brief":                 "pending:T3.1",
		"compact":               "pending:T3.1",
		"config":                "pending:T2.5 IT-TRUST-01",
		"context":               coverOffline,
		"done":                  "pending:T2.1 IT-COND-01",
		"down":                  "pending:T2.4 IT-ISO-03",
		"drain":                 "pending:T2.2 IT-HUB-03",
		"exhausted":             "pending:T3.1",
		"fallback":              "pending:T2.6 IT-THR-02",
		"focus":                 "pending:T3.1",
		"import":                "pending:T3.1",
		"init":                  "pending:T2.5 IT-TRUST-02",
		"loop":                  "pending:T2.2 IT-HUB-02",
		"molecule":              "pending:T3.1",
		"pause":                 "pending:T3.1",
		"persona":               coverOffline,
		"pr":                    "pending:T2.1 IT-COND-01",
		"questions":             "pending:T2.1 IT-COND-02",
		"refresh-hold":          "pending:T2.1 IT-COND-04",
		"release":               "pending:T2.1 IT-COND-01",
		"repo":                  "pending:T2.4 IT-ISO-03",
		"report":                "pending:T2.1 IT-COND-01",
		"serve":                 "pending:T3.1",
		"service":               "pending:T3.1",
		"skill":                 coverOffline,
		"standards":             coverOffline,
		"status":                "pending:T2.6 IT-THR-02",
		"supervisor":            "pending:T2.3 IT-SUP-01",
		"tick":                  "pending:T2.1 IT-COND-01",
		"tracker":               "pending:T2.1 IT-COND-06",
		"up":                    "pending:T2.4 IT-ISO-03",
		"update":                "pending:T3.1",
		"verify":                "pending:T3.1",
		"worker":                "pending:T2.1 IT-COND-01",
		"worktrees":             "pending:T3.1",
	},
	ConfigTables: map[string]string{
		"antigravity":           TrustMixed,
		"compact":               TrustLocalOnly,
		"fleet":                 TrustLocalOnly,
		"fleets":                TrustLocalOnly,
		"forge":                 TrustMixed,
		"git":                   TrustMixed,
		"guardrails":            TrustLocalOnly,
		"multiplexer":           TrustLocalOnly,
		"notifications":         TrustLocalOnly,
		"poll_interval_seconds": TrustCommittable,
		"prompts":               TrustMixed,
		"reap":                  TrustMixed,
		"refresh":               TrustMixed,
		"reload":                TrustMixed,
		"repo":                  TrustLocalOnly,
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

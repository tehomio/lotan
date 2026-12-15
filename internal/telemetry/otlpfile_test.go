package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/fspath"
)

type otlpVectorFile struct {
	Content       string `json:"content"`
	ContentRepeat int    `json:"content_repeat"`
	Mode          string `json:"mode"`
	Kind          string `json:"kind"`
}

type otlpVectorCase struct {
	Name   string            `json:"name"`
	Env    map[string]string `json:"env"`
	File   *otlpVectorFile   `json:"file"`
	Expect struct {
		Refusal   *string `json:"refusal"`
		Effective map[string]struct {
			Value  string `json:"value"`
			Source string `json:"source"`
		} `json:"effective"`
		TracesURL *string           `json:"traces_url"`
		Headers   map[string]string `json:"headers"`
	} `json:"expect"`
}

type otlpEndpointCase struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	Allowed  bool   `json:"allowed"`
}

type otlpVectors struct {
	Paths []struct {
		Name string            `json:"name"`
		Env  map[string]string `json:"env"`
		Path string            `json:"path"`
	} `json:"paths"`
	Cases     []otlpVectorCase `json:"cases"`
	KindCases []otlpVectorCase `json:"kind_cases"`

	EndpointCases []otlpEndpointCase `json:"endpoint_cases"`
}

// validateOTLPVectors checks the count and kind-placement shape of the vector file.
func validateOTLPVectors(v otlpVectors) error {
	if len(v.Cases) < 25 || len(v.Paths) < 4 || len(v.KindCases) < 6 || len(v.EndpointCases) < 30 {
		return fmt.Errorf("vectors: %d cases, %d paths, %d kind_cases, %d endpoint_cases; want >= 25, >= 4, >= 6, >= 30",
			len(v.Cases), len(v.Paths), len(v.KindCases), len(v.EndpointCases))
	}
	for _, c := range v.EndpointCases {
		if strings.ContainsAny(c.Endpoint, "\n\r") {
			return fmt.Errorf("endpoint_cases entry %q has a line break in its endpoint", c.Name)
		}
	}
	for _, c := range v.Cases {
		if c.File != nil && c.File.Kind != "" {
			return fmt.Errorf("cases entry %q carries kind %q; kind belongs in kind_cases", c.Name, c.File.Kind)
		}
	}
	for _, c := range v.KindCases {
		if c.File == nil || c.File.Kind == "" {
			return fmt.Errorf("kind_cases entry %q needs a file with a kind", c.Name)
		}
	}
	return nil
}

func TestValidateOTLPVectorsRejectsMisplacedKind(t *testing.T) {
	valid := func() otlpVectors {
		var v otlpVectors
		v.Paths = make([]struct {
			Name string            `json:"name"`
			Env  map[string]string `json:"env"`
			Path string            `json:"path"`
		}, 4)
		v.Cases = make([]otlpVectorCase, 25)
		v.EndpointCases = make([]otlpEndpointCase, 30)
		for i := range 6 {
			v.KindCases = append(v.KindCases, otlpVectorCase{Name: "k" + strconv.Itoa(i), File: &otlpVectorFile{Kind: "symlink"}})
		}
		return v
	}
	if err := validateOTLPVectors(valid()); err != nil {
		t.Fatalf("valid shape rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*otlpVectors)
		want   string
	}{
		{"cases entry with kind", func(v *otlpVectors) {
			v.Cases[3] = otlpVectorCase{Name: "bad", File: &otlpVectorFile{Kind: "fifo"}}
		}, `cases entry "bad" carries kind "fifo"`},
		{"kind_cases entry without kind", func(v *otlpVectors) {
			v.KindCases[2].File = &otlpVectorFile{Content: "x"}
		}, `kind_cases entry "k2" needs a file with a kind`},
		{"endpoint_cases entry with a newline", func(v *otlpVectors) {
			v.EndpointCases[4] = otlpEndpointCase{Name: "nl", Endpoint: "https://gw\nX=1"}
		}, `endpoint_cases entry "nl" has a line break`},
		{"kind_cases entry without file", func(v *otlpVectors) {
			v.KindCases[0].File = nil
		}, `kind_cases entry "k0" needs a file with a kind`},
		{"cases below minimum", func(v *otlpVectors) { v.Cases = v.Cases[:24] },
			"vectors: 24 cases, 4 paths, 6 kind_cases, 30 endpoint_cases; want >= 25, >= 4, >= 6, >= 30"},
		{"paths below minimum", func(v *otlpVectors) { v.Paths = v.Paths[:3] },
			"vectors: 25 cases, 3 paths, 6 kind_cases, 30 endpoint_cases; want >= 25, >= 4, >= 6, >= 30"},
		{"kind_cases below minimum", func(v *otlpVectors) { v.KindCases = v.KindCases[:5] },
			"vectors: 25 cases, 4 paths, 5 kind_cases, 30 endpoint_cases; want >= 25, >= 4, >= 6, >= 30"},
		{"endpoint_cases below minimum", func(v *otlpVectors) { v.EndpointCases = v.EndpointCases[:29] },
			"vectors: 25 cases, 4 paths, 6 kind_cases, 29 endpoint_cases; want >= 25, >= 4, >= 6, >= 30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := valid()
			tc.mutate(&v)
			if err := validateOTLPVectors(v); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestOTLPConfigVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/otlp-config-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v otlpVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if err := validateOTLPVectors(v); err != nil {
		t.Fatal(err)
	}
	for _, p := range v.Paths {
		t.Run("path/"+p.Name, func(t *testing.T) {
			if got := OTLPFilePath(func(k string) string { return p.Env[k] }); got != p.Path {
				t.Errorf("OTLPFilePath = %q, want %q", got, p.Path)
			}
		})
	}
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) { runOTLPVectorCase(t, c) })
	}
	for _, c := range v.KindCases {
		t.Run("kind/"+c.Name, func(t *testing.T) { runOTLPVectorCase(t, c) })
	}
	for _, c := range v.EndpointCases {
		t.Run("endpoint/"+c.Name, func(t *testing.T) { runOTLPEndpointCase(t, c) })
	}
}

func runOTLPEndpointCase(t *testing.T, c otlpEndpointCase) {
	t.Helper()
	dir := t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return dir
		}
		return ""
	}
	p := OTLPFilePath(getenv)
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=" + c.Endpoint + "\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n"
	writeVectorFile(t, p, &otlpVectorFile{Content: content, Mode: "0600"})
	want := RuleCleartextEndpoint
	if c.Allowed {
		want = ""
	}
	got := ""
	if pr := ReadOTLPFile(p).Problem; pr != nil {
		got = pr.Rule
	}
	if got != want {
		t.Errorf("refusal = %q, want %q", got, want)
	}
	if protected := otlpEndpointProtected(c.Endpoint); protected != c.Allowed {
		t.Errorf("otlpEndpointProtected = %v, want %v", protected, c.Allowed)
	}
}

func runOTLPVectorCase(t *testing.T, c otlpVectorCase) {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"XDG_CONFIG_HOME", "HOME"} {
		if _, ok := c.Env[k]; ok {
			t.Fatalf("case %q env has %s; the runner owns it", c.Name, k)
		}
	}
	getenv := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return dir
		}
		return c.Env[k]
	}
	p := OTLPFilePath(getenv)
	if !strings.HasPrefix(p, dir+string(filepath.Separator)) {
		t.Fatalf("case %q file path %q is outside the temp dir %q", c.Name, p, dir)
	}
	if c.File != nil {
		writeVectorFile(t, p, c.File)
	}
	s := ResolveOTLP(getenv, ReadOTLPFile(p))
	checkRefusal(t, s, c.Expect.Refusal)
	got := effectiveOf(s)
	want := map[string]OTLPValue{}
	for k, e := range c.Expect.Effective {
		want[k] = OTLPValue{Value: e.Value, Source: OTLPSource(e.Source)}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("effective = %v, want %v", got, want)
	}
	checkTracesURL(t, s, c.Expect.TracesURL)
	checkHeaders(t, s, c.Expect.Headers)
}

func writeVectorFile(t *testing.T, path string, f *otlpVectorFile) {
	t.Helper()
	dir, base := filepath.Dir(path), filepath.Base(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := f.Content
	if f.ContentRepeat > 1 {
		content = strings.Repeat(content, f.ContentRepeat)
	}
	mode, err := strconv.ParseUint(f.Mode, 8, 32)
	if err != nil {
		t.Fatal(err)
	}
	// Link targets sit one directory deeper than the link, so a lexical
	// resolution of the link differs from the kernel's.
	target := filepath.Join("target", base)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	switch f.Kind {
	case "":
		must(os.WriteFile(path, []byte(content), 0o600))
		must(os.Chmod(path, os.FileMode(mode)))
	case "symlink":
		must(os.MkdirAll(filepath.Join(dir, "target"), 0o700))
		must(os.WriteFile(filepath.Join(dir, target), []byte(content), 0o600))
		must(os.Chmod(filepath.Join(dir, target), os.FileMode(mode)))
		must(os.Symlink(target, path))
	case "symlink-dangling":
		must(os.Symlink(target, path))
	case "dir":
		must(os.Mkdir(path, 0o700))
		must(os.Chmod(path, os.FileMode(mode)))
	case "symlink-dir":
		must(os.MkdirAll(filepath.Join(dir, target), 0o700))
		must(os.Chmod(filepath.Join(dir, target), os.FileMode(mode)))
		must(os.Symlink(target, path))
	default:
		t.Fatalf("unknown vector file kind %q", f.Kind)
	}
}

func effectiveOf(s OTLPSettings) map[string]OTLPValue {
	got := map[string]OTLPValue{}
	for k, ov := range map[string]OTLPValue{
		otlpEndpointKey: s.Endpoint, otlpProtocolKey: s.Protocol, otlpHeadersKey: s.Headers,
	} {
		if ov.Source != SourceNone {
			got[k] = ov
		}
	}
	return got
}

func checkRefusal(t *testing.T, s OTLPSettings, want *string) {
	t.Helper()
	var refusal *string
	if s.Problem != nil {
		refusal = &s.Problem.Rule
	}
	if !reflect.DeepEqual(refusal, want) {
		t.Errorf("refusal = %v, want %v", deref(refusal), deref(want))
	}
}

func checkTracesURL(t *testing.T, s OTLPSettings, want *string) {
	t.Helper()
	var traces *string
	if s.Endpoint.Value != "" {
		if u, ok := otlpSignalURL(s.Endpoint.Value, "traces"); ok {
			traces = &u
		}
	}
	if !reflect.DeepEqual(traces, want) {
		t.Errorf("traces_url = %v, want %v", deref(traces), deref(want))
	}
}

func checkHeaders(t *testing.T, s OTLPSettings, want map[string]string) {
	t.Helper()
	var headers map[string]string
	if s.Headers.Value != "" {
		var err error
		if headers, err = ParseHeaders(s.Headers.Value); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(headers, want) {
		t.Errorf("headers = %v, want %v", headers, want)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestOTLPFilePathHomeFallback(t *testing.T) {
	want := ""
	if h, ok := fspath.ExpandUser("~"); ok && filepath.IsAbs(h) {
		if r, err := fspath.ResolvePrefix(h); err == nil {
			want = filepath.Join(r, ".config", xdgAppDirFor(filepath.Join(r, ".config"), "otlp.env"), "otlp.env")
		}
	}
	if got := OTLPFilePath(func(string) string { return "" }); got != want {
		t.Errorf("OTLPFilePath = %q, want %q", got, want)
	}
}

func TestOTLPFilePathResolvesHomeSymlink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realHome := filepath.Join(base, "var", "home", "u")
	if err := os.MkdirAll(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "home")
	if err := os.Symlink(filepath.Join(base, "var", "home"), link); err != nil {
		t.Fatal(err)
	}
	lexical := filepath.Join(link, "u")
	got := OTLPFilePath(func(k string) string {
		if k == "HOME" {
			return lexical
		}
		return ""
	})
	want := filepath.Join(realHome, ".config", "lotan", "otlp.env")
	if got != want {
		t.Fatalf("OTLPFilePath = %q, want %q", got, want)
	}
	if err := WriteOTLPFile(got, []byte("OTEL_EXPORTER_OTLP_ENDPOINT=http://h:4318\n")); err != nil {
		t.Fatalf("WriteOTLPFile(%q): %v", got, err)
	}
	if f := ReadOTLPFile(got); f.Problem != nil || f.Values == nil {
		t.Errorf("ReadOTLPFile = %+v, want accepted", f)
	}
}

func TestOTLPFilePathEdgeBases(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	if got := OTLPFilePath(func(k string) string {
		if k == "HOME" {
			return dangling
		}
		return ""
	}); got != "" {
		t.Errorf("HOME through a dangling symlink: OTLPFilePath = %q, want \"\"", got)
	}
	// An absolute XDG_CONFIG_HOME is joined verbatim, even through a symlink.
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(base, "xdg")
	if err := os.Symlink(filepath.Join(base, "real"), xdg); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(xdg, "lotan", "otlp.env")
	if got := OTLPFilePath(func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}); got != want {
		t.Errorf("XDG through a symlink: OTLPFilePath = %q, want %q", got, want)
	}
}

func writeOTLPTest(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestReadOTLPFileRefusals(t *testing.T) {
	const secret = "s3cr3t-token"
	line := "OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20" + secret + "\n"
	padded := func(n int) string {
		// a valid line plus a "#" comment line, total n bytes
		pad := n - len(line) - len("#\n")
		return line + "#" + strings.Repeat("x", pad) + "\n"
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string) string
		rule    string
	}{
		{"mode", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, line, 0o640)
			return p
		}, RuleMode},
		{"symlink", func(t *testing.T, dir string) string {
			writeOTLPTest(t, filepath.Join(dir, "real"), line, 0o600)
			p := filepath.Join(dir, "f")
			if err := os.Symlink("real", p); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleSymlink},
		{"directory", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleNotRegular},
		{"dangling", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			if err := os.Symlink("nowhere", p); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleNotRegular},
		{"size", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, padded(maxOTLPFileSize+1), 0o600)
			return p
		}, RuleSize},
		{"symlink-to-directory", func(t *testing.T, dir string) string {
			if err := os.Mkdir(filepath.Join(dir, "d"), 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "f")
			if err := os.Symlink("d", p); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleNotRegular},
		{"symlink-to-fifo", func(t *testing.T, dir string) string {
			if err := syscall.Mkfifo(filepath.Join(dir, "q"), 0o600); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "f")
			if err := os.Symlink("q", p); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleNotRegular},
		{"symlink-beats-mode", func(t *testing.T, dir string) string {
			writeOTLPTest(t, filepath.Join(dir, "real"), line, 0o640)
			p := filepath.Join(dir, "f")
			if err := os.Symlink("real", p); err != nil {
				t.Fatal(err)
			}
			return p
		}, RuleSymlink},
		{"mode-beats-size", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, padded(maxOTLPFileSize+1), 0o640)
			return p
		}, RuleMode},
		{"size-beats-grammar", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, strings.Repeat("garbage\n", maxOTLPFileSize/8+1), 0o600)
			return p
		}, RuleSize},
		{"duplicate", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, line+line, 0o600)
			return p
		}, RuleDuplicateKey},
		{"unknown-key", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, "OTEL_X_"+secret+"=1\n", 0o600)
			return p
		}, RuleGrammar},
		{"invalid-utf8", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "f")
			writeOTLPTest(t, p, "OTEL_EXPORTER_OTLP_ENDPOINT=http://"+secret+"\xff\n", 0o600)
			return p
		}, RuleGrammar},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.prepare(t, t.TempDir())
			f := ReadOTLPFile(path)
			if f.Problem == nil || f.Problem.Rule != tt.rule {
				t.Fatalf("Problem = %+v, want rule %s", f.Problem, tt.rule)
			}
			if f.Values != nil {
				t.Errorf("Values = %v, want nil", f.Values)
			}
			msg := f.Problem.Error()
			if strings.Contains(msg, secret) {
				t.Errorf("error leaks a file value: %q", msg)
			}
			if want := "telemetry config file ignored: " + path + ": " + tt.rule; msg != want {
				t.Errorf("Error() = %q, want %q", msg, want)
			}
		})
	}

	t.Run("exactly-16384-accepted", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		writeOTLPTest(t, p, padded(maxOTLPFileSize), 0o600)
		f := ReadOTLPFile(p)
		if f.Problem != nil || f.Values == nil {
			t.Fatalf("got %+v, want accepted", f)
		}
		want := "Authorization=Bearer%20" + secret
		if got := f.Values[otlpHeadersKey]; got != want || len(f.Values) != 1 {
			t.Errorf("Values = %v, want only headers %q", f.Values, want)
		}
	})
}

func TestReadOTLPFileAbsent(t *testing.T) {
	for _, p := range []string{filepath.Join(t.TempDir(), "missing"), ""} {
		if f := ReadOTLPFile(p); f.Problem != nil || f.Values != nil {
			t.Errorf("ReadOTLPFile(%q) = %+v, want absent", p, f)
		}
	}
}

func TestReadOTLPFileOwnerRule(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("owner rule needs root to chown")
	}
	p := filepath.Join(t.TempDir(), "f")
	writeOTLPTest(t, p, "OTEL_EXPORTER_OTLP_ENDPOINT=http://h:4318\n", 0o600)
	if err := os.Chown(p, 65534, 65534); err != nil {
		t.Skipf("chown unavailable: %v", err)
	}
	if f := ReadOTLPFile(p); f.Problem == nil || f.Problem.Rule != RuleOwner {
		t.Errorf("Problem = %+v, want owner", f.Problem)
	}
}

func TestReadOTLPFileOwnerBeatsMode(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("owner rule needs root to chown")
	}
	p := filepath.Join(t.TempDir(), "f")
	writeOTLPTest(t, p, "OTEL_EXPORTER_OTLP_ENDPOINT=http://h:4318\n", 0o640)
	if err := os.Chown(p, 65534, 65534); err != nil {
		t.Skipf("chown unavailable: %v", err)
	}
	if f := ReadOTLPFile(p); f.Problem == nil || f.Problem.Rule != RuleOwner {
		t.Errorf("Problem = %+v, want owner", f.Problem)
	}
	// symlink > owner: a link to that foreign-owned file is refused as a symlink.
	link := filepath.Join(filepath.Dir(p), "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if f := ReadOTLPFile(link); f.Problem == nil || f.Problem.Rule != RuleSymlink {
		t.Errorf("link Problem = %+v, want symlink", f.Problem)
	}
}

func TestParseHeaders(t *testing.T) {
	ok := map[string]map[string]string{
		"Authorization=Bearer%20abc": {"Authorization": "Bearer abc"},
		"":                           {},
		" a = 1 ,b=2":                {"a": "1", "b": "2"},
		"a%3Db=c":                    {"a=b": "c"},
	}
	for in, want := range ok {
		got, err := ParseHeaders(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParseHeaders(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"a", "a=%zz", "%zz=a", "=v", "a=1,"} {
		if _, err := ParseHeaders(in); err == nil {
			t.Errorf("ParseHeaders(%q) succeeded, want error", in)
		}
	}
	if _, err := ParseHeaders("k=s3cr3t-token%zz"); err == nil || strings.Contains(err.Error(), "s3cr3t-token") {
		t.Errorf("secret-bearing input: err = %v, want error without the input", err)
	}
}

func TestWriteOTLPFile(t *testing.T) {
	content := []byte("OTEL_EXPORTER_OTLP_ENDPOINT=http://h:4318\n")
	perm := func(t *testing.T, p string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode()
	}

	t.Run("creates", func(t *testing.T) {
		root := t.TempDir()
		p := filepath.Join(root, "cfg", "shachar", "otlp.env")
		if err := WriteOTLPFile(p, content); err != nil {
			t.Fatal(err)
		}
		if m := perm(t, p); !m.IsRegular() || m.Perm() != 0o600 {
			t.Errorf("file mode = %v, want regular 0600", m)
		}
		for _, d := range []string{filepath.Join(root, "cfg"), filepath.Join(root, "cfg", "shachar")} {
			if m := perm(t, d); !m.IsDir() || m.Perm() != 0o700 {
				t.Errorf("%s mode = %v, want dir 0700", d, m)
			}
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != string(content) {
			t.Errorf("content = %q, %v", got, err)
		}
		if f := ReadOTLPFile(p); f.Problem != nil {
			t.Errorf("written file refused: %v", f.Problem)
		}
	})

	t.Run("refuses symlink parent", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "real"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(filepath.Join(root, "link", "shachar", "otlp.env"), content); err == nil {
			t.Error("ancestor symlink: want error")
		}
		if es, _ := os.ReadDir(filepath.Join(root, "real")); len(es) != 0 {
			t.Errorf("wrote through ancestor link: %v", es)
		}

		if err := os.MkdirAll(filepath.Join(root, "base"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "other"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "other"), filepath.Join(root, "base", "shachar")); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(filepath.Join(root, "base", "shachar", "otlp.env"), content); err == nil {
			t.Error("immediate symlink: want error")
		}
		if es, _ := os.ReadDir(filepath.Join(root, "other")); len(es) != 0 {
			t.Errorf("wrote through immediate link: %v", es)
		}
	})

	t.Run("no temp after forced failure", func(t *testing.T) {
		d := filepath.Join(t.TempDir(), "d")
		target := filepath.Join(d, "otlp.env")
		if err := os.MkdirAll(filepath.Join(target, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		err := WriteOTLPFile(target, []byte("s3cr3t-token\n"))
		if err == nil {
			t.Fatal("want error")
		}
		if strings.Contains(err.Error(), "s3cr3t-token") {
			t.Errorf("error leaks content: %v", err)
		}
		es, rerr := os.ReadDir(d)
		if rerr != nil || len(es) != 1 || es[0].Name() != "otlp.env" {
			t.Errorf("dir = %v, %v; want only otlp.env", es, rerr)
		}
	})

	// written creates a fresh file holding content and returns its path.
	written := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "cfg", "otlp.env")
		if err := WriteOTLPFile(p, content); err != nil {
			t.Fatal(err)
		}
		return p
	}
	next := []byte("OTEL_EXPORTER_OTLP_PROTOCOL=grpc\n")

	t.Run("same bytes keep mtime", func(t *testing.T) {
		p := written(t)
		old := time.Unix(1_000_000_000, 0)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(p, content); err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Stat(p); !fi.ModTime().Equal(old) {
			t.Errorf("mtime changed to %v", fi.ModTime())
		}
	})

	t.Run("changed bytes rewrite 0600", func(t *testing.T) {
		p := written(t)
		if err := WriteOTLPFile(p, next); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(p); string(got) != string(next) {
			t.Errorf("content = %q", got)
		}
		if m := perm(t, p); m.Perm() != 0o600 {
			t.Errorf("mode = %v", m)
		}
	})

	t.Run("same-bytes 0644 repaired", func(t *testing.T) {
		p := written(t)
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WriteOTLPFile(p, content); err != nil {
			t.Fatal(err)
		}
		if m := perm(t, p); m.Perm() != 0o600 {
			t.Errorf("same-bytes 0644 not repaired: %v", m)
		}
	})

	t.Run("relative path", func(t *testing.T) {
		if err := WriteOTLPFile("rel/otlp.env", content); err == nil {
			t.Error("want error")
		}
	})
}

// requireOTLPUnreadable asserts ReadOTLPFile refuses p as unreadable without leaking secret.
func requireOTLPUnreadable(t *testing.T, p, secret string) {
	t.Helper()
	got := ReadOTLPFile(p)
	if got.Problem == nil || got.Problem.Rule != RuleUnreadable {
		t.Fatalf("problem = %+v, want rule %q", got.Problem, RuleUnreadable)
	}
	if got.Values != nil {
		t.Errorf("values = %v, want nil", got.Values)
	}
	msg := got.Problem.Error()
	if want := "telemetry config file ignored: " + p + ": unreadable"; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	if strings.Contains(msg, secret) {
		t.Errorf("message leaks file content: %q", msg)
	}
}

func TestReadOTLPFileUnreadable(t *testing.T) {
	const secret = "s3cr3t-token"
	line := "OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20" + secret + "\n"
	// ENOTDIR, parent-ELOOP and the ENOENT race are deliberately not pinned
	// here: tevel-k1swsz.12 may reclassify them as absent.
	t.Run("parent-0000", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores permission bits")
		}
		d := filepath.Join(t.TempDir(), "d")
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, "f")
		writeOTLPTest(t, p, line, 0o600)
		t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
		if err := os.Chmod(d, 0o000); err != nil {
			t.Fatal(err)
		}
		requireOTLPUnreadable(t, p, secret)
	})
	t.Run("file-0000", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores permission bits")
		}
		p := filepath.Join(t.TempDir(), "f")
		writeOTLPTest(t, p, line, 0o000)
		requireOTLPUnreadable(t, p, secret)
	})
	// Root-proof companion: CI runs go test as uid 0, so both 0000 fixtures
	// skip there (cf. archive_test.go). An over-long name fails at any uid,
	// but in the pre-open Lstat (the same branch parent-0000 reaches), not in
	// openOTLPFile. The open-failure branch is exercised only as non-root, by
	// file-0000: at uid 0 no real fixture passes the Lstat/Stat checks and
	// then fails the open, and the fstat/read failure branches have none at
	// any uid.
	t.Run("name-too-long", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), strings.Repeat("n", 300))
		if _, err := os.Lstat(p); !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatalf("precondition: Lstat err = %v, want ENAMETOOLONG", err)
		}
		requireOTLPUnreadable(t, p, secret)
	})
}

// The user config file and the local log live under lotan/, except while only
// a legacy shachar/ tree (or file) exists, which keeps being used in place.
func TestXDGPathsPreferLotanFallBackToShachar(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	getenv := func(k string) string {
		return map[string]string{"XDG_CONFIG_HOME": cfg, "XDG_STATE_HOME": state}[k]
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %q, want %q", what, got, want)
		}
	}
	check("fresh OTLPFilePath", OTLPFilePath(getenv), filepath.Join(cfg, "lotan", "otlp.env"))
	check("fresh LocalLogDir", LocalLogDir(getenv), filepath.Join(state, "lotan", "telemetry"))

	legacy := filepath.Join(cfg, "shachar", "otlp.env")
	if err := WriteOTLPFile(legacy, []byte("SHACHAR_TELEMETRY_DISABLED=true\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "shachar"), 0o700); err != nil {
		t.Fatal(err)
	}
	check("legacy OTLPFilePath", OTLPFilePath(getenv), legacy)
	check("legacy LocalLogDir", LocalLogDir(getenv), filepath.Join(state, "shachar", "telemetry"))
	if s := ResolveOTLP(func(string) string { return "" }, ReadOTLPFile(OTLPFilePath(getenv))); !s.Disabled {
		t.Fatal("the legacy file must be read when lotan/otlp.env is absent")
	}

	current := filepath.Join(cfg, "lotan", "otlp.env")
	if err := WriteOTLPFile(current, []byte("OTEL_EXPORTER_OTLP_ENDPOINT=https://gw\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "lotan", "telemetry"), 0o700); err != nil {
		t.Fatal(err)
	}
	check("migrated OTLPFilePath", OTLPFilePath(getenv), current)
	check("migrated LocalLogDir", LocalLogDir(getenv), filepath.Join(state, "lotan", "telemetry"))
}

// The renderer spells the file-only keys per namespace; both files read back
// to the same settings.
func TestRenderOTLPFileSpellsKeysPerNamespace(t *testing.T) {
	limit := int64(7)
	fc := FileConfig{Endpoint: "https://gw", SignalsOff: []string{"logs"}, LocalLogMaxBytes: &limit}
	tevel, err := RenderOTLPFile(fc)
	if err != nil {
		t.Fatal(err)
	}
	fc.Namespace = NamespaceLotan
	lotan, err := RenderOTLPFile(fc)
	if err != nil {
		t.Fatal(err)
	}
	if want := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw\nSHACHAR_TELEMETRY_SIGNALS_OFF=logs\nSHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES=7\n"; string(tevel) != want {
		t.Fatalf("tevel file = %q, want %q", tevel, want)
	}
	if want := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw\nLOTAN_TELEMETRY_SIGNALS_OFF=logs\nLOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=7\nLOTAN_TELEMETRY_NAMESPACE=lotan\n"; string(lotan) != want {
		t.Fatalf("lotan file = %q, want %q", lotan, want)
	}
	for _, data := range [][]byte{tevel, lotan} {
		values, rule := parseOTLPFile(data)
		if rule != "" {
			t.Fatalf("%q refused: %s", data, rule)
		}
		s := ResolveOTLP(func(string) string { return "" }, OTLPFile{Values: values})
		if s.LocalLogMaxBytes != 7 || len(s.SignalsOff) != 1 || s.SignalsOff[0] != "logs" {
			t.Fatalf("%q resolved to %+v", data, s)
		}
	}
}

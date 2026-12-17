package oidcclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func cacheDir(t *testing.T) (dir, path string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "supervisor")
	return dir, filepath.Join(dir, "oidc-tokens.json")
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestTokenPersistsPrivatelyAndIsSharedAcrossProviders(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
	dir, path := cacheDir(t)
	cfg := Config{TokenURL: i.srv.URL + "/token", SourceName: "s"}
	first, err := newTestProvider(t, cfg, Options{CachePath: path}).Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if mode(t, dir) != 0o700 || mode(t, path) != 0o600 {
		t.Errorf("dir %v file %v, want 0700/0600", mode(t, dir), mode(t, path))
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), testID) || strings.Contains(string(raw), testSecret) {
		t.Errorf("cache leaks credentials: %s", raw)
	}
	second, err := newTestProvider(t, cfg, Options{CachePath: path}).Token(context.Background())
	if err != nil || second != first || i.mints.Load() != 1 {
		t.Fatalf("second provider = %q, %v mints=%d", second, err, i.mints.Load())
	}
	if mode(t, filepath.Join(dir, "oidc-tokens.lock")) != 0o600 {
		t.Error("lock file is not 0600")
	}
}

func TestCachedTokenIsNotReusedAfterClientRotationOrConfigChange(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
	_, path := cacheDir(t)
	cfg := Config{TokenURL: i.srv.URL + "/token"}
	_, _ = newTestProvider(t, cfg, Options{CachePath: path}).Token(context.Background())
	rotated := newTestProvider(t, cfg, Options{CachePath: path, LookupEnv: func(n string) (string, bool) {
		if n == "CID" {
			return "other-client", true
		}
		return testEnv(n)
	}})
	_, _ = rotated.Token(context.Background())
	cfg.Scopes = []string{"extra"}
	_, _ = newTestProvider(t, cfg, Options{CachePath: path}).Token(context.Background())
	if i.mints.Load() != 3 {
		t.Errorf("mints = %d, want 3", i.mints.Load())
	}
}

func TestExpiredCachedTokenIsReplacedAndPruned(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 100) })
	_, path := cacheDir(t)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	cfg := Config{TokenURL: i.srv.URL + "/token"}
	_, _ = newTestProvider(t, cfg, Options{CachePath: path, Clock: clk.now}).Token(context.Background())
	clk.advance(time.Hour)
	cfg.SourceName = "other"
	_, _ = newTestProvider(t, cfg, Options{CachePath: path, Clock: clk.now}).Token(context.Background())
	var doc cacheFile
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Entries) != 1 {
		t.Fatalf("entries = %d, err %v: want the expired one pruned", len(doc.Entries), err)
	}
}

func TestInsecureCacheFileFailsOpenAndIsReplaced(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, dir, path string){
		"corrupt": func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"world readable": func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte(`{"schema_version":1,"entries":{}}`), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(path, 0o644)
		},
		"symlink": func(t *testing.T, dir, path string) {
			if err := os.WriteFile(filepath.Join(dir, "elsewhere"), []byte("victim"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", path); err != nil {
				t.Fatal(err)
			}
		},
		"wrong schema": func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte(`{"schema_version":99,"entries":{}}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
			dir, path := cacheDir(t)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			plant(t, dir, path)
			tok, err := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{CachePath: path}).Token(context.Background())
			if err != nil || tok != "tok-1" {
				t.Fatalf("Token = %q, %v", tok, err)
			}
			fi, err := os.Lstat(path)
			if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
				t.Fatalf("cache not replaced by a 0600 regular file: %v %v", fi, err)
			}
			if again, _ := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{CachePath: path}).Token(context.Background()); again != tok {
				t.Errorf("replaced cache is not readable: %q", again)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "elsewhere")); err == nil && string(b) != "victim" {
				t.Errorf("symlink target was written: %q", b)
			}
		})
	}
}

func TestUntrustedCacheLocationKeepsTokenInMemoryOnly(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"broad parent dir": func(t *testing.T, dir string) {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(dir, 0o755)
		},
		"symlinked lock": func(t *testing.T, dir string) {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", filepath.Join(dir, "oidc-tokens.lock")); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked parent dir": func(t *testing.T, dir string) {
			real := dir + "-real"
			if err := os.MkdirAll(real, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
			dir, path := cacheDir(t)
			setup(t, dir)
			p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{CachePath: path})
			first, err := p.Token(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if again, _ := p.Token(context.Background()); again != first || i.mints.Load() != 1 {
				t.Errorf("memory cache not used: mints=%d", i.mints.Load())
			}
			if _, err := os.Stat(path); err == nil {
				t.Error("token written into an untrusted location")
			}
			if _, err := os.Stat(filepath.Join(dir, "elsewhere")); err == nil {
				t.Error("symlinked lock target was created")
			}
		})
	}
}

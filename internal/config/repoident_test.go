package config

import "testing"

func TestParseRemoteNormalizesHostOwnerAndRepo(t *testing.T) {
	type want struct {
		host, owner, repo string
		ok                bool
	}
	for in, w := range map[string]want{
		"git@GitHub.com:TehomIO/Lotan.git":              {"github.com", "tehomio", "lotan", true},
		"ssh://git@github.com/tehomio/lotan.git":        {"github.com", "tehomio", "lotan", true},
		"git+ssh://git@gitlab.example:2222/acme/app":    {"gitlab.example", "acme", "app", true},
		"git://example.org/acme/app.git":                {"example.org", "acme", "app", true},
		"https://user:tok@GitHub.com:443/Acme/App.git/": {"github.com", "acme", "app", true},
		"http://example.org/acme/app?x=1#frag":          {"example.org", "acme", "app", true},
		"github.com:acme/app":                           {"github.com", "acme", "app", true},
		"/srv/git/lotan.git":                            {},
		"./lotan":                                       {},
		"~/src/lotan":                                   {},
		"file:///acme/lotan.git":                        {},
		"https://gitlab.com/group/sub/lotan.git":        {},
		"https://github.com/lotan.git":                  {},
		"https://github.com/acme/../app":                {},
		"https://github.com/../app":                     {},
		"git@github.com:acme/..":                        {},
		"git@github.com:-acme/app":                      {},
		"https://github.com/acme/a%2fb":                 {},
		"https://github.com//app":                       {},
		"":                                              {},
	} {
		host, owner, repo, ok := ParseRemote(in)
		if (want{host, owner, repo, ok}) != w {
			t.Errorf("ParseRemote(%q) = %q %q %q %v, want %+v", in, host, owner, repo, ok, w)
		}
	}
}

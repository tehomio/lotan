package redact_test

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/redact"
)

func TestPII(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "email",
			in:   "contact alice.smith+ops@example.com for help",
			want: "contact " + redact.PIIPlaceholder + " for help",
		},
		{
			name: "jwt",
			in:   "auth eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c done",
			want: "auth " + redact.PIIPlaceholder + " done",
		},
		{
			name: "e164 phone",
			in:   "call +441234567890 now",
			want: "call " + redact.PIIPlaceholder + " now",
		},
		{
			name: "us phone parens",
			in:   "call (415) 555-0123",
			want: "call " + redact.PIIPlaceholder,
		},
		{
			name: "us phone dashes",
			in:   "call 415-555-0123",
			want: "call " + redact.PIIPlaceholder,
		},
		{
			name: "us phone dots",
			in:   "call 415.555.0123",
			want: "call " + redact.PIIPlaceholder,
		},
		{
			name: "us phone plus one",
			in:   "call +1 415 555 0123",
			want: "call " + redact.PIIPlaceholder,
		},
		{
			name: "ssn",
			in:   "ssn 123-45-6789",
			want: "ssn " + redact.PIIPlaceholder,
		},
		{
			name: "luhn valid card with spaces",
			in:   "card 4532 0151 1283 0366",
			want: "card " + redact.PIIPlaceholder,
		},
		{
			name: "luhn valid card with dashes",
			in:   "card 4532-0151-1283-0366",
			want: "card " + redact.PIIPlaceholder,
		},
		{
			name: "luhn invalid digit run preserved",
			in:   "id 4532015112830367",
			want: "id 4532015112830367",
		},
		{
			name: "cookie header",
			in:   "Cookie: a=b; c=d",
			want: "Cookie: " + redact.PIIPlaceholder,
		},
		{
			name: "set-cookie header",
			in:   "Set-Cookie: sid=xyz; HttpOnly",
			want: "Set-Cookie: " + redact.PIIPlaceholder,
		},
		{
			name: "session assignment",
			in:   "session=abc123 sessionid=def456 session_id=abc JSESSIONID=ABCDEF PHPSESSID=abc x-session-token: abc \"session\": \"abc\"",
			want: "session=" + redact.PIIPlaceholder + " sessionid=" + redact.PIIPlaceholder + " session_id=" + redact.PIIPlaceholder + " JSESSIONID=" + redact.PIIPlaceholder + " PHPSESSID=" + redact.PIIPlaceholder + " x-session-token: " + redact.PIIPlaceholder + " \"session\": \"" + redact.PIIPlaceholder + "\"",
		},
		{
			name: "preserves non-session words",
			in:   "assessment: ok processing: done",
			want: "assessment: ok processing: done",
		},
		{
			name: "query string token key sig",
			in:   "https://example.com/cb?token=abc&sig=xyz&api_key=secret1&X-Amz-Signature=abc",
			want: "https://example.com/cb?token=" + redact.PIIPlaceholder + "&sig=" + redact.PIIPlaceholder + "&api_key=" + redact.PIIPlaceholder + "&X-Amz-Signature=" + redact.PIIPlaceholder,
		},
		{
			name: "non-loopback ipv4",
			in:   "src 192.0.2.10 dst 10.20.30.40",
			want: "src " + redact.PIIPlaceholder + " dst " + redact.PIIPlaceholder,
		},
		{
			name: "non-loopback ipv6",
			in:   "peer 2001:db8::1 [2001:db8::1]:8443 fe80::1%eth0 ::ffff:10.0.0.1 2001:db8:0:0:0:0:0:1 ip=2001:db8::5 connected to 2001:db8::1. from 2001:db8::1:",
			want: "peer " + redact.PIIPlaceholder + " [" + redact.PIIPlaceholder + "]:8443 " + redact.PIIPlaceholder + "%eth0 " + redact.PIIPlaceholder + " " + redact.PIIPlaceholder + " ip=" + redact.PIIPlaceholder + " connected to " + redact.PIIPlaceholder + ". from " + redact.PIIPlaceholder + ":",
		},
		{
			name: "colon-prefixed ipv6",
			in:   "ip:2001:db8::1 client_ip:fe80::1",
			want: "ip:" + redact.PIIPlaceholder + " client_ip:" + redact.PIIPlaceholder,
		},
		{
			name: "preserves loopback and unspecified ipv6",
			in:   "local 127.0.0.1 and ::1 and ::",
			want: "local 127.0.0.1 and ::1 and ::",
		},
		{
			name: "preserves symbol frames with double colons",
			in:   "core::result::unwrap_failed tokio::runtime::task std::__1::basic_string<char>::append Foo::Bar.baz (lib/foo.rb:12) App\\Http\\Kernel::handle (Kernel.php:12)",
			want: "core::result::unwrap_failed tokio::runtime::task std::__1::basic_string<char>::append Foo::Bar.baz (lib/foo.rb:12) App\\Http\\Kernel::handle (Kernel.php:12)",
		},
		{
			name: "preserves file line stack frames",
			in:   "at main.go:42 and /src/pkg/x.go:123:9",
			want: "at main.go:42 and /src/pkg/x.go:123:9",
		},
		{
			name: "preserves git shas",
			in:   "commits abcdef1 and 0123456789abcdef0123456789abcdef01234567",
			want: "commits abcdef1 and 0123456789abcdef0123456789abcdef01234567",
		},
		{
			name: "preserves semver",
			in:   "versions v1.2.3 1.2.3-rc.1 0.14.5",
			want: "versions v1.2.3 1.2.3-rc.1 0.14.5",
		},
		{
			name: "preserves timestamps",
			in:   "ts 2026-12-21T23:08:09Z",
			want: "ts 2026-12-21T23:08:09Z",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := redact.PII(tc.in); got != tc.want {
				t.Fatalf("PII(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSecretsAndPII(t *testing.T) {
	in := "Authorization: Bearer tok123 user alice@example.com"
	want := "Authorization: Bearer " + redact.Placeholder + " user " + redact.PIIPlaceholder
	if got := redact.SecretsAndPII(in); got != want {
		t.Fatalf("SecretsAndPII(%q) = %q, want %q", in, got, want)
	}
}

func TestJSONValue(t *testing.T) {
	orig := map[string]any{
		"email": "alice@example.com",
		"count": 42,
		"items": []any{"Bearer secret123", true},
	}
	got := redact.JSONValue(orig)

	want := map[string]any{
		"email": redact.PIIPlaceholder,
		"count": 42,
		"items": []any{"Bearer " + redact.Placeholder, true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("JSONValue() = %#v, want %#v", got, want)
	}
	if orig["email"] != "alice@example.com" {
		t.Fatalf("input map was mutated: %#v", orig)
	}
	if orig["items"].([]any)[0] != "Bearer secret123" {
		t.Fatalf("input slice was mutated: %#v", orig)
	}

	// Build a 10-level nested map; depth >= 8 must be replaced with Placeholder.
	deep := map[string]any{"leaf": "alice@example.com"}
	for i := 0; i < 9; i++ {
		deep = map[string]any{"n": deep}
	}
	redactedDeep := redact.JSONValue(deep).(map[string]any)
	cur := any(redactedDeep)
	for i := 0; i < 8; i++ {
		cur = cur.(map[string]any)["n"]
	}
	if cur != redact.Placeholder {
		t.Fatalf("depth 8 container = %#v, want %q", cur, redact.Placeholder)
	}
}

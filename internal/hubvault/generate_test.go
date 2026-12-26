package hubvault

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"
)

var (
	reHex          = regexp.MustCompile(`^[0-9a-f]+$`)
	reBase64       = regexp.MustCompile(`^[A-Za-z0-9+/]+$`)
	reBase64URL    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reAlphanumeric = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	reUUIDv4       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func TestGenerateSSHEd25519(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		got, err := Generate(SecretGeneratorSpec{Generator: GeneratorSSHEd25519})
		if err != nil {
			t.Fatalf("Generate(ssh-ed25519) error = %v", err)
		}

		privPEM := got.Values["private_key"]
		pubLine := got.Values["public_key"]
		if privPEM == "" || pubLine == "" {
			t.Fatalf("expected non-empty private_key and public_key, got %d keys (private_key len=%d, public_key len=%d)", len(got.Values), len(privPEM), len(pubLine))
		}

		rawPriv, err := ssh.ParseRawPrivateKey([]byte(privPEM))
		if err != nil {
			t.Fatalf("ssh.ParseRawPrivateKey failed: %v", err)
		}
		edPriv, ok := rawPriv.(*ed25519.PrivateKey)
		if !ok {
			t.Fatalf("expected *ed25519.PrivateKey, got %T", rawPriv)
		}

		signer, err := ssh.ParsePrivateKey([]byte(privPEM))
		if err != nil {
			t.Fatalf("ssh.ParsePrivateKey failed: %v", err)
		}

		parsedPub, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
		if err != nil {
			t.Fatalf("ssh.ParseAuthorizedKey failed: %v", err)
		}
		if comment != "lotan-generated" {
			t.Errorf("comment = %q, want %q", comment, "lotan-generated")
		}
		if string(parsedPub.Marshal()) != string(signer.PublicKey().Marshal()) {
			t.Errorf("parsed authorized_key does not match private key public part")
		}
		derivedSSHPub, err := ssh.NewPublicKey(edPriv.Public())
		if err != nil {
			t.Fatalf("ssh.NewPublicKey failed: %v", err)
		}
		wantFP := ssh.FingerprintSHA256(derivedSSHPub)

		if got.PublicKey != pubLine {
			t.Errorf("PublicKey = %q, want %q", got.PublicKey, pubLine)
		}
		if got.Fingerprint != wantFP {
			t.Errorf("Fingerprint = %q, want %q", got.Fingerprint, wantFP)
		}

		if len(got.Keys) != 2 {
			t.Fatalf("len(Keys) = %d, want 2", len(got.Keys))
		}
		privHash := sha256Hex(privPEM)
		for _, km := range got.Keys {
			if km.SHA256 != "" {
				t.Errorf("ssh-ed25519 key %q must not populate SHA256, got %q", km.Key, km.SHA256)
			}
			if km.BcryptCost != 0 {
				t.Errorf("ssh-ed25519 key %q must not populate BcryptCost, got %d", km.Key, km.BcryptCost)
			}
			switch km.Key {
			case "private_key":
				if km.Length != len(privPEM) {
					t.Errorf("private_key length = %d, want %d", km.Length, len(privPEM))
				}
			case "public_key":
				if km.Length != len(pubLine) {
					t.Errorf("public_key length = %d, want %d", km.Length, len(pubLine))
				}
			default:
				t.Errorf("unexpected key meta %q", km.Key)
			}
		}

		assertNoLeakageInJSON(t, got, privPEM, privHash)
	})

	t.Run("custom comment and field names", func(t *testing.T) {
		got, err := Generate(SecretGeneratorSpec{
			Generator:       GeneratorSSHEd25519,
			Comment:         "lotan-jellyfin-rffmpeg",
			PrivateKeyField: "id_ed25519",
			PublicKeyField:  "id_ed25519.pub",
		})
		if err != nil {
			t.Fatalf("Generate error = %v", err)
		}
		if len(got.Values) != 2 || got.Values["id_ed25519"] == "" || got.Values["id_ed25519.pub"] == "" {
			t.Fatalf("expected custom key fields, got %d keys", len(got.Values))
		}
		_, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(got.PublicKey))
		if err != nil {
			t.Fatalf("ssh.ParseAuthorizedKey failed: %v", err)
		}
		if comment != "lotan-jellyfin-rffmpeg" {
			t.Errorf("comment = %q, want %q", comment, "lotan-jellyfin-rffmpeg")
		}
		assertNoLeakageInJSON(t, got, got.Values["id_ed25519"], sha256Hex(got.Values["id_ed25519"]))
	})
}

func TestGenerateRandom(t *testing.T) {
	cases := []struct {
		name    string
		spec    SecretGeneratorSpec
		wantKey string
		wantLen int
		wantRe  *regexp.Regexp
	}{
		{
			name:    "defaults",
			spec:    SecretGeneratorSpec{Generator: GeneratorRandom},
			wantKey: "value",
			wantLen: 32,
			wantRe:  reBase64URL,
		},
		{
			name:    "hex min length",
			spec:    SecretGeneratorSpec{Generator: GeneratorRandom, Encoding: "hex", Length: 16, ValueField: "api_key"},
			wantKey: "api_key",
			wantLen: 16,
			wantRe:  reHex,
		},
		{
			name:    "base64 max length",
			spec:    SecretGeneratorSpec{Generator: GeneratorRandom, Encoding: "base64", Length: 128},
			wantKey: "value",
			wantLen: 128,
			wantRe:  reBase64,
		},
		{
			name:    "base64url odd length",
			spec:    SecretGeneratorSpec{Generator: GeneratorRandom, Encoding: "base64url", Length: 33},
			wantKey: "value",
			wantLen: 33,
			wantRe:  reBase64URL,
		},
		{
			name:    "alphanumeric",
			spec:    SecretGeneratorSpec{Generator: GeneratorRandom, Encoding: "alphanumeric", Length: 48},
			wantKey: "value",
			wantLen: 48,
			wantRe:  reAlphanumeric,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Generate(tc.spec)
			if err != nil {
				t.Fatalf("Generate error = %v", err)
			}
			val := got.Values[tc.wantKey]
			if len(val) != tc.wantLen {
				t.Errorf("len(val) = %d, want %d", len(val), tc.wantLen)
			}
			if !tc.wantRe.MatchString(val) {
				t.Errorf("val did not match expected charset for %s", tc.name)
			}
			if got.PublicKey != "" || got.Fingerprint != "" {
				t.Errorf("unexpected SSH metadata on random secret: pub=%q fp=%q", got.PublicKey, got.Fingerprint)
			}
			if len(got.Keys) != 1 {
				t.Fatalf("len(Keys) = %d, want 1", len(got.Keys))
			}
			wantSum := sha256.Sum256([]byte(val))
			wantHex := hex.EncodeToString(wantSum[:])
			km := got.Keys[0]
			if km.Key != tc.wantKey || km.Length != tc.wantLen || km.SHA256 != wantHex || km.BcryptCost != 0 {
				t.Errorf("unexpected meta = %+v", km)
			}
			assertNoLeakageInJSON(t, got, val)
		})
	}

	a, err := Generate(SecretGeneratorSpec{Generator: GeneratorRandom})
	if err != nil {
		t.Fatalf("Generate(1) error = %v", err)
	}
	b, err := Generate(SecretGeneratorSpec{Generator: GeneratorRandom})
	if err != nil {
		t.Fatalf("Generate(2) error = %v", err)
	}
	if a.Values["value"] == b.Values["value"] {
		t.Errorf("two independent random generations produced identical values")
	}
}

func TestGenerateUUID(t *testing.T) {
	got, err := Generate(SecretGeneratorSpec{
		Generator:  GeneratorUUID,
		ValueField: "client_id",
	})
	if err != nil {
		t.Fatalf("Generate(uuid) error = %v", err)
	}
	val := got.Values["client_id"]
	if len(val) != 36 {
		t.Fatalf("len(uuid) = %d, want 36", len(val))
	}
	if !reUUIDv4.MatchString(val) {
		t.Errorf("uuid (len=%d) is not a lowercase RFC 4122 UUIDv4", len(val))
	}
	if len(got.Keys) != 1 || got.Keys[0].Key != "client_id" || got.Keys[0].Length != 36 || got.Keys[0].SHA256 != sha256Hex(val) {
		t.Errorf("unexpected meta = %+v", got.Keys)
	}
	assertNoLeakageInJSON(t, got, val)

	other, err := Generate(SecretGeneratorSpec{Generator: GeneratorUUID})
	if err != nil {
		t.Fatalf("Generate(uuid 2) error = %v", err)
	}
	if other.Values["value"] == val {
		t.Errorf("two UUIDv4 generations produced identical values")
	}
}

func TestGeneratePasswordHash(t *testing.T) {
	t.Run("low cost custom fields and max length 72", func(t *testing.T) {
		got, err := Generate(SecretGeneratorSpec{
			Generator:     GeneratorPasswordHash,
			Encoding:      "alphanumeric",
			Length:        72,
			BcryptCost:    10,
			PasswordField: "admin_pw",
			HashField:     "admin_pw_hash",
		})
		if err != nil {
			t.Fatalf("Generate(password-hash, alphanumeric, len=72) error = %v", err)
		}
		pw := got.Values["admin_pw"]
		hash := got.Values["admin_pw_hash"]
		if len(pw) != 72 {
			t.Fatalf("len(pw) = %d, want 72", len(pw))
		}
		if !reAlphanumeric.MatchString(pw) {
			t.Fatalf("password (len=%d) did not match alphanumeric charset", len(pw))
		}
		if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)); err != nil {
			t.Fatalf("CompareHashAndPassword failed: %v", err)
		}
		// Flip the 72nd byte to verify no silent truncation occurred.
		mutated := []byte(pw)
		if mutated[71] == 'a' {
			mutated[71] = 'b'
		} else {
			mutated[71] = 'a'
		}
		if err := bcrypt.CompareHashAndPassword([]byte(hash), mutated); err == nil {
			t.Fatalf("mutated 72nd byte unexpectedly matched bcrypt hash")
		}
		cost, err := bcrypt.Cost([]byte(hash))
		if err != nil || cost != 10 {
			t.Fatalf("bcrypt.Cost = (%d, %v), want (10, nil)", cost, err)
		}
		if len(got.Keys) != 2 {
			t.Fatalf("len(Keys) = %d, want 2", len(got.Keys))
		}
		for _, km := range got.Keys {
			switch km.Key {
			case "admin_pw":
				if km.Length != len(pw) || km.SHA256 != sha256Hex(pw) || km.BcryptCost != 0 {
					t.Errorf("unexpected password meta: %+v", km)
				}
			case "admin_pw_hash":
				if km.Length != len(hash) || km.SHA256 != sha256Hex(hash) || km.BcryptCost != 10 {
					t.Errorf("unexpected hash meta: %+v", km)
				}
			default:
				t.Errorf("unexpected key meta: %+v", km)
			}
		}
		assertNoLeakageInJSON(t, got, pw, hash)
	})

	t.Run("defaults", func(t *testing.T) {
		got, err := Generate(SecretGeneratorSpec{Generator: GeneratorPasswordHash})
		if err != nil {
			t.Fatalf("Generate(password-hash defaults) error = %v", err)
		}
		pw := got.Values["password"]
		hash := got.Values["password_hash"]
		if len(pw) != 32 {
			t.Errorf("default password len = %d, want 32", len(pw))
		}
		if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)); err != nil {
			t.Errorf("CompareHashAndPassword failed: %v", err)
		}
		cost, err := bcrypt.Cost([]byte(hash))
		if err != nil || cost != 12 {
			t.Errorf("default bcrypt cost = (%d, %v), want (12, nil)", cost, err)
		}
		assertNoLeakageInJSON(t, got, pw, hash)
	})
}

func TestGenerateMultiKey(t *testing.T) {
	got, err := Generate(SecretGeneratorSpec{
		Keys: map[string]KeyGeneratorSpec{
			"signing_key": {Generator: GeneratorRandom, Encoding: "hex", Length: 64},
			"client_uuid": {Generator: GeneratorUUID},
			"api_secret":  {Generator: GeneratorRandom},
		},
	})
	if err != nil {
		t.Fatalf("Generate(multi-key) error = %v", err)
	}
	if len(got.Values) != 3 {
		t.Fatalf("len(Values) = %d, want 3", len(got.Values))
	}
	if len(got.Values["signing_key"]) != 64 || !reHex.MatchString(got.Values["signing_key"]) {
		t.Errorf("signing_key invalid")
	}
	if !reUUIDv4.MatchString(got.Values["client_uuid"]) {
		t.Errorf("client_uuid (len=%d) invalid", len(got.Values["client_uuid"]))
	}
	if len(got.Values["api_secret"]) != 32 || !reBase64URL.MatchString(got.Values["api_secret"]) {
		t.Errorf("api_secret invalid")
	}
	if len(got.Keys) != 3 {
		t.Fatalf("len(Keys) = %d, want 3", len(got.Keys))
	}
	wantOrder := []string{"api_secret", "client_uuid", "signing_key"}
	for i, wantKey := range wantOrder {
		if got.Keys[i].Key != wantKey {
			t.Errorf("Keys[%d].Key = %q, want %q", i, got.Keys[i].Key, wantKey)
		}
		val := got.Values[wantKey]
		if got.Keys[i].Length != len(val) || got.Keys[i].SHA256 != sha256Hex(val) {
			t.Errorf("Keys[%d] meta mismatch: %+v", i, got.Keys[i])
		}
	}
	assertNoLeakageInJSON(t, got, got.Values["signing_key"], got.Values["client_uuid"], got.Values["api_secret"])
}

func TestValidateBoundsAndErrors(t *testing.T) {
	invalid := []struct {
		name string
		spec SecretGeneratorSpec
	}{
		{
			name: "empty spec",
			spec: SecretGeneratorSpec{},
		},
		{
			name: "mutually exclusive generator and keys",
			spec: SecretGeneratorSpec{
				Generator: GeneratorRandom,
				Keys:      map[string]KeyGeneratorSpec{"a": {Generator: GeneratorUUID}},
			},
		},
		{
			name: "keys with top-level encoding",
			spec: SecretGeneratorSpec{
				Encoding: "hex",
				Keys:     map[string]KeyGeneratorSpec{"a": {Generator: GeneratorUUID}},
			},
		},
		{
			name: "multi-key rejects ssh-ed25519",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {Generator: GeneratorSSHEd25519}},
			},
		},
		{
			name: "multi-key rejects password-hash",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {Generator: GeneratorPasswordHash}},
			},
		},
		{
			name: "multi-key rejects empty key generator",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {}},
			},
		},
		{
			name: "multi-key rejects invalid key name",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"bad/key": {Generator: GeneratorUUID}},
			},
		},
		{
			name: "multi-key random length 15",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {Generator: GeneratorRandom, Length: 15}},
			},
		},
		{
			name: "multi-key random length 129",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {Generator: GeneratorRandom, Length: 129}},
			},
		},
		{
			name: "multi-key uuid rejects encoding",
			spec: SecretGeneratorSpec{
				Keys: map[string]KeyGeneratorSpec{"k": {Generator: GeneratorUUID, Encoding: "hex"}},
			},
		},
		{
			name: "unknown top-level generator",
			spec: SecretGeneratorSpec{Generator: "rsa-4096"},
		},
		{
			name: "random length 15",
			spec: SecretGeneratorSpec{Generator: GeneratorRandom, Length: 15},
		},
		{
			name: "random length 129",
			spec: SecretGeneratorSpec{Generator: GeneratorRandom, Length: 129},
		},
		{
			name: "random negative length",
			spec: SecretGeneratorSpec{Generator: GeneratorRandom, Length: -1},
		},
		{
			name: "random unsupported encoding",
			spec: SecretGeneratorSpec{Generator: GeneratorRandom, Encoding: "base32"},
		},
		{
			name: "random invalid value_field",
			spec: SecretGeneratorSpec{Generator: GeneratorRandom, ValueField: "has space"},
		},
		{
			name: "uuid rejects length",
			spec: SecretGeneratorSpec{Generator: GeneratorUUID, Length: 36},
		},
		{
			name: "uuid rejects encoding",
			spec: SecretGeneratorSpec{Generator: GeneratorUUID, Encoding: "hex"},
		},
		{
			name: "password-hash length 15",
			spec: SecretGeneratorSpec{Generator: GeneratorPasswordHash, Length: 15},
		},
		{
			name: "password-hash length 73",
			spec: SecretGeneratorSpec{Generator: GeneratorPasswordHash, Length: 73},
		},
		{
			name: "password-hash bcrypt cost 9",
			spec: SecretGeneratorSpec{Generator: GeneratorPasswordHash, BcryptCost: 9},
		},
		{
			name: "password-hash bcrypt cost 15",
			spec: SecretGeneratorSpec{Generator: GeneratorPasswordHash, BcryptCost: 15},
		},
		{
			name: "password-hash duplicate field names",
			spec: SecretGeneratorSpec{Generator: GeneratorPasswordHash, PasswordField: "same", HashField: "same"},
		},
		{
			name: "ssh-ed25519 comment too long",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Comment: strings.Repeat("a", 129)},
		},
		{
			name: "ssh-ed25519 comment newline",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Comment: "line1\nline2"},
		},
		{
			name: "ssh-ed25519 comment non-ASCII",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Comment: "café"},
		},
		{
			name: "ssh-ed25519 duplicate field names",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, PrivateKeyField: "key", PublicKeyField: "key"},
		},
		{
			name: "ssh-ed25519 invalid field name",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, PrivateKeyField: "bad$name"},
		},
		{
			name: "ssh-ed25519 rejects length",
			spec: SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Length: 32},
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.spec.Validate(); err == nil {
				t.Errorf("Validate() = nil, want error")
			}
			if _, err := Generate(tc.spec); err == nil {
				t.Errorf("Generate() = nil, want error")
			}
		})
	}
}

func assertNoLeakageInJSON(t *testing.T, secret GeneratedSecret, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(secret)
	if err != nil {
		t.Fatalf("json.Marshal(GeneratedSecret) error = %v", err)
	}
	s := string(raw)
	for _, needle := range forbidden {
		if needle == "" {
			continue
		}
		if strings.Contains(s, needle) {
			t.Errorf("JSON metadata leaked forbidden secret material")
		}
	}
}

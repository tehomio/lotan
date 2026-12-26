package hubvault

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"
)

// GeneratorKind identifies a supported server-side mechanical secret generator.
type GeneratorKind string

const (
	// GeneratorSSHEd25519 generates an OpenSSH Ed25519 keypair.
	GeneratorSSHEd25519 GeneratorKind = "ssh-ed25519"
	// GeneratorRandom generates a cryptographically random encoded string.
	GeneratorRandom GeneratorKind = "random"
	// GeneratorUUID generates a lowercase RFC 4122 UUIDv4 string.
	GeneratorUUID GeneratorKind = "uuid"
	// GeneratorPasswordHash generates a random password and its bcrypt hash.
	GeneratorPasswordHash GeneratorKind = "password-hash"

	// Encoding names accepted by GeneratorRandom and GeneratorPasswordHash.
	encodingHex          = "hex"
	encodingBase64       = "base64"
	encodingBase64URL    = "base64url"
	encodingAlphanumeric = "alphanumeric"

	defaultSSHComment         = "lotan-generated"
	maxSSHCommentLen          = 128
	defaultSSHPrivateKeyField = "private_key"
	defaultSSHPublicKeyField  = "public_key"
	defaultValueField         = "value"
	defaultPasswordField      = "password"
	defaultHashField          = "password_hash"
	defaultRandomLength       = 32
	minRandomLength           = 16
	maxRandomLength           = 128
	defaultPasswordLength     = 32
	minPasswordLength         = 16
	maxPasswordLength         = 72
	defaultBcryptCost         = 12
	minBcryptCost             = 10
	maxBcryptCost             = 14
	maxGeneratorKeyNameLen    = 128

	alphanumericAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

// KeyGeneratorSpec configures one key in a multi-key SecretGeneratorSpec.
// Only GeneratorRandom and GeneratorUUID are allowed per key.
type KeyGeneratorSpec struct {
	Generator GeneratorKind `json:"generator" toml:"generator"`
	Encoding  string        `json:"encoding,omitempty" toml:"encoding"`
	Length    int           `json:"length,omitempty" toml:"length"`
}

// SecretGeneratorSpec configures mechanical secret generation for either a
// single top-level Generator or a multi-key Keys map (mutually exclusive).
type SecretGeneratorSpec struct {
	Generator       GeneratorKind               `json:"generator,omitempty" toml:"generator"`
	Encoding        string                      `json:"encoding,omitempty" toml:"encoding"`
	Length          int                         `json:"length,omitempty" toml:"length"`
	BcryptCost      int                         `json:"bcryptCost,omitempty" toml:"bcrypt_cost"`
	Comment         string                      `json:"comment,omitempty" toml:"comment"`
	PrivateKeyField string                      `json:"privateKeyField,omitempty" toml:"private_key_field"`
	PublicKeyField  string                      `json:"publicKeyField,omitempty" toml:"public_key_field"`
	ValueField      string                      `json:"valueField,omitempty" toml:"value_field"`
	PasswordField   string                      `json:"passwordField,omitempty" toml:"password_field"`
	HashField       string                      `json:"hashField,omitempty" toml:"hash_field"`
	Keys            map[string]KeyGeneratorSpec `json:"keys,omitempty" toml:"keys"`
}

// GeneratedKeyMeta is a non-secret metadata projection for a single KV-v2 key.
type GeneratedKeyMeta struct {
	Key        string `json:"key"`
	Length     int    `json:"length"`
	SHA256     string `json:"sha256,omitempty"`
	BcryptCost int    `json:"bcryptCost,omitempty"`
}

// GeneratedSecret holds freshly generated KV-v2 values alongside non-secret
// metadata projections. Callers must write Values directly to Vault and discard
// them; PublicKey, Fingerprint, and Keys carry zero secret material.
type GeneratedSecret struct {
	Values      map[string]string  `json:"-"`
	PublicKey   string             `json:"publicKey,omitempty"`
	Fingerprint string             `json:"fingerprint,omitempty"`
	Keys        []GeneratedKeyMeta `json:"keys,omitempty"`
}

// Validate checks a per-key generator specification.
func (s KeyGeneratorSpec) Validate() error {
	switch s.Generator {
	case GeneratorRandom:
		if err := validateEncoding(s.Encoding); err != nil {
			return err
		}
		if err := validateLength(s.Length, minRandomLength, maxRandomLength); err != nil {
			return err
		}
		return nil
	case GeneratorUUID:
		if s.Encoding != "" {
			return errors.New("hubvault: uuid generator does not accept encoding")
		}
		if s.Length != 0 {
			return errors.New("hubvault: uuid generator does not accept length")
		}
		return nil
	case "":
		return errors.New("hubvault: key generator is required")
	default:
		return fmt.Errorf("hubvault: multi-key entry does not support generator %q", s.Generator)
	}
}

// Validate checks the generator specification, enforcing defaults, bounds,
// key-name rules, and mutual exclusion between Generator and Keys.
func (s SecretGeneratorSpec) Validate() error {
	hasTop := s.Generator != ""
	hasKeys := len(s.Keys) > 0
	if hasTop && hasKeys {
		return errors.New("hubvault: generator and keys are mutually exclusive")
	}
	if !hasTop && !hasKeys {
		return errors.New("hubvault: either generator or keys must be specified")
	}

	if hasKeys {
		if s.Encoding != "" || s.Length != 0 || s.BcryptCost != 0 || s.Comment != "" ||
			s.PrivateKeyField != "" || s.PublicKeyField != "" || s.ValueField != "" ||
			s.PasswordField != "" || s.HashField != "" {
			return errors.New("hubvault: top-level generator options cannot be set when keys is used")
		}
		names := sortedKeyNames(s.Keys)
		for _, k := range names {
			if err := validateGeneratorKeyName(k); err != nil {
				return fmt.Errorf("hubvault: invalid key %q: %w", k, err)
			}
			if err := s.Keys[k].Validate(); err != nil {
				return fmt.Errorf("hubvault: key %q: %w", k, err)
			}
		}
		return nil
	}

	switch s.Generator {
	case GeneratorSSHEd25519:
		if s.Encoding != "" || s.Length != 0 || s.BcryptCost != 0 ||
			s.ValueField != "" || s.PasswordField != "" || s.HashField != "" {
			return errors.New("hubvault: ssh-ed25519 generator does not accept encoding, length, bcrypt_cost, value_field, password_field, or hash_field")
		}
		if err := validateSSHComment(s.Comment); err != nil {
			return err
		}
		privField := defaultIfEmpty(s.PrivateKeyField, defaultSSHPrivateKeyField)
		pubField := defaultIfEmpty(s.PublicKeyField, defaultSSHPublicKeyField)
		if err := validateGeneratorKeyName(privField); err != nil {
			return fmt.Errorf("hubvault: invalid private_key_field: %w", err)
		}
		if err := validateGeneratorKeyName(pubField); err != nil {
			return fmt.Errorf("hubvault: invalid public_key_field: %w", err)
		}
		if privField == pubField {
			return errors.New("hubvault: private_key_field and public_key_field must be distinct")
		}
		return nil

	case GeneratorRandom:
		if s.BcryptCost != 0 || s.Comment != "" || s.PrivateKeyField != "" ||
			s.PublicKeyField != "" || s.PasswordField != "" || s.HashField != "" {
			return errors.New("hubvault: random generator does not accept bcrypt_cost, comment, ssh key fields, or password fields")
		}
		if err := validateEncoding(s.Encoding); err != nil {
			return err
		}
		if err := validateLength(s.Length, minRandomLength, maxRandomLength); err != nil {
			return err
		}
		valField := defaultIfEmpty(s.ValueField, defaultValueField)
		if err := validateGeneratorKeyName(valField); err != nil {
			return fmt.Errorf("hubvault: invalid value_field: %w", err)
		}
		return nil

	case GeneratorUUID:
		if s.Encoding != "" || s.Length != 0 || s.BcryptCost != 0 || s.Comment != "" ||
			s.PrivateKeyField != "" || s.PublicKeyField != "" || s.PasswordField != "" || s.HashField != "" {
			return errors.New("hubvault: uuid generator only accepts value_field")
		}
		valField := defaultIfEmpty(s.ValueField, defaultValueField)
		if err := validateGeneratorKeyName(valField); err != nil {
			return fmt.Errorf("hubvault: invalid value_field: %w", err)
		}
		return nil

	case GeneratorPasswordHash:
		if s.Comment != "" || s.PrivateKeyField != "" || s.PublicKeyField != "" || s.ValueField != "" {
			return errors.New("hubvault: password-hash generator does not accept comment, ssh key fields, or value_field")
		}
		if err := validateEncoding(s.Encoding); err != nil {
			return err
		}
		if err := validateLength(s.Length, minPasswordLength, maxPasswordLength); err != nil {
			return err
		}
		if err := validateBcryptCost(s.BcryptCost); err != nil {
			return err
		}
		pwField := defaultIfEmpty(s.PasswordField, defaultPasswordField)
		hashField := defaultIfEmpty(s.HashField, defaultHashField)
		if err := validateGeneratorKeyName(pwField); err != nil {
			return fmt.Errorf("hubvault: invalid password_field: %w", err)
		}
		if err := validateGeneratorKeyName(hashField); err != nil {
			return fmt.Errorf("hubvault: invalid hash_field: %w", err)
		}
		if pwField == hashField {
			return errors.New("hubvault: password_field and hash_field must be distinct")
		}
		return nil

	default:
		return fmt.Errorf("hubvault: unsupported generator %q", s.Generator)
	}
}

// Generate validates spec and produces cryptographically random secret values
// along with their non-secret metadata projections.
func Generate(spec SecretGeneratorSpec) (GeneratedSecret, error) {
	if err := spec.Validate(); err != nil {
		return GeneratedSecret{}, err
	}

	if len(spec.Keys) > 0 {
		return generateMultiKey(spec.Keys)
	}

	switch spec.Generator {
	case GeneratorSSHEd25519:
		return generateSSHEd25519(spec)
	case GeneratorRandom:
		return generateRandomSecret(spec)
	case GeneratorUUID:
		return generateUUIDSecret(spec)
	case GeneratorPasswordHash:
		return generatePasswordHash(spec)
	default:
		return GeneratedSecret{}, fmt.Errorf("hubvault: unsupported generator %q", spec.Generator)
	}
}

func generateSSHEd25519(spec SecretGeneratorSpec) (GeneratedSecret, error) {
	comment := defaultIfEmpty(spec.Comment, defaultSSHComment)
	privField := defaultIfEmpty(spec.PrivateKeyField, defaultSSHPrivateKeyField)
	pubField := defaultIfEmpty(spec.PublicKeyField, defaultSSHPublicKeyField)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return GeneratedSecret{}, fmt.Errorf("hubvault: generate ed25519 key: %w", err)
	}

	privBlock, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return GeneratedSecret{}, fmt.Errorf("hubvault: marshal openssh private key: %w", err)
	}
	privPEM := string(pem.EncodeToMemory(privBlock))

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return GeneratedSecret{}, fmt.Errorf("hubvault: marshal openssh public key: %w", err)
	}
	pubLine := strings.TrimRight(string(ssh.MarshalAuthorizedKey(sshPub)), "\r\n")
	if comment != "" {
		pubLine += " " + comment
	}
	fingerprint := ssh.FingerprintSHA256(sshPub)

	// Never hash the private key; report key lengths only, plus public key and
	// SSH SHA-256 fingerprint.
	keys := []GeneratedKeyMeta{
		{Key: privField, Length: len(privPEM)},
		{Key: pubField, Length: len(pubLine)},
	}
	sortKeyMeta(keys)

	return GeneratedSecret{
		Values: map[string]string{
			privField: privPEM,
			pubField:  pubLine,
		},
		PublicKey:   pubLine,
		Fingerprint: fingerprint,
		Keys:        keys,
	}, nil
}

func generateRandomSecret(spec SecretGeneratorSpec) (GeneratedSecret, error) {
	enc := defaultIfEmpty(spec.Encoding, encodingBase64URL)
	length := defaultInt(spec.Length, defaultRandomLength)
	valField := defaultIfEmpty(spec.ValueField, defaultValueField)

	val, err := generateRandomString(enc, length)
	if err != nil {
		return GeneratedSecret{}, err
	}

	return GeneratedSecret{
		Values: map[string]string{valField: val},
		Keys: []GeneratedKeyMeta{
			{Key: valField, Length: len(val), SHA256: sha256Hex(val)},
		},
	}, nil
}

func generateUUIDSecret(spec SecretGeneratorSpec) (GeneratedSecret, error) {
	valField := defaultIfEmpty(spec.ValueField, defaultValueField)

	val, err := generateUUIDv4()
	if err != nil {
		return GeneratedSecret{}, err
	}

	return GeneratedSecret{
		Values: map[string]string{valField: val},
		Keys: []GeneratedKeyMeta{
			{Key: valField, Length: len(val), SHA256: sha256Hex(val)},
		},
	}, nil
}

func generatePasswordHash(spec SecretGeneratorSpec) (GeneratedSecret, error) {
	enc := defaultIfEmpty(spec.Encoding, encodingBase64URL)
	length := defaultInt(spec.Length, defaultPasswordLength)
	cost := defaultInt(spec.BcryptCost, defaultBcryptCost)
	pwField := defaultIfEmpty(spec.PasswordField, defaultPasswordField)
	hashField := defaultIfEmpty(spec.HashField, defaultHashField)

	pw, err := generateRandomString(enc, length)
	if err != nil {
		return GeneratedSecret{}, err
	}

	hashBytes, err := bcrypt.GenerateFromPassword([]byte(pw), cost)
	if err != nil {
		return GeneratedSecret{}, fmt.Errorf("hubvault: generate bcrypt hash: %w", err)
	}
	hashStr := string(hashBytes)

	keys := []GeneratedKeyMeta{
		{Key: pwField, Length: len(pw), SHA256: sha256Hex(pw)},
		{Key: hashField, Length: len(hashStr), SHA256: sha256Hex(hashStr), BcryptCost: cost},
	}
	sortKeyMeta(keys)

	return GeneratedSecret{
		Values: map[string]string{
			pwField:   pw,
			hashField: hashStr,
		},
		Keys: keys,
	}, nil
}

func generateMultiKey(specs map[string]KeyGeneratorSpec) (GeneratedSecret, error) {
	names := sortedKeyNames(specs)
	values := make(map[string]string, len(names))
	keys := make([]GeneratedKeyMeta, 0, len(names))

	for _, name := range names {
		ks := specs[name]
		var (
			val string
			err error
		)
		switch ks.Generator {
		case GeneratorRandom:
			enc := defaultIfEmpty(ks.Encoding, encodingBase64URL)
			length := defaultInt(ks.Length, defaultRandomLength)
			val, err = generateRandomString(enc, length)
		case GeneratorUUID:
			val, err = generateUUIDv4()
		default:
			return GeneratedSecret{}, fmt.Errorf("hubvault: multi-key entry does not support generator %q", ks.Generator)
		}
		if err != nil {
			return GeneratedSecret{}, err
		}
		values[name] = val
		keys = append(keys, GeneratedKeyMeta{
			Key:    name,
			Length: len(val),
			SHA256: sha256Hex(val),
		})
	}

	return GeneratedSecret{
		Values: values,
		Keys:   keys,
	}, nil
}

func generateRandomString(encoding string, length int) (string, error) {
	switch encoding {
	case encodingHex:
		buf := make([]byte, (length+1)/2)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("hubvault: read random bytes: %w", err)
		}
		return hex.EncodeToString(buf)[:length], nil

	case encodingBase64:
		buf := make([]byte, (length*6+7)/8)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("hubvault: read random bytes: %w", err)
		}
		return base64.RawStdEncoding.EncodeToString(buf)[:length], nil

	case encodingBase64URL:
		buf := make([]byte, (length*6+7)/8)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("hubvault: read random bytes: %w", err)
		}
		return base64.RawURLEncoding.EncodeToString(buf)[:length], nil

	case encodingAlphanumeric:
		// Rejection sampling eliminates modulo bias: 248 is the largest
		// multiple of 62 <= 256.
		const maxUnbiased = byte(len(alphanumericAlphabet) * (256 / len(alphanumericAlphabet)))
		out := make([]byte, 0, length)
		chunk := make([]byte, length+16)
		for len(out) < length {
			if _, err := rand.Read(chunk); err != nil {
				return "", fmt.Errorf("hubvault: read random bytes: %w", err)
			}
			for _, b := range chunk {
				if b >= maxUnbiased {
					continue
				}
				out = append(out, alphanumericAlphabet[int(b)%len(alphanumericAlphabet)])
				if len(out) == length {
					break
				}
			}
		}
		return string(out), nil

	default:
		return "", fmt.Errorf("hubvault: unsupported encoding %q", encoding)
	}
}

func generateUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("hubvault: read random bytes: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // RFC 4122 version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func validateEncoding(enc string) error {
	switch enc {
	case "", encodingHex, encodingBase64, encodingBase64URL, encodingAlphanumeric:
		return nil
	default:
		return fmt.Errorf("hubvault: unsupported encoding %q", enc)
	}
}

func validateLength(length, minLen, maxLen int) error {
	if length == 0 {
		return nil
	}
	if length < minLen || length > maxLen {
		return fmt.Errorf("hubvault: length %d out of range [%d, %d]", length, minLen, maxLen)
	}
	return nil
}

func validateBcryptCost(cost int) error {
	if cost == 0 {
		return nil
	}
	if cost < minBcryptCost || cost > maxBcryptCost {
		return fmt.Errorf("hubvault: bcrypt_cost %d out of range [%d, %d]", cost, minBcryptCost, maxBcryptCost)
	}
	return nil
}

func validateSSHComment(comment string) error {
	if len(comment) > maxSSHCommentLen {
		return fmt.Errorf("hubvault: comment exceeds %d bytes", maxSSHCommentLen)
	}
	for i := 0; i < len(comment); i++ {
		b := comment[i]
		if b < 0x20 || b > 0x7e {
			return errors.New("hubvault: comment must be single-line printable ASCII")
		}
	}
	return nil
}

func validateGeneratorKeyName(name string) error {
	if name == "" {
		return errors.New("key name is empty")
	}
	if len(name) > maxGeneratorKeyNameLen {
		return fmt.Errorf("key name exceeds %d bytes", maxGeneratorKeyNameLen)
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '.' && b != '_' && b != '-' {
			return fmt.Errorf("key name %q contains invalid character %q", name, b)
		}
	}
	return nil
}

func defaultIfEmpty(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func defaultInt(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

func sortedKeyNames(m map[string]KeyGeneratorSpec) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func sortKeyMeta(keys []GeneratedKeyMeta) {
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Key < keys[j].Key
	})
}

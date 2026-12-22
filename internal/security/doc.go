// Package security is the pure-Go core of Lotan's security-hygiene loop: the
// versioned finding, rotation and CLI schemas with strict size and field
// validators, synchronous zero-echo redaction, native parsers for the ingest
// formats (generic envelope, govulncheck, Trivy, gitleaks, SARIF 2.1.0), the
// deterministic secret-independent fingerprint, and the pure-data Renovate and
// Dependabot correlation policy.
//
// The package performs no I/O: it never touches the database, the network, a
// forge or the bead tracker. Callers (the hub store, SecurityFlow, the CLI)
// feed it bytes and facts and act on the values it returns.
//
// Zero-echo is the package's central invariant. Raw secret values are dropped
// at decode (the gitleaks, Trivy and SARIF decode structs have no field that
// could hold one), every free-text field is scrubbed before a Finding is
// returned, and no error produced here quotes input text.
package security

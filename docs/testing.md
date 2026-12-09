# Testing Policy

## Behavior-driven testing policy

This is the binding test policy for every suite in the repository and for every
persona that plans, writes, or reviews tests.

### Core philosophy

Tests exist to protect observable, meaningful system behavior from regression.
They do not exist to prove that code, files, configuration, or documentation
exist.

**Test behavior, not implementation. Test outcomes, not artifacts. Test
contracts, not structure.**

### Test admission criteria

A new or modified test MUST satisfy all of the following:

1. It protects an identifiable behavioral requirement, supported contract,
   system invariant, or confirmed regression.
2. Its failure represents a realistic defect that would meaningfully affect a
   consumer or the system.
3. It verifies an observable outcome rather than an incidental implementation
   detail.
4. It provides meaningful assurance not already supplied by existing tests or
   native validation mechanisms.
5. It operates at the lowest-cost testing boundary that adequately protects the
   behavior.
6. It provides sufficient long-term value to justify its permanent maintenance
   cost.

### Prohibited testing

Do not write tests that merely:

- assert that documentation, Markdown files, or other static artifacts exist;
- assert that documentation contains specific text, headings, or formatting;
- assert that static JSON, YAML, TOML, or configuration files contain specific
  values;
- assert private implementation details when an observable contract can be
  tested instead.

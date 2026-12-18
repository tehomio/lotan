# Repository archetypes

Generic structural patterns for architecture documents and Miro diagrams. Match
the repository to one pattern, or combine two, and then apply the repository's
`[architecture] guidance`. When guidance conflicts with a pattern here, guidance
wins. These patterns carry no repository names: derive every name from the tree.

Sample `guidance` strings below are for a repository's `.agents/lifecycle.toml`:

```toml
[architecture]
path = "ARCHITECTURE.md"
guidance = "..."
```

## Client/server CLI and hub tools

A command-line client or scheduler that talks to a long-running server or hub.

Emphasize:

- The client/server split: which binary owns which state, and the protocol
  between them (RPC, HTTP, files, sockets).
- External dependencies on harnesses, trackers, forges, and telemetry sinks, and
  which side talks to each.
- Embedded assets and how they ship inside binaries.
- Trust boundaries: where credentials live and what crosses the wire.

Diagram: operator or caller, client binary, server binary, each external
dependency as an edge-labelled box. Put failure policy (fail closed versus warn
and continue, retries, durability) in the document, not on the board.

Sample guidance:
`Client/server architecture: the CLI/scheduler and the hub server, plus their harness, tracker and forge dependencies. Document error-handling strategy in the architecture file, not on the board.`

## Infrastructure and networking repositories

Terraform, Ansible, Nix, or GitOps repositories that describe hosts, networks,
and deployed services.

Emphasize:

- Network topology: segments or VLANs, routing and firewall layers, ingress and
  egress paths, name resolution.
- Host and cluster boundaries: which machines or clusters exist, what role each
  plays, and how they are provisioned.
- Deployed applications and services, grouped by the host or cluster that runs
  them.
- The state and secret boundaries: where state files and secrets live, and which
  tool reads them.

Diagram: layered view from the outside in (internet or upstream, edge, network
segments, hosts or clusters, services). Do not list every host; show roles and
counts only if they are stable.

Sample guidance:
`Infrastructure repository: show network segments and routing layers first, then hosts and clusters, then deployed services grouped by host. Name the tool that owns each layer.`

## Modular monoliths with sub-runtimes

One core application organized as internal modules, plus secondary runtimes such
as a JVM sidecar, plugin packs, or embedded interpreters.

Emphasize:

- The monolith as one container, with its modules inside and the allowed
  dependency direction between modules called out explicitly.
- Each sub-runtime: what launches it, how it communicates with the core, and
  what it may and may not access.
- The module-boundary rules that keep the monolith modular, and where they are
  enforced.

Diagram: the monolith as a single top-level block with modules inside and
labelled dependency arrows. Draw a sub-runtime on the board only when it
clarifies an external boundary; otherwise document it in the architecture file
alone. This is an architectural judgment: prefer the smaller diagram.

Sample guidance:
`Modular monolith with sub-runtimes: draw the monolith as one container with its modules and dependency directions. Document sub-runtimes in the architecture file; add them to the diagram only when they cross an external boundary.`

## Choosing and combining

- A repository with a CLI, a server, and deploy manifests combines the first and
  second patterns: document the software architecture first, and the deployment
  topology as a container-level section.
- If no pattern fits, use the five-section blueprint in the
  [writing standard](./writing-standard.md) directly and say in the report that no
  archetype matched.

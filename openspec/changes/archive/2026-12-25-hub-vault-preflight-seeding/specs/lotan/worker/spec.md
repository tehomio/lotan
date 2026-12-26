## ADDED Requirements

### Requirement: Lease-bound run-directory Vault probe IPC for sandboxed worker panes

For hub-leased runs (`$LOTAN_HUB_LEASE`), the worker `StateRunDir` SHALL carry atomic `0600` IPC files (`vault-probe-req-<id>.json` / `vault-probe-resp-<id>.json`, max 16 KiB) bridged by host `lotan loop` over `HubService.Connect` without exposing `lotan-server`, hub tokens, or Vault seed tokens to sandboxes. The host relay SHALL verify `lease_id` matches the directory's held lease, stamp `fencing_token`, and clean up leftover files via `RemoveRunVaultFiles`.

#### Scenario: Sandboxed worker probes Vault via run-dir IPC without network access to `lotan-server`

- **WHEN** a hub-leased worker running inside an isolated OS sandbox invokes `lotan vault probe`
- **THEN** it writes `vault-probe-req-<id>.json` atomically into its own `StateRunDir`, the host `lotan loop` claims it, stamps the lease's `fencing_token`, relays `VaultProbeRequest` over `Connect`, writes `vault-probe-resp-<id>.json` atomically, and both files are removed after delivery (or cleaned up on run archival)
- **AND** a request whose `lease_id` does not match the run directory's held lease is refused by the host without contacting `lotan-server`

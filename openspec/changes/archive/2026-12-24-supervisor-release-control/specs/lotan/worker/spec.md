## ADDED Requirements

### Requirement: Hosts follow the hub-approved version safely

A host that follows the hub SHALL finish running work before it updates, SHALL download and verify the named release itself and SHALL restart its supervisor after its workers. It SHALL accept an older version only as a rollback to one of its own snapshots. It SHALL write only host settings on its built-in list, with mode `0600`, after an upgrade and before a downgrade that would refuse them.

#### Scenario: Settings follow the binary in both directions

- **WHEN** the hub approves a version with a setting the old version refuses, and later rolls it back
- **THEN** the host writes the setting only after the new binary runs, and removes it before the old one is restored

#### Scenario: An unknown setting or version is refused

- **WHEN** the hub names a setting that is not on the list, or an older version that is not a rollback snapshot
- **THEN** the host changes nothing and reports the refusal

### Requirement: Asset updates wait for the repository's workers

The hub SHALL merge a repository's asset pull request only when it changes asset paths alone, its checks are green and every live worker of that repository runs the matching version. Beads of a repository with a declared minimum version SHALL go only to workers at that version.

#### Scenario: An old worker holds back its repository's assets

- **WHEN** the asset pull request of `tehomio/zaphon` is green and its live worker still runs the old version
- **THEN** the hub does not merge it until that worker reports the new version

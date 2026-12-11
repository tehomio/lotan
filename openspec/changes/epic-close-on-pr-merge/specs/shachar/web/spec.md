# shachar/web Specification Delta

## MODIFIED Requirements

### Requirement: Mode and drain progress

The console and Hub dashboard SHALL show the admission mode and each drain entry's progress and active `closeout` status from the same measurement as `shachar drain status`; new protobuf `DrainView` fields SHALL use only 32-bit integers and strings. While `closeout` is active, `done` SHALL be `false`, `Closed & drains` SHALL keep the row active (highlighting `release-failed`) with stage and links, and `Overview` SHALL count it in `active drains`.

#### Scenario: Drain mode

- **WHEN** two drain entries are active
- **THEN** `/api/board` carries the admission mode `drains` and two `drains` entries in rank order, each with its id, kind, rank, ceiling and the progress counts `shachar drain status` reports for it

#### Scenario: Drain mode with active closeout

- **WHEN** epic drain E has all children closed and is in closeout stage `awaiting-release` (or `release-failed`)
- **THEN** `/api/board` and Hub `BoardView` emit E with `done: false` and `closeout` populated, `ClosedDrains` renders the closeout stage and links without the `done` class, and `Overview` counts E in `active drains`

#### Scenario: Domain mode

- **WHEN** no drain entry is active
- **THEN** `/api/board` carries the admission mode `drains` (never `domain`) and an empty `drains` list, and shows no backlog counts

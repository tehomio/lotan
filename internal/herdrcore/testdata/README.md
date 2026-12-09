# herdrcore testdata

Every `.json`, `.stderr` and `.exit` file here was captured from `hc 0.1.20`
(`hc --version` printed `hc 0.1.20`) on the scheduler host, by read-only
commands only. No mutating hc command (`run`, `label`, `kill`, `rm`, `send`)
and no `herdr-app` command was run to record them.

| file | command | notes |
| --- | --- | --- |
| `server_status.json` | `hc server status --json` | verbatim |
| `ls.json` | `hc ls --json` | trimmed to three entries with `jq -c '{hidden_finished, terminals: [...]}'`; the fields of each entry are verbatim. No entry carries labels: `hc ls --json` never prints them. |
| `ls_all.json` | `hc ls --all --json` | trimmed the same way to one live and one finished entry |
| `get_live.json` | `hc get --json -- t2` | verbatim |
| `get_finished.json` | `hc get --json -- t1p` | verbatim |
| `get_not_found.stderr`, `get_not_found.exit` | `hc get --json -- tzz999` | stdout was empty; `hc read` and `hc send` print the same reply for a gone terminal |
| `ls_usage.stderr`, `ls_usage.exit` | `hc ls --json --label nolabel` | a usage error |

Captured with `cmd >file.json`, `cmd 2>file.stderr; echo $? >file.exit`.

The herdr-app no-window replies are not copied here: the tests read them
from `../herdrapp/testdata`, where they were measured.

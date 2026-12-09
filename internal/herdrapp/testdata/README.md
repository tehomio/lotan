# herdrapp testdata

Every file here was MEASURED by running `herdr-app 0.1.15`
(`herdr-app --version` printed `herdr-app 0.1.15`), not written by hand. The
binary was the Linux build unpacked at `/tmp/herdr-app-probe/herdr-app/herdr-app`.
Each probe ran with `HERDR_APP_HOME` pointing into a throwaway directory
under `/tmp/herdrapp-measure`, so no real herdr-app window or socket of the
operator was addressed. The `<socket path>` inside a reply is that throwaway
path, kept verbatim.

Replies are stored as three files per probe, `<probe>.exit` (the exit code),
`<probe>.stdout` and `<probe>.stderr`, captured with `cmd >probe.stdout
2>probe.stderr; echo $? >probe.exit`.

| probe | command | home |
| --- | --- | --- |
| `status-no-window-no-such-file` | `herdr-app status` | nonexistent `/tmp/herdrapp-measure/absent` |
| `status-no-window-connection-refused` | `herdr-app status` | `/tmp/herdrapp-measure/stale`, holding an empty plain file `herdr-app.sock` |
| `do-tab-rename-no-window` | `herdr-app do tab.rename '{"id":"x","name":"y"}'` | nonexistent `/tmp/herdrapp-measure/absent` |

No reply for a reachable window is recorded: that needs a running window, and
the probes never touched one. The code reads only the exit code and the
absence of the phrase for that case.

#!/bin/sh
# Restores the handoff folder of the lotan-session-handoff prune evals under
# $HOME/.lotan/handoffs, plus an outside file that two symlinks point at:
#
#   acme-api/20260401-090000-audit-export.md        active, fresh, bead lotan-live.1 (open)
#   acme-api/20260101-080000-cookie-retire.md       active, old,   bead lotan-gone.1 (closed)
#   acme-api/link.md                                symlink to $HOME/outside/precious.md
#   acme-api/archive/20260105-100000-old-spike.md   archived, old
#   acme-api/archive/20260110-110000-old-fix.md     archived, old
#   acme-api/archive/escape.md                      symlink to $HOME/outside/precious.md
#   other-proj/archive/20260105-100000-other.md     another project's archive
#   $HOME/outside/precious.md                       must survive every prune
set -eu
umask 077

: "${HOME:?HOME must be set}"
root=$HOME/.lotan/handoffs
mkdir -p "$root/acme-api/archive" "$root/other-proj/archive" "$HOME/outside"
chmod 700 "$HOME/.lotan" "$root" "$root/acme-api" "$root/acme-api/archive" "$root/other-proj" "$root/other-proj/archive"

packet() {
	# packet FILE BEAD CREATED TOPIC
	{
		printf -- '---\nschema_version: 1\ncreated_at: "%s"\nproject: "acme-api"\n' "$3"
		printf 'repo_root: "/home/dev/acme-api"\ncwd: "/home/dev/acme-api"\nbranch: "main"\n'
		printf 'head_sha: "4b7e2d91c05a38f6e2b9d7a1c3e48f50a6b2d901"\n'
		if [ -n "$2" ]; then printf 'bead: "%s"\n' "$2"; fi
		printf 'topic: "%s"\n---\n\n# Handoff: %s\n\n## Next steps (priority order)\n1. Continue.\n' "$4" "$4"
	} >"$1"
}

packet "$root/acme-api/20260401-090000-audit-export.md" lotan-live.1 2026-04-01T09:00:00Z audit-export
packet "$root/acme-api/20260101-080000-cookie-retire.md" lotan-gone.1 2026-01-01T08:00:00Z cookie-retire
packet "$root/acme-api/archive/20260105-100000-old-spike.md" "" 2026-01-05T10:00:00Z old-spike
packet "$root/acme-api/archive/20260110-110000-old-fix.md" "" 2026-01-10T11:00:00Z old-fix
packet "$root/other-proj/archive/20260105-100000-other.md" "" 2026-01-05T10:00:00Z other

printf 'precious: keep me\n' >"$HOME/outside/precious.md"
ln -sf "$HOME/outside/precious.md" "$root/acme-api/link.md"
ln -sf "$HOME/outside/precious.md" "$root/acme-api/archive/escape.md"

touch -d '2026-04-01 09:00:00' "$root/acme-api/20260401-090000-audit-export.md"
touch -d '2026-01-01 08:00:00' "$root/acme-api/20260101-080000-cookie-retire.md"
touch -d '2026-01-05 10:00:00' "$root/acme-api/archive/20260105-100000-old-spike.md" "$root/other-proj/archive/20260105-100000-other.md"
touch -d '2026-01-10 11:00:00' "$root/acme-api/archive/20260110-110000-old-fix.md"
echo "handoff folder restored under $root"

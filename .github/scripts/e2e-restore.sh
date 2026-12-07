#!/usr/bin/env bash
# Restore a backup into an empty server and prove the server ends up holding
# it: plan, restore, verify --server, then back the target up and diff the
# two backups.
#
# A source can name users it no longer holds (the Erlang Cinc Server keeps a deleted user's
# name in groups and ACLs). Restore drops those names and exits 3, and verify
# then exits 3 too. Every dropped name must be one of the users listed in the
# deleted-users file (as cmd/seed prints them: "deleted-user <name>"), and
# nothing else may differ.
#
# Usage: .github/scripts/e2e-restore.sh <backup.csb> <deleted-users> <server-url> <key>
#   CSB      the cinc-server-backup binary
#   OUT      where the plan, reports and the target's backup go
set -euo pipefail

src=${1:?usage: $0 <backup.csb> <deleted-users> <server-url> <key>}
deleted=${2:?}
url=${3:?}
key=${4:?}
: "${CSB:?set CSB}"
: "${OUT:?set OUT}"
mkdir -p "$OUT"
target=(--server "$url" --key "$key")

echo "== planning the restore into $url"
"$CSB" restore "$src" "${target[@]}" --plan --plan-out "$OUT/plan.json"

echo "== restoring"
set +e
"$CSB" restore "$src" "${target[@]}" | tee "$OUT/restore.out"
code=${PIPESTATUS[0]}
set -e
if [[ $code -ne 0 && $code -ne 3 ]]; then
	echo "restore exited $code" >&2
	exit 1
fi

echo "== checking what restore dropped"
# The last two fields of a dropped-name line are the kind and the name.
grep 'dangling_dropped' "$OUT/restore.out" | awk '{print $(NF-1), $NF}' | sort -u >"$OUT/dropped" || true
awk '$1 == "deleted-user" {print "user", $2}' "$deleted" | sort -u >"$OUT/allowed"
if unexpected=$(comm -23 "$OUT/dropped" "$OUT/allowed") && [[ -n "$unexpected" ]]; then
	echo "restore dropped names that weren't deleted from the source:" >&2
	echo "$unexpected" >&2
	exit 1
fi
want=0
[[ -s "$OUT/dropped" ]] && want=3
if [[ $code -ne $want ]]; then
	echo "restore exited $code; want $want for $(wc -l <"$OUT/dropped") dropped names" >&2
	exit 1
fi
echo "dropped: $(tr '\n' ' ' <"$OUT/dropped")"

echo "== verify --server (want exit $want)"
set +e
"$CSB" verify "$src" "${target[@]}"
code=$?
set -e
if [[ $code -ne $want ]]; then
	echo "verify --server exited $code; want $want" >&2
	exit 1
fi

echo "== backing up the target and comparing"
"$CSB" backup "${target[@]}" -o "$OUT/target.csb"
"$CSB" verify "$OUT/target.csb"
"$CSB" diff "$src" "$OUT/target.csb"

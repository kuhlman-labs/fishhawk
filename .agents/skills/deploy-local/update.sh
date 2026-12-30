#!/usr/bin/env bash
# update.sh: the checks, backup and prebuild of UPDATE.md, which is the
# procedure. It never moves the checkout, restarts or migrates anything.
#
#   update.sh check
#   update.sh changes <commit>
#   update.sh backup
#   update.sh prebuild <commit>
#   update.sh verify <commit>
set -euo pipefail

die() { echo "STOP: $*" >&2; exit 1; }

here=$(cd "$(dirname "$0")" && pwd -P)
top=$(git -C "$here" rev-parse --show-toplevel)
for d in . "$here"; do
  said=$("$top/scripts/is-run-agent" "$d" 2>&1) && [ "$said" = operator ] || die "the guard did not print operator"
done
[ "$(git -C "$top" rev-parse --path-format=absolute --git-common-dir)" = "$top/.git" ] || die "run this from the main checkout"
cd "$top"

quiet_host() {
  local live rc=0
  live=$(pgrep -fl '[f]ishhawk-runner[^ /]*( |$)|[v]erify-change( |$)|(^|[ /])[t]est verify( |$)') || rc=$?
  [ "$rc" -le 1 ] || die "the processes could not be listed"
  [ -z "$live" ] || die "a runner or a verify is live"
}
# setting <name>: prints one value as scripts/dev will see it: loaded by zsh, .env
# over the shell, any failing line fatal. Nothing else leaves .env, not even an
# error text.
setting() {
  # shellcheck disable=SC2016
  zsh -f -c 'exec 3>&1 >/dev/null 2>&1
    set -euo pipefail
    if [[ -f .env ]]; then set -a; source ./.env; set +a; fi
    print -rn -u3 -- "${(P)1-}"' setting "$1" || die ".env could not be loaded"
}
address() {
  local a port
  a=$(setting FISHHAWKD_ADDR) || exit 1 # bash drops -e in $(...)
  port=${a##*:}
  [ "$port" != "$a" ] && [ -n "$port" ] || port=8080
  [[ "$port" =~ ^[0-9]{1,5}$ ]] || die "FISHHAWKD_ADDR has no usable port"
  printf 'http://localhost:%s' "$port"
}
# own_database: the server's database must be the one in the container that
# backup and verify read. One plain URL form only, with its port, because pgx
# would take a missing one from PGPORT. No part of it is printed.
own_database() {
  local url name ports
  url=$(setting FISHHAWKD_DATABASE_URL) || exit 1
  # Docker resolves DOCKER_CONTEXT and DOCKER_HOST; stay on that one socket.
  DOCKER_HOST=$(docker context inspect --format '{{.Endpoints.docker.Host}}') && [[ "$DOCKER_HOST" == unix://* ]] || die "docker does not use a local socket"
  export DOCKER_HOST
  unset DOCKER_CONTEXT
  name=$(docker exec fishhawk-postgres printenv POSTGRES_DB) && ports=$(docker port fishhawk-postgres 5432/tcp) || die "the database container is not running"
  FISHHAWKD_DATABASE_URL=$url DBNAME=$name PORTS=$ports python3 -I -c '
import os, re, sys
m = re.fullmatch(
    r"postgres(?:ql)?://[A-Za-z0-9._~%!$&()*+,;=:-]*@(localhost|127\.0\.0\.1|\[::1\]):([0-9]{1,5})/"
    + re.escape(os.environ["DBNAME"]) + r"(?:\?sslmode=[a-z-]+)?",
    os.environ["FISHHAWKD_DATABASE_URL"])
published = os.environ["PORTS"].split()
def open_on(*addresses):
    return any(a + ":" + m.group(2) in published for a in addresses)
v4 = m and open_on("0.0.0.0", "127.0.0.1")
v6 = m and open_on("[::]", "[::1]")
ok = m and {"localhost": v4 and v6, "127.0.0.1": v4, "[::1]": v6}[m.group(1)]
sys.exit(0 if ok else 1)
' || die "the server does not use the database of the container fishhawk-postgres; this procedure does not cover that"
}
# build <args>: go build in the environment that scripts/dev builds in, .env over
# the shell. Only the output of go is shown.
build() {
  # shellcheck disable=SC2016
  zsh -f -c 'exec 3>&1 4>&2 >/dev/null 2>&1
    set -euo pipefail
    if [[ -f "$1" ]]; then set -a; source "$1"; set +a; fi
    shift
    exec nice -n 10 go build -trimpath "$@" >&3 2>&4' build "$top/.env" "$@"
}
# commit <sha>: only a full one, because a name such as origin/main can move
# between two steps.
commit() {
  [[ "${1:-}" =~ ^[0-9a-f]{40}$ ]] && git rev-parse --verify --quiet "$1^{commit}" || die "a full commit is needed, and it must exist here"
}
running() {
  local url sha
  url=$(address) || exit 1
  sha=$(curl -sf --max-time 10 "$url/healthz" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["git_sha"])' 2>/dev/null) || die "the server's version could not be read"
  [[ "$sha" =~ ^[0-9a-f]{7,40}(-dirty)?$ ]] || die "the server's version is not a commit"
  printf '%s' "$sha"
}
applied() {
  # shellcheck disable=SC2016
  docker exec fishhawk-postgres sh -c 'exec psql -X -At -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "SELECT version, dirty FROM schema_migrations"' || die "the applied migration could not be read"
}
migrations() { git ls-tree --name-only "$1" backend/internal/postgres/migrations/ | grep '\.up\.sql$'; }
case "${1:-}" in
check)
  [ "$(git branch --show-current)" = main ] || die "the checkout is not on main"
  tree=$(git status --porcelain) && [ -z "$tree" ] || die "the checkout is not clean"
  quiet_host
  url=$(address)
  curl -sf --max-time 10 "$url/v0/restart-blockers" | python3 -I -c '
import collections, json, sys
try:
    d = json.load(sys.stdin)
    if not isinstance(d["items"], list):
        raise ValueError
    reasons = collections.Counter(i["reason"] for i in d["items"])
    complete = d.get("truncated") is False
except Exception:
    sys.exit("STOP: the restart blockers could not be read")
if reasons or not complete:
    sys.exit("STOP: restart blockers: %s%s" % (dict(reasons), "" if complete else " (list incomplete)"))
' || exit 1
  if [ "$(setting FISHHAWK_DEV_HOST_DISPATCH)" = 0 ]; then dispatcher="stays off"; else dispatcher="will start, without any pause"; fi
  echo "CHECK OK"
  echo "host dispatcher: $dispatcher"
  echo "not seen: an agent review that runs inside fishhawkd and would be started again after the restart, and anyone waiting for an answer from the stack"
  ;;
changes)
  to=$(commit "${2:-}")
  git merge-base --is-ancestor HEAD "$to" || die "the commit is not ahead of this checkout"
  git merge-base --is-ancestor "$to" origin/main || die "the commit is not on origin/main"
  # From what runs, not from the checkout: a refused reload leaves them apart.
  from=$(running)
  [[ "$from" != *-dirty ]] || die "the running server was built with uncommitted changes ($from); ask the user"
  git merge-base --is-ancestor "$from" "$to" 2>/dev/null || die "the running server's commit $from is not an ancestor of the commit"
  own_database
  at=$(applied)
  [[ "$at" =~ ^[0-9]+\|f$ ]] || die "the database's migration state is not clean: $at"
  all=$(migrations "$to")
  printf '%s\n' "$all" | grep -E "/0*${at%|f}_[^/]*\$" >/dev/null || die "the database is at migration ${at%|f}, which this commit does not have; the new server would not start"
  echo "from $from to $(git rev-parse --short "$to"), database at migration ${at%|f}"
  echo "migrations:"
  printf '%s\n' "$all" | while IFS= read -r file; do
    n=${file##*/}
    n=${n%%_*}
    [ "$((10#$n))" -le "${at%|f}" ] || echo "$file"
  done
  echo "authorization (a hint: a handler elsewhere can change who may do what, so an empty list is not a no):"
  files=$(git diff --name-only "$from" "$to" -- backend/cmd/fishhawkd/token.go backend/internal/apitoken \
    backend/internal/tokenmigrate backend/internal/server/middleware.go backend/internal/server/mcpscopes.go)
  printf '%s\n' "$files" | grep -vE '_test\.go$|\.md$' || true
  ;;
backup)
  own_database
  at=$(applied)
  umask 077
  dir=${XDG_STATE_HOME:-$HOME/.local/state}/fishhawk/backups
  mkdir -p "$dir"
  started=$(date '+%Y-%m-%d %H:%M:%S %z')
  file=$(mktemp "$dir/$(date +%Y%m%dT%H%M%S)-$(git rev-parse --short HEAD)-XXXXXX")
  # shellcheck disable=SC2016
  docker exec fishhawk-postgres sh -c 'exec pg_dump -Fc -U "$POSTGRES_USER" "$POSTGRES_DB"' >"$file" || die "the dump failed; $file is incomplete"
  entries=$(docker exec -i fishhawk-postgres pg_restore --list <"$file" | grep -cv '^;') || die "the dump cannot be listed: $file"
  [ "$entries" -gt 0 ] || die "the dump is empty: $file"
  echo "BACKUP OK: started $started, finished $(date '+%H:%M:%S'), $entries entries, $(wc -c <"$file" | tr -d ' ') bytes, $file"
  if [[ "$at" =~ ^[0-9]+\|f$ ]]; then
    echo "database at migration ${at%|f}"
  else
    echo "applied migration UNKNOWN: a migration failed or the state cannot be read (${at//$'\n'/ }); do not update, ask the user"
  fi
  echo "something written after the start may be missing from it"
  ;;
prebuild)
  to=$(commit "${2:-}")
  quiet_host
  tmp=$(mktemp -d)
  trap 'git worktree remove --force "$tmp/tree" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
  git worktree add -q --detach "$tmp/tree" "$to"
  cd "$tmp/tree"
  for x in fishhawkd:backend fishhawk-mcp:backend fishhawk-mcp-shim:backend fishhawk-runner:runner fishhawk:cli; do
    n=${x%%:*}
    flags=$(scripts/release-ldflags "$n" dev "$(git rev-parse --short HEAD)") && [ -n "$flags" ] || die "no version stamp for $n"
    build -ldflags "$flags" \
      -o "$tmp/out/$n" "./${x##*:}/cmd/$n/" || die "$n does not build at $to"
    echo "built $n"
  done
  cd "$top"
  echo "PREBUILD OK: $to"
  ;;
verify)
  to=$(commit "${2:-}")
  from=$(running)
  [[ "$to" == "$from"* ]] || die "the server runs $from, not $to"
  own_database
  want=$(migrations "$to" | sed 's|.*/0*||; s|_.*||' | sort -n | tail -n 1)
  have=$(applied)
  [ -n "$want" ] && [ "$have" = "$want|f" ] || die "the database is at migration $have, the commit's newest is $want"
  echo "VERIFY OK: $from, migration $want"
  ;;
*) die "usage: update.sh check | changes <commit> | backup | prebuild <commit> | verify <commit>" ;;
esac

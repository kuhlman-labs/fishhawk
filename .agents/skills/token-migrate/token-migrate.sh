#!/usr/bin/env bash
# token-migrate.sh: run `fishhawkd token migrate` against the local stack
# without showing a credential. SKILL.md beside this file is the procedure.
#
#   token-migrate.sh dry-run [--for <commit>] [--bin <fishhawkd>]
#   token-migrate.sh show <record-dir>
#   token-migrate.sh apply <record-dir>
#
# The full output names token subjects and ids, so it goes to an owner-only
# record directory. `apply` writes only the promotions that record lists.
{ set +x; } 2>/dev/null # a trace would print the database URL
set -euo pipefail
umask 077
export LC_ALL=C
# pgx fills what a URL leaves out from PG* variables.
for v in ${!PG@}; do unset "$v"; done

die() { echo "token-migrate: $*" >&2; exit 1; }

here=$(cd "$(dirname "$0")" && pwd -P)
top=$(git -C "$here" rev-parse --show-toplevel)
is_operator() {
  local said
  said=$("$top/scripts/is-run-agent" "$1" 2>&1) && [ "$said" = operator ]
}
is_operator . || die "stopped: the guard did not print operator for this directory"
is_operator "$here" || die "stopped: the guard did not print operator for this checkout"

# The files that decide which tokens are promoted, and to what.
# TestTokenMigrateRuleFiles (backend/cmd/fishhawkd) fails when they change.
RULES="backend/cmd/fishhawkd/token.go
backend/internal/tokenmigrate/tokenmigrate.go
backend/internal/hostdispatcher/subject.go
backend/internal/watchseat/watchseat.go"

common=$(git -C "$here" rev-parse --path-format=absolute --git-common-dir)
main=${common%/.git}

# check_bin <path>: prints the physical path of an allowed binary. The binary
# receives the database URL, so only <checkout>/bin/fishhawkd of the main
# checkout or of a worktree registered to it is allowed, and no run agent's tree
# or preview worktree (.fishhawk/), whose code nobody has reviewed yet.
check_bin() {
  local bindir root
  [ -f "$1" ] && [ -x "$1" ] || die "no fishhawkd at the given path"
  bindir=$(cd "$(dirname "$1")" && pwd -P)
  root=${bindir%/bin}
  [ ! -L "$1" ] && [ "$(basename "$1")" = fishhawkd ] && [ "$bindir" = "$root/bin" ] &&
    git -C "$main" worktree list --porcelain | grep -Fx "worktree $root" >/dev/null &&
    [[ "$root/" != */.fishhawk/* ]] && is_operator "$root" ||
    die "refused: --bin must be bin/fishhawkd of the main checkout or of one of its worktrees"
  printf '%s\n' "$bindir/fishhawkd"
}

# .env is shell code. It runs in a subshell, so it cannot change a variable of
# this script, and only the one value comes back. Its own output is dropped.
load_url() {
  [ -f "$main/.env" ] || die "no .env in $main; run this from the operator's main checkout"
  url=$(
    set +eu
    exec 3>&1 >/dev/null 2>&1
    FISHHAWKD_DATABASE_URL=
    # shellcheck disable=SC1091
    . "$main/.env" || exit 1
    printf '%s' "$FISHHAWKD_DATABASE_URL" >&3
  ) || die ".env could not be loaded"
  [ -n "$url" ] || die ".env does not set FISHHAWKD_DATABASE_URL"
  local published addrs dbname dbuser listeners l said rc=0
  # Docker itself resolves DOCKER_CONTEXT and DOCKER_HOST. Every later call then
  # goes to exactly this socket.
  DOCKER_HOST=$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null) &&
    [[ "$DOCKER_HOST" == unix://* ]] || die "refused: docker does not use a local socket"
  export DOCKER_HOST
  unset DOCKER_CONTEXT
  published=$(docker port fishhawk-postgres 5432/tcp 2>/dev/null) || published=
  [ -n "$published" ] || die "the local fishhawk-postgres container is not running"
  dbname=$(docker exec fishhawk-postgres printenv POSTGRES_DB 2>/dev/null) || die "the container's database name could not be read"
  # The superuser that the container created sees every token. run checks that.
  dbuser=$(docker exec fishhawk-postgres printenv POSTGRES_USER 2>/dev/null) || die "the container's database user could not be read"
  # The reason never quotes the URL.
  port=$(FISHHAWKD_DATABASE_URL=$url PUBLISHED=$published DBNAME=$dbname DBUSER=$dbuser python3 -I -c '
import os, re, sys
# One plain form only, so that pgx cannot read the URL differently.
m = re.fullmatch(
    r"postgres(?:ql)?://" + re.escape(os.environ["DBUSER"])
    + r"(?::[A-Za-z0-9._~%!$&()*+,;=:-]*)?@(localhost|127\.0\.0\.1|\[::1\])(?::([0-9]{1,5}))?/"
    + re.escape(os.environ["DBNAME"]) + r"(?:\?sslmode=[a-z-]+)?",
    os.environ["FISHHAWKD_DATABASE_URL"])
if not m:
    sys.exit(1)
port = m.group(2) or "5432"
published = os.environ["PUBLISHED"].split()
v4, v6 = (any(a + ":" + port in published for a in p) for p in (("0.0.0.0", "127.0.0.1"), ("[::]", "[::1]")))
if not {"localhost": v4 and v6, "127.0.0.1": v4, "[::1]": v6}[m.group(1)]:
    sys.exit(1)
print(port)
') || die "refused: the configured database is not the local fishhawk-postgres database, or its user is not that container's own; with localhost the container must publish the port on IPv4 and IPv6, otherwise use 127.0.0.1"
  # Another process, such as a tunnel, can listen on the loopback address of the
  # same port and would receive the connection.
  command -v lsof >/dev/null 2>&1 || die "lsof is needed to check who listens on the database port"
  addrs=$(printf '%s\n' "$published" | sed 's/^0\.0\.0\.0:/*:/; s/^\[::\]:/*:/')
  said=$(lsof -w -nP -iTCP:"$port" -sTCP:LISTEN -Fn 2>&1) || rc=$?
  listeners=$(printf '%s\n' "$said" | sed -n 's/^n//p' | sort -u)
  # lsof exits 1 without output when it sees no listener. That is normal for a
  # user on Linux; on macOS it always shows Docker's own.
  { [ "$rc" -eq 0 ] && [ -n "$listeners" ]; } || { [ "$rc" -eq 1 ] && [ -z "$said" ] && [ "$(uname -s)" != Darwin ]; } ||
    die "refused: who listens on the database port could not be read"
  while IFS= read -r l; do
    [ -z "$l" ] || printf '%s\n' "$addrs" | grep -Fx -- "$l" >/dev/null ||
      die "refused: another process also listens on the database port"
  done <<<"$listeners"
}

# run <log> <true|false> [--apply]: the output goes to the record, never to the
# terminal. It counts only if every line is one the command is known to print
# and the one done line, the last, adds up and counts the listed migrations.
SUBJECT='subject="([^"\\]|\\.)*" id=[0-9a-f-]{36}'
KNOWN="^(fishhawkd token migrate: dry-run \\(pass --apply to write\\)\
|mode=(dry-run|apply) operator-default-scopes=\\[[a-z: -]+\\]\
|skip  $SUBJECT \\((has non-default scope|host-dispatcher profile|watch seat profile)\\)\
|migrate $SUBJECT add=\\[[a-z: -]+\\]\
|fishhawkd token migrate: done dry_run=(true|false) scanned=[0-9]+ migrated=[0-9]+ skipped=[0-9]+)\$"
run() {
  local log=$1 dry=$2
  shift 2
  # row_security=off: PostgreSQL then refuses a role that cannot see every token,
  # instead of showing it a shorter list.
  PGOPTIONS="-c row_security=off" FISHHAWKD_DATABASE_URL=$url "$dir/fishhawkd" token migrate "$@" >"$log" 2>&1 && valid "$log" "$dry"
}
valid() {
  local log=$1 mode=apply last
  [ "$2" = false ] || mode='dry-run'
  last=$(tail -n 1 "$log") && [ "$(grep -cvE "$KNOWN" "$log")" -eq 0 ] &&
    [ "$(count '^mode=' "$log")" -eq 1 ] && [ "$(count "^mode=$mode " "$log")" -eq 1 ] &&
    [ "$(count '^fishhawkd token migrate: done ' "$log")" -eq 1 ] &&
    [[ "$last" =~ done\ dry_run=$2\ scanned=([0-9]+)\ migrated=([0-9]+)\ skipped=([0-9]+)$ ]] &&
    [ "${BASH_REMATCH[1]}" -eq $((10#${BASH_REMATCH[2]} + 10#${BASH_REMATCH[3]})) ] &&
    [ "$(count '^migrate ' "$log")" -eq "${BASH_REMATCH[2]}" ] &&
    [ "$(count '^skip ' "$log")" -le "${BASH_REMATCH[3]}" ]
}
done_line() { grep '^fishhawkd token migrate: done dry_run=' "$1"; }
# Sorted, because tokens of the same instant have no fixed order.
migrations() { { grep '^migrate ' "$1" || true; } | sort; }
count() { grep -c "$1" "$2" || true; }

base=${XDG_STATE_HOME:-$HOME/.local/state}/fishhawk/token-migrate
# open_record <dir>: accepts only a complete record made by a dry run here.
open_record() {
  [ -n "$1" ] || die "a record directory is needed"
  [ -d "$1" ] && [ ! -L "$1" ] && dir=$(cd "$1" && pwd -P) &&
    [ "$(dirname "$dir")" = "$(cd "$base" 2>/dev/null && pwd -P)" ] &&
    [ -z "$(find "$dir" -type l)" ] && [ -f "$dir/rules" ] && valid "$dir/dry-run.log" true ||
    die "not a complete dry-run record"
}

mode=${1:-}
[ $# -gt 0 ] && shift
case "$mode" in
dry-run)
  target=origin/main
  bin=$main/bin/fishhawkd
  while [ $# -gt 0 ]; do
    [ $# -ge 2 ] || die "$1 needs a value"
    case "$1" in
    --for) target=$2 ;;
    --bin) bin=$2 ;;
    *) die "unknown option $1" ;;
    esac
    shift 2
  done
  source=$(check_bin "$bin")
  target=$(git -C "$top" rev-parse --verify --quiet "$target^{commit}") || die "unknown commit for --for"
  load_url
  mkdir -p "$base"
  dir=$(mktemp -d "$base/$(date +%Y%m%dT%H%M%S)-XXXXXX")
  # Everything below runs this private copy, so a rebuild cannot swap it.
  cp "$source" "$dir/fishhawkd" && chmod 700 "$dir/fishhawkd"
  git hash-object --no-filters "$dir/fishhawkd" >"$dir/hash"
  version=$("$dir/fishhawkd" version)
  sha=$(printf '%s\n' "$version" | sed -n 's/.*(\([0-9a-f]\{7,40\}\)).*/\1/p')
  rules=unknown
  if [ -n "$sha" ] && git -C "$top" cat-file -e "$sha^{commit}" 2>/dev/null; then
    # shellcheck disable=SC2086
    if git -C "$top" diff --quiet "$sha" "$target" -- $RULES; then
      rules=same
    else
      rules=different
    fi
  fi
  run "$dir/dry-run.log" true || die "the dry run failed, or the build is older than this script and prints another format; the output is in $dir/dry-run.log"
  printf '%s\n' "$rules" >"$dir/rules"
  echo "build:   $version from $source"
  echo "rules:   $rules (compared with $(git -C "$top" rev-parse --short "$target"))"
  done_line "$dir/dry-run.log"
  echo "skipped: $(count '(has non-default scope)$' "$dir/dry-run.log") with a non-default scope," \
    "$(count '(host-dispatcher profile)$' "$dir/dry-run.log") host dispatcher," \
    "$(count '(watch seat profile)$' "$dir/dry-run.log") watch seat; the rest already hold the default"
  [ -n "$(migrations "$dir/dry-run.log")" ] || rm "$dir/fishhawkd"
  echo "record:  $dir"
  ;;
show)
  open_record "${1:-}"
  migrations "$dir/dry-run.log" | sed -E 's/^(migrate subject="([^"\\]|\\.)*") id=[0-9a-f-]{36} /\1 /'
  ;;
apply)
  open_record "${1:-}"
  [ ! -e "$dir/applied" ] || die "this record was already applied; start with a new dry run"
  [ "$(cat "$dir/rules")" = same ] || die "refused: this build's rules are not those of the target commit"
  [ -n "$(migrations "$dir/dry-run.log")" ] || die "nothing to apply: migrated=0"
  [ "$(git hash-object --no-filters "$dir/fishhawkd")" = "$(cat "$dir/hash")" ] || die "refused: the recorded binary changed"
  load_url
  run "$dir/recheck.log" true || die "the second dry run failed; see $dir/recheck.log"
  [ "$(migrations "$dir/recheck.log")" = "$(migrations "$dir/dry-run.log")" ] || die "refused: the tokens changed since the dry run; start again"
  mkdir "$dir/applied" || die "this record is already being applied"
  run "$dir/apply.log" false --apply || die "apply failed and may have changed some tokens; $dir/apply.log lists the attempted ones, the last may be unchanged"
  done_line "$dir/apply.log"
  [ "$(migrations "$dir/apply.log")" = "$(migrations "$dir/dry-run.log")" ] || die "WARNING: apply changed other tokens than the dry run listed; see $dir/apply.log"
  run "$dir/after.log" true || die "applied, but the final dry run failed; see $dir/after.log"
  done_line "$dir/after.log"
  [[ "$(done_line "$dir/after.log")" == *' migrated=0 '* ]] || die "applied, but the final dry run is not migrated=0"
  rm "$dir/fishhawkd"
  echo "record:  $dir"
  ;;
*) die "usage: token-migrate.sh dry-run [--for <commit>] [--bin <fishhawkd>] | show <record-dir> | apply <record-dir>" ;;
esac

#!/usr/bin/env bash
# Run from the repository root. Never reuse a caller's database or pull an image.
set -euo pipefail
set +x
umask 077
[[ $# == 0 || ( $# == 1 && ( $1 == --booking || $1 == --expense ) ) ]] || { printf 'usage: %s [--booking|--expense]\n' "$0" >&2; exit 2; }
image=m.daocloud.io/docker.io/library/postgres:17-bookworm
export CLAW_WEB_PROCESS_TEST=1
export CLAW_WEB_BROWSER_BIN="${CLAW_WEB_BROWSER_BIN:-/Applications/Chrome.app/Contents/MacOS/Google Chrome}"
[[ -x "$CLAW_WEB_BROWSER_BIN" ]] || { printf 'Set CLAW_WEB_BROWSER_BIN to Chrome\n' >&2; exit 1; }
node -e 'require("playwright-core")'
[[ $(docker context inspect --format '{{.Endpoints.docker.Host}}') == unix://* ]] || exit 1
[[ -z ${DOCKER_HOST:-} || $DOCKER_HOST == unix://* ]] || exit 1
tmp=$(mktemp -d /tmp/claw-e2e.XXXXXXXX)
cid=''
cleanup() {
  local status=$?
  if [[ -n "$cid" ]]; then docker rm -f "$cid" >/dev/null || status=1; fi
  rm -f "$tmp/dsn" "$tmp/admin"
  rmdir "$tmp"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
openssl rand -hex 32 >"$tmp/admin"
cid=$(docker run -d --rm --pull=never -p 127.0.0.1::5432 \
  --tmpfs /var/lib/postgresql/data:rw,size=512m \
  --mount "type=bind,src=$tmp/admin,dst=/run/admin,readonly" \
  -e POSTGRES_PASSWORD_FILE=/run/admin "$image")
for ((i=0; i<60; i++)); do
  if docker exec "$cid" pg_isready -q -h 127.0.0.1 -U postgres; then break; fi
  sleep 0.5
done
endpoint=$(docker port "$cid" 5432/tcp)
[[ $endpoint =~ ^127\.0\.0\.1:[0-9]+$ ]] || exit 1
password=$(openssl rand -hex 32)
docker exec -i "$cid" psql -Xq -U postgres -v ON_ERROR_STOP=1 <<SQL
CREATE ROLE claw_test_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '$password';
CREATE DATABASE claw_test;
GRANT CREATE, CONNECT ON DATABASE claw_test TO claw_test_app;
SQL
printf 'postgres://claw_test_app:%s@%s/claw_test?sslmode=disable\n' "$password" "$endpoint" >"$tmp/dsn"
unset password
export CLAW_POSTGRES_TEST_DSN_FILE="$tmp/dsn"
if [[ ${1:-} == --expense ]]; then
  printf 'Expense-only integration tests (not the full business suite)\n'
  go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(BusinessUpgradeFromEight|WebExpenseSubmission)$'
  exit 0
fi
if [[ ${1:-} == --booking ]]; then
  printf 'Booking-only integration tests (not the full business suite)\n'
  go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(BusinessUpgradeFromSeven|WebHotelBooking)$'
  exit 0
fi
go test -race ./internal/platform/storage -count=1 -v -run '^TestPostgresBusiness(PublicationFaults|ReservationCapacity|AllocationCapacity|WebCapacity|EvidenceGap)$'
go test -race ./internal/platform/storage -count=1 -v -run '^TestPostgresBusiness(Archive.*|UpgradeFromSix)$'
go test ./internal/platform/storage -count=1 -v -run '^TestPostgresWebBusinessArchive$'
go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(IncrementalMigrationFromOne|UpgradeReplayFromTwo|StateUpgradeFromThree)$'
go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(BusinessSelectionRegrant|BusinessQueueExpiry|BusinessRestartRequiresReconciliation|ChatCannotReportBusinessQueueExpiry|ClaimFairnessFIFOAndExecutionCancellation|RestartInterruptsKnownExecutorAndBlocksNewTasks|WebOutputProcess|WebBusinessProcess)$'
go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(BusinessUpgradeFromSeven|WebHotelBooking)$'
go test ./internal/platform/storage -count=1 -v -run '^TestPostgres(BusinessUpgradeFromEight|WebExpenseSubmission)$'

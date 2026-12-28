#!/usr/bin/env bash
# Only for a fresh, throwaway runner with its own loopback PostgreSQL.
set -euo pipefail
umask 077
[[ $1 == --isolated ]] || exit 2
export PGHOST=127.0.0.1 PGDATABASE=postgres PGSSLMODE=disable
unset PGSERVICE PGHOSTADDR PGOPTIONS
root=$PWD
src=$root/tools/quota-migration/testdata
base=c5f0b276429130f336ab5c5765594893a8ef94ba
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/old"
if [[ -f /work/old.tar && -z $(command -v git) ]]; then
  # Pinned archive bundled by the air-gapped VM launcher.
  tar -xf /work/old.tar -C "$tmp/old"
else
  git archive "$base" | tar -xf - -C "$tmp/old"
fi
go -C "$tmp/old" build -mod=readonly -o "$tmp/legacy" "$src/probe.go"
go build -mod=readonly -o "$tmp/current" "$src/probe.go" "$src/current.go"
cd "$tmp"
name="f6_$$_$RANDOM"
copy="$name"_copy
createdb "$name"
createdb "$copy"
for db in sqlite postgres; do
  run() {
    echo "$db $1 $3"
    "./$1" "$db" "$2" "$3"
  }
  run legacy "$name" seed
  run current "$name" upgrade
  run current "$name" rollback
  run current "$name" read
  # Only expose the closed, isolated backup copy to the old migrator.
  if [[ $db == sqlite ]]; then
    [[ ! -s "$name.db-wal" ]]
    cp "$name.db" "$copy.db"
  else
    pg_dump -Fc -f backup "$name"
    pg_restore --exit-on-error -d "$copy" backup
  fi
  run legacy "$copy" read
  run current "$copy" read
done
# Databases are discarded together with the service container.
echo 'PASS baseline migration, rollback and restored clone'

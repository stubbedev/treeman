#!/usr/bin/env sh
# migrate.sh for a server named by DB_HOST / DB_PORT rather than the
# compose container: an ephemeral server's template is built on a
# private mysqld, so the client must dial whichever server the step
# targets. The client runs in a throwaway container on the host
# network, where both servers publish their ports.
set -eu

: "${DB_DATABASE:?DB_DATABASE not set}"
: "${DB_HOST:?DB_HOST not set}"
: "${DB_PORT:?DB_PORT not set}"

migrations_dir="$(dirname "$0")/migrations"

mysql_exec() {
  docker run --rm -i --network host mysql:8.4 \
    mysql --protocol=TCP --host="$DB_HOST" --port="$DB_PORT" --user=root --password=rootpw "$@"
}

printf '%s\n' \
  "CREATE TABLE IF NOT EXISTS _treeman_e2e_migrations (filename VARCHAR(255) PRIMARY KEY);" \
  | mysql_exec "$DB_DATABASE"

for f in "$migrations_dir"/*.sql; do
  base="$(basename "$f")"
  count=$(printf "SELECT COUNT(*) FROM _treeman_e2e_migrations WHERE filename = '%s';\n" "$base" \
    | mysql_exec --batch --skip-column-names "$DB_DATABASE")
  if [ "$count" != "0" ]; then
    continue
  fi
  mysql_exec "$DB_DATABASE" < "$f"
  printf "INSERT INTO _treeman_e2e_migrations(filename) VALUES ('%s');\n" "$base" \
    | mysql_exec "$DB_DATABASE"
done

#!/bin/sh
# Starts the throwaway Postgres 18 and Redis 7 the dbq integration tests use.
# Everything is named test-q-*, nothing is published, and `setup.sh down` removes it.
#   agent/internal/dbq/testdata/setup.sh up     # prints the DBQ_TEST_* lines to export
#   agent/internal/dbq/testdata/setup.sh down
set -eu
here=$(cd "$(dirname "$0")" && pwd)
net=test-q-net
case "${1:-up}" in
down)
	docker rm -f test-q-pg test-q-redis >/dev/null 2>&1 || true
	docker network rm "$net" >/dev/null 2>&1 || true
	exit 0
	;;
esac
docker network inspect "$net" >/dev/null 2>&1 || docker network create --subnet 10.250.77.0/24 "$net" >/dev/null
if ! docker inspect test-q-pg >/dev/null 2>&1; then
	docker run -d --name test-q-pg --network "$net" --network-alias slug-pg \
		-e POSTGRES_USER=modulo_admin -e POSTGRES_PASSWORD=adminpw --memory 512m \
		postgres:18-alpine -c client_connection_check_interval=2s >/dev/null
	until docker exec test-q-pg pg_isready -U modulo_admin -h 127.0.0.1 >/dev/null 2>&1; do sleep 1; done
	docker exec -i test-q-pg psql -U modulo_admin -v ON_ERROR_STOP=1 -q <"$here/init.sql"
	docker exec test-q-pg psql -U modulo_admin -d app -q -c "ALTER SCHEMA public OWNER TO app; REVOKE CREATE ON SCHEMA public FROM PUBLIC; GRANT USAGE ON SCHEMA public TO PUBLIC"
fi
if ! docker inspect test-q-redis >/dev/null 2>&1; then
	docker run -d --name test-q-redis --network "$net" --network-alias slug-redis --memory 128m \
		redis:7-alpine redis-server --save "" --appendonly no >/dev/null
	sleep 1
	r() { docker exec test-q-redis redis-cli "$@" >/dev/null; }
	r ACL SETUSER app on '>apppw' '~*' '+@all' '-@admin' '-debug'
	r ACL SETUSER modulo_ro on '>ropw' '~*' '+@read' '-@dangerous' '+memory|usage' '+ping'
	r ACL SETUSER modulo_rw on '>rwpw' '~*' '+@read' '+@write' '-@dangerous' '+memory|usage' '+ping'
	r ACL SETUSER default off
fi
pgip=$(docker inspect -f '{{(index .NetworkSettings.Networks "'$net'").IPAddress}}' test-q-pg)
rip=$(docker inspect -f '{{(index .NetworkSettings.Networks "'$net'").IPAddress}}' test-q-redis)
echo "export DBQ_TEST_PG=$pgip:5432 DBQ_TEST_REDIS=$rip:6379 DBQ_TEST_NET=$net"

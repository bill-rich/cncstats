#!/bin/bash
# Nightly off-disk backup of cncstats-east to gs://cncstats-backups/<UTC stamp>/.
# Streams straight to GCS (nothing staged on the 28 GB disk). The service account
# can only create objects, so a compromised VM can't delete old backups; the bucket
# expires them after 30 days. Restore notes: docs at the bottom.
# Also prunes old /opt/gosvc.bak-* deploy copies (about 250 MB each).
set -uo pipefail
export CLOUDSDK_CONFIG=/etc/cncstats-backup/gcloud
B=gs://cncstats-backups/$(date -u +%Y%m%d-%H%M%S)
V=/var/lib/docker/volumes
fail=0
up() { gcloud storage cp --quiet - "$B/$1"; }
# tar exits 1 when a file changes while read (live logs); that is fine, anything else is not.
check() { local s=("${PIPESTATUS[@]}"); [ "${s[0]}" -le 1 ] && [ "${s[*]:1}" = "0 0" ] || { echo "FAILED $1: ${s[*]}"; fail=1; }; }

gcloud auth activate-service-account --key-file=/etc/cncstats-backup/sa.json --quiet 2>/dev/null || { echo "gcloud auth failed"; exit 1; }

# MariaDB (GO services, cncstats tables): consistent dump, not the raw volume.
docker exec gosvc-db sh -c 'exec mariadb-dump -uroot -p"$MARIADB_ROOT_PASSWORD" --all-databases --single-transaction --routines --events' | pigz | up gosvc_db.sql.gz
check gosvc_db

# Grafana: sqlite online backup of grafana.db, tar of the rest.
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
sqlite3 "$V/grafana_data/_data/grafana.db" ".backup '$T/grafana.db'" && tar -C "$T" -cf - grafana.db | pigz | up grafana_db.tar.gz
check grafana_db
tar -C "$V/grafana_data/_data" --exclude=./grafana.db --exclude=./grafana.db-journal -cf - . | pigz | up grafana_data.tar.gz
check grafana_data

# cncstats app volumes (stats are already .json.gz, so plain tar).
for v in cncstats_stats_data cncstats_maps_data cncstats_logs_data; do
	tar --warning=no-file-changed -C "$V/$v/_data" -cf - . | pigz -1 | up "$v.tar.gz"
	check "$v"
done

# Config needed to rebuild the box: Caddy, netmetrics, GO services (minus the release exes, which live in gs://zulu-installer), cncstats compose secrets.
tar --warning=no-file-changed -cf - /etc/caddy /opt/netmetrics /usr/local/bin/zulugo-set-gate /etc/cncstats-health \
	--exclude=/opt/gosvc/crcfiles --exclude=/opt/gosvc/releases /opt/gosvc \
	/home/hrich/go/src/github.com/bill-rich/cncstats/docker-compose.override.yml 2>/dev/null | pigz | up config.tar.gz
check config

# Keep the newest 3 deploy copies of /opt/gosvc.
ls -d /opt/gosvc.bak-* 2>/dev/null | sort | head -n -3 | xargs -r rm -rf

echo "backup to $B: $([ $fail = 0 ] && echo ok || echo FAILED)"
exit $fail

# Restore (from a box with storage read access):
#   gcloud storage ls gs://cncstats-backups/                         newest stamp last
#   gcloud storage cat gs://cncstats-backups/<stamp>/gosvc_db.sql.gz | gunzip | docker exec -i gosvc-db sh -c 'exec mariadb -uroot -p"$MARIADB_ROOT_PASSWORD"'
#   gcloud storage cat gs://cncstats-backups/<stamp>/<volume>.tar.gz | tar -xz -C /var/lib/docker/volumes/<volume>/_data   (container stopped)

#!/bin/bash
# Service health for cncstats-east, as Prometheus metrics. Runs every minute
# (cncstats-health.timer) and writes node_exporter's textfile collector, which
# Prometheus on netmon.lan scrapes through Caddy (/node-metrics, basic auth).
# Everything here is a gauge; the Grafana dashboard and alert rules live in
# ~/netmon on netmon.lan (grafana/dashboards/cncstats.json, provisioning/alerting/cncstats.yml).
set -uo pipefail
OUT=/var/lib/prometheus/node-exporter/cncstats.prom
STATE=/var/lib/cncstats-health
mkdir -p "$STATE"
T=$(mktemp "$OUT.XXXX")
m() { echo "$1 $2" >> "$T"; }

# systemd units the site depends on.
for u in gosvc caddy docker netmetrics.timer netmetrics-honors.timer; do
	m "cncstats_unit_up{unit=\"$u\"}" "$(systemctl is-active --quiet "$u" && echo 1 || echo 0)"
done

# Last successful run of the oneshot jobs (Result=success at exit).
for j in netmetrics netmetrics-honors cncstats-backup; do
	R=$(systemctl show "$j.service" -p Result --value)
	X=$(systemctl show "$j.service" -p ExecMainExitTimestamp --value)
	if [ "$R" = success ] && [ -n "$X" ]; then date -d "$X" +%s > "$STATE/$j.ok" 2>/dev/null; fi
	m "cncstats_job_last_success_timestamp_seconds{task=\"$j\"}" "$(cat "$STATE/$j.ok" 2>/dev/null || echo 0)"
done

# Containers: running, restart count, memory. Label is container, not name:
# netmon's scrape config sets name="cncstats-east" on the target.
for c in cncstats-app-1 grafana gosvc-db; do
	read -r st rc < <(docker inspect -f '{{.State.Status}} {{.RestartCount}}' "$c" 2>/dev/null || echo "missing 0")
	m "cncstats_container_up{container=\"$c\"}" "$([ "$st" = running ] && echo 1 || echo 0)"
	m "cncstats_container_restarts{container=\"$c\"}" "$rc"
done
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' 2>/dev/null | while read -r n used _; do
	b=$(numfmt --from=iec-i "${used%B}" 2>/dev/null) && echo "cncstats_container_memory_bytes{container=\"$n\"} $b" >> "$T"
done

# The online gate: the exe in the _60 slot has to be the one latest-go.json hands out,
# or players who update are refused (or a rollback was only half done).
slot=$(sha256sum /opt/gosvc/crcfiles/GeneralsOnlineZH_60.exe 2>/dev/null | cut -d' ' -f1)
pub=$(curl -sf --max-time 10 https://storage.googleapis.com/zulu-installer/latest-go.json | python3 -c 'import json,sys;print(json.load(sys.stdin).get("exe_sha256",""))' 2>/dev/null)
if [ -n "$pub" ]; then m cncstats_gate_matches_manifest "$([ "$slot" = "$pub" ] && echo 1 || echo 0)"; fi
for s in 30 60; do
	m "cncstats_gate_slot_crc{slot=\"$s\"}" "$(python3 -c 'import zlib,sys;print(zlib.crc32(open(sys.argv[1],"rb").read()))' /opt/gosvc/crcfiles/GeneralsOnlineZH_$s.exe 2>/dev/null || echo 0)"
done

# GO services log levels in the last minute.
for l in ERROR WARN; do
	m "cncstats_gosvc_log_lines{level=\"$l\"}" "$(journalctl -u gosvc --since -60s --no-pager -q 2>/dev/null | grep -c "\[$l\]")"
done

# Database size per schema.
docker exec gosvc-db sh -c 'exec mariadb -uroot -p"$MARIADB_ROOT_PASSWORD" -N -e "SELECT table_schema, SUM(data_length+index_length) FROM information_schema.tables GROUP BY table_schema"' 2>/dev/null |
	while read -r db b; do echo "cncstats_db_bytes{schema=\"$db\"} ${b:-0}" >> "$T"; done

# Slow sizes once an hour (du over /var/lib/docker takes seconds).
if [ ! -f "$STATE/du.prom" ] || [ -n "$(find "$STATE/du.prom" -mmin +60)" ]; then
	{
		for d in /var/lib/docker /var/log/journal /opt; do
			echo "cncstats_dir_bytes{dir=\"$d\"} $(du -sb "$d" 2>/dev/null | cut -f1)"
		done
		echo "cncstats_gosvc_backup_dirs $(ls -d /opt/gosvc.bak-* 2>/dev/null | wc -l)"
		u=$(/usr/lib/update-notifier/apt-check 2>&1); echo "cncstats_apt_updates{kind=\"all\"} ${u%%;*}"; echo "cncstats_apt_updates{kind=\"security\"} ${u##*;}"
		echo "cncstats_reboot_required $([ -f /var/run/reboot-required ] && echo 1 || echo 0)"
	} > "$STATE/du.prom"
fi
cat "$STATE/du.prom" >> "$T"

m cncstats_health_last_run_timestamp_seconds "$(date +%s)"
chmod 644 "$T"; mv "$T" "$OUT"

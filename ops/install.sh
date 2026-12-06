#!/bin/bash
# Installs or updates the cncstats-east side of the monitoring. Run as root from
# a copy of this directory:  sudo bash install.sh
#   - prometheus-node-exporter on 127.0.0.1:9100 with the textfile collector
#   - cncstats-health.sh every minute (service checks as metrics)
#   - Caddy serves it at https://cncstats.computersrfun.org/node-metrics behind
#     basic auth (user prom, password in /etc/cncstats-health/metrics.pass, which
#     netmon.lan's Prometheus reads from its own copy)
#   - cncstats-backup.sh nightly at 10:00 UTC to gs://cncstats-backups (needs the
#     write-only service account key in /etc/cncstats-backup/sa.json)
#   - journald capped at 500 MB
# Safe to rerun: keeps the password, edits the Caddyfile once.
set -euo pipefail
SRC=$(cd "$(dirname "$0")" && pwd)
PASS=/etc/cncstats-health/metrics.pass

DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends prometheus-node-exporter sqlite3 pigz >/dev/null
echo 'ARGS="--web.listen-address=127.0.0.1:9100 --collector.textfile.directory=/var/lib/prometheus/node-exporter"' > /etc/default/prometheus-node-exporter
install -d -m 755 /var/lib/prometheus/node-exporter
systemctl restart prometheus-node-exporter

install -m 755 "$SRC/cncstats-health.sh" /usr/local/bin/cncstats-health.sh
cat > /etc/systemd/system/cncstats-health.service <<EOF
[Unit]
Description=Write cncstats service health for node_exporter
After=docker.service
[Service]
Type=oneshot
Nice=10
ExecStart=/usr/local/bin/cncstats-health.sh
EOF
cat > /etc/systemd/system/cncstats-health.timer <<EOF
[Unit]
Description=cncstats service health every minute
[Timer]
OnBootSec=1min
OnUnitActiveSec=1min
[Install]
WantedBy=timers.target
EOF
systemctl daemon-reload
systemctl enable --now cncstats-health.timer

install -d -m 700 /etc/cncstats-health
[ -s $PASS ] || { umask 077; head -c 24 /dev/urandom | base64 | tr -d '/+=' > $PASS; }
if ! grep -q node-metrics /etc/caddy/Caddyfile; then
	BAK=/etc/caddy/Caddyfile.bak-$(date -u +%Y%m%d-%H%M%S)
	cp -a /etc/caddy/Caddyfile $BAK
	HASH=$(caddy hash-password --plaintext "$(cat $PASS)")
	python3 - "$HASH" <<'EOF'
import sys
p = "/etc/caddy/Caddyfile"
s = open(p).read()
block = """    handle_path /node-metrics {
        basicauth {
            prom %s
        }
        rewrite * /metrics
        reverse_proxy 127.0.0.1:9100
    }
""" % sys.argv[1]
anchor = "    handle /grafana* {"
assert s.count(anchor) == 1, "Caddyfile layout changed"
open(p, "w").write(s.replace(anchor, block + anchor))
EOF
	caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null || { cp -a $BAK /etc/caddy/Caddyfile; echo "Caddyfile did not validate, restored"; exit 1; }
	systemctl reload caddy
fi
install -m 755 "$SRC/cncstats-backup.sh" /usr/local/bin/cncstats-backup.sh
cat > /etc/systemd/system/cncstats-backup.service <<EOF
[Unit]
Description=Back up cncstats-east to gs://cncstats-backups
After=docker.service
[Service]
Type=oneshot
Nice=10
IOSchedulingClass=idle
ExecStart=/usr/local/bin/cncstats-backup.sh
EOF
cat > /etc/systemd/system/cncstats-backup.timer <<EOF
[Unit]
Description=Nightly cncstats backup (10:00 UTC, 2 am Pacific)
[Timer]
OnCalendar=*-*-* 10:00:00 UTC
Persistent=true
[Install]
WantedBy=timers.target
EOF
systemctl daemon-reload
systemctl enable --now cncstats-backup.timer

install -d /etc/systemd/journald.conf.d
printf '[Journal]\nSystemMaxUse=500M\n' > /etc/systemd/journald.conf.d/size.conf
systemctl restart systemd-journald

echo "ok: curl -u prom:\$(sudo cat $PASS) https://cncstats.computersrfun.org/node-metrics"

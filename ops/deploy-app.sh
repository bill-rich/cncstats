#!/bin/bash
# Build the cncstats app image here, push it to Artifact Registry, and run it on cncstats-east.
#   ops/deploy-app.sh          deploy origin/main (push your commits first)
#   ops/deploy-app.sh <sha>    deploy that commit, or roll back to it (reuses the pushed image)
#   FORCE=1 ...                deploy even if players are connected to the coordinator
# The image is built from `git archive`, so it is exactly the commit, never local edits.
# Server settings come from ops/docker-compose.prod.yml (this checkout) and secrets from
# Secret Manager, fetched with your gcloud login and piped to the server's root-only
# /etc/cncstats/app.env (the VM's own account can't read Secret Manager). Nothing is written here.
set -eo pipefail
cd "$(dirname "$0")/.."
IMG=us-east5-docker.pkg.dev/cncstats/cncstats/cncstats-app
DIR=/home/hrich/go/src/github.com/bill-rich/cncstats
VM=(cncstats-east --zone us-east5-a --project cncstats)
git fetch -q origin
SHA=$(git rev-parse --short=7 "${1:-origin/main}^{commit}")

if docker manifest inspect "$IMG:$SHA" >/dev/null 2>&1; then
	echo "$IMG:$SHA already pushed"
else
	git archive --format=tar "$SHA" | docker build -q -t "$IMG:$SHA" -
	docker push -q "$IMG:$SHA"
fi

# VAR=secret name
SECRETS="CNC_API_KEYS=cncstats_api_keys DISCORD_CLIENT_SECRET=cncstats_discord_client_secret
FEEDBACK_SESSION_KEY=cncstats_feedback_session_key LINEAR_API_KEY=cncstats_linear"
ENV=""
for p in $SECRETS; do
	v=$(gcloud secrets versions access latest --secret="${p#*=}" --project cncstats)
	[ -n "$v" ] || { echo "secret ${p#*=} is empty"; exit 1; }
	ENV+="${p%%=*}='$v'"$'\n'
done
PROD=$(sed "s|IMAGE|$IMG:$SHA|" ops/docker-compose.prod.yml | base64 -w0)

# Secrets go over stdin, never on a command line.
printf %s "$ENV" | gcloud compute ssh "${VM[@]}" --command "set -eo pipefail
if [ -n \"\$(ss -Htn state established '( sport = :27500 )')\" ] && [ '${FORCE:-}' != 1 ]; then
	echo 'players are connected to the online coordinator (port 27500); retry later or set FORCE=1'; exit 1
fi
sudo install -d -m 700 /etc/cncstats
sudo install -m 600 /dev/null /etc/cncstats/app.env.new
sudo tee /etc/cncstats/app.env.new >/dev/null
sudo mv /etc/cncstats/app.env.new /etc/cncstats/app.env
cd $DIR
git pull -q --ff-only   # keeps docker-compose.yml (ports, volumes) current
echo $PROD | base64 -d | sudo tee docker-compose.override.yml >/dev/null
sudo docker compose pull -q app
sudo docker compose up -d --no-build app
sudo docker image prune -f >/dev/null
sleep 3
echo running: \$(sudo docker inspect cncstats-app-1 -f '{{.Config.Image}} {{.State.Status}}')
curl -s -o /dev/null -w 'site %{http_code}\n' http://127.0.0.1:8080/feedback
"

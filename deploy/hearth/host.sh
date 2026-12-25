#!/usr/bin/env bash
# Runs on hearth as root (deploy.sh sends it over Systems Manager) from the unpacked release:
# installs the binary, writes .env from /serene/env, sets up the 04:00 Ubuntu updates, installs
# and starts the timers and services it ships (removing any it no longer does), and makes the
# manual trades page (serene-manual) the home page of hearth's Caddy site. The iac
# serene stack's setup.sh made the user, /home/serene/app and the database.
set -euo pipefail
cd "$(dirname "$0")"
app=/home/serene/app
region=$(cat /etc/serene/region)

install -m 755 -o serene -g serene serene "$app/serene.new"
mv "$app/serene.new" "$app/serene"
install -d -o serene -g serene "$app/data/mcx" "$app/configs"
install -m 644 -o serene -g serene configs/* "$app/configs/"
install -d -o serene -g serene "$app/data/equities/adjust"
[[ ! -f factors.parquet ]] || install -m 644 -o serene -g serene factors.parquet "$app/data/equities/adjust/"

# Read through $(...): the snap aws's output redirected into a /tmp file comes out empty.
value=$(/snap/bin/aws --region "$region" ssm get-parameter --name /serene/env --with-decryption \
  --query Parameter.Value --output text)
grep -q '^SERENE_TOKEN_KEY=.' <<< "$value" || { echo "/serene/env has no SERENE_TOKEN_KEY: deploy/hearth/env.sh" >&2; exit 1; }
install -m 600 -o serene -g serene /dev/null "$app/.env"
printf '%s\n' "$value" > "$app/.env"

# The holiday table gets the years it lacks; without it the jobs use the lists in the binary.
(cd "$app" && runuser -u serene -- ./serene market holidays --seed > /dev/null) || echo "warning: holiday table not seeded" >&2

# Ubuntu updates at 04:00 IST with a reboot if one is needed (updates/52serene-updates), and the
# apt timers moved to 03:30 / 04:00. project_calm's copies, which this replaces, are removed.
install -m 644 updates/52serene-updates /etc/apt/apt.conf.d/52serene-updates
rm -f /etc/apt/apt.conf.d/52calm-updates
for timer in apt-daily apt-daily-upgrade; do
  install -D -m 644 updates/$timer.timer.conf /etc/systemd/system/$timer.timer.d/serene.conf
  rm -f /etc/systemd/system/$timer.timer.d/calm.conf
done

# serene auth auto fills Upstox's and ICICI's login pages in a headless Chromium.
snap list chromium > /dev/null 2>&1 || snap install chromium
# snap won't run an app for a user with no systemd session ("cannot track application process"), so
# serene's is kept up; serene-autologin.service points at it.
loginctl enable-linger serene

shopt -s nullglob
# Units dropped from the release are stopped and removed.
for path in /etc/systemd/system/serene-*.service /etc/systemd/system/serene-*.timer; do
  u=$(basename "$path")
  [[ -f $u ]] && continue
  systemctl disable --now -q "$u" || true
  rm -f "$path"
  echo "removed $u"
done
for u in serene-*.service serene-*.timer; do install -m 644 "$u" /etc/systemd/system/; done
systemctl daemon-reload
for t in serene-*.timer; do systemctl enable --now -q "$t"; done
# Long-running services (an [Install] section) restart on the new binary and .env.
for u in serene-*.service; do
  grep -q '^\[Install\]' "$u" || continue
  systemctl enable -q "$u"
  systemctl restart "$u"
done

# The manual page (on 8768: project_calm's old calm-manual held 8767) is every path no other
# project's /etc/caddy/hearth/*.caddy claims: their
# handle_path /<project>/* blocks match first, this unmatched handle takes the rest (the home page).
site=/etc/caddy/hearth/serene.caddy
want="# Written by serene's deploy/hearth/host.sh: the manual trades page (serene-manual) at /
handle {
	reverse_proxy 127.0.0.1:8768
}"
if [[ "$(cat $site 2> /dev/null)" != "$want" ]]; then
  [[ ! -f $site ]] || cp $site $site.old
  printf '%s\n' "$want" > $site
  if ! caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile > /dev/null 2>&1; then
    if [[ -f $site.old ]]; then mv $site.old $site; else rm $site; fi
    echo "error: Caddy refused serene's home page" >&2; exit 1
  fi
  rm -f $site.old
  systemctl restart caddy # admin is off, so no reload
  echo "wrote $site"
fi
echo "deployed $(cat REVISION)"
systemctl list-timers --no-pager 'serene-*'

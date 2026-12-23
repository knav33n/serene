#!/usr/bin/env bash
# Reminds you to log in to AWS again before the afternoon pulls from hearth (16:00 on): a desktop
# notification that stays up, and a message to SLACK_ALERT_CHANNEL. Silent on NSE holidays.
# Run by serene-aws-login.timer at 15:35 IST on weekdays.
set -euo pipefail
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

# The holiday list is the one serene uses; past its last year every weekday counts as a trading day.
today=$(TZ=Asia/Kolkata LC_ALL=C date '+{%Y, time.%B, %-d}:')
if grep -qF "$today" internal/market/holidays.go; then
  echo "NSE holiday: no reminder"
  exit 0
fi

cmd='aws sso login --profile iac'
rc=0
notify-send -u critical -a serene 'Log in to AWS again' "$cmd"$'\nThe pulls from hearth start at 16:00.' ||
  { echo 'desktop notification failed' >&2; rc=1; }

token=$(sed -n 's/^SLACK_TOKEN=//p' .env | tr -d "\"'")
channel=$(sed -n 's/^SLACK_ALERT_CHANNEL=//p' .env | tr -d "\"'")
# The token goes in on stdin, so it isn't in the process list. Slack answers 200 even when it refuses.
reply=$(printf 'header = "Authorization: Bearer %s"\n' "$token" |
  curl -fsS --retry 3 --max-time 20 -K - https://slack.com/api/chat.postMessage \
    -H 'Content-Type: application/json; charset=utf-8' \
    --data "$(jq -cn --arg c "$channel" --arg t ":key: Log in to AWS again before the 16:00 pulls: \`$cmd\`" '{channel: $c, text: $t}')") || reply='{}'
if jq -e '.ok == true' <<< "$reply" > /dev/null; then
  echo 'reminder sent'
else
  echo "slack: $(jq -r '.error // "no answer"' <<< "$reply")" >&2
  rc=1
fi
exit $rc

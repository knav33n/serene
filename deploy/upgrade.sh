#!/usr/bin/env bash
# Weekly dependency upgrade: Go modules (go get -u ./...) and the web page's npm packages (each to
# its latest release, majors included, pinned exactly). The work happens in a throwaway worktree off
# origin/main, so the checkout's uncommitted changes are never touched. If the Go build, vet and
# tests and the web tests and build pass, it commits, pushes to main, deploys to hearth, rebuilds
# ~/.local/bin/serene and fast-forwards the checkout; the outcome goes to SLACK_ALERT_CHANNEL.
# Run by serene-upgrade.timer; `systemctl --user start serene-upgrade` runs it now.
set -euo pipefail
repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
cd "$repo"
export AWS_PROFILE=${AWS_PROFILE:-iac} AWS_REGION=${AWS_REGION:-ap-south-1}
export PATH=/usr/local/go/bin:$HOME/go/bin:$PATH
# Node comes from nvm, whose bin directory changes with the version.
if [[ -s $HOME/.nvm/nvm.sh ]]; then
  # shellcheck disable=SC1091
  . "$HOME/.nvm/nvm.sh" > /dev/null && nvm use --silent default > /dev/null || true
fi

slack() {
  [[ -f .env ]] || return 0
  local token channel
  token=$(sed -n 's/^SLACK_TOKEN=//p' .env | tr -d "\"'")
  channel=$(sed -n 's/^SLACK_ALERT_CHANNEL=//p' .env | tr -d "\"'")
  [[ -n $channel ]] || channel=$(sed -n 's/^SLACK_CHANNEL=//p' .env | tr -d "\"'")
  [[ -n $token && -n $channel ]] || return 0
  curl -fsS -o /dev/null https://slack.com/api/chat.postMessage -H "Authorization: Bearer $token" \
    -H 'Content-Type: application/json; charset=utf-8' \
    --data "$(jq -cn --arg c "$channel" --arg t "$1" '{channel: $c, text: $t}')" || true
}

step=start
trap 'rc=$?; [[ $rc == 0 ]] || slack ":x: serene upgrade failed at *$step* (exit $rc). \`journalctl --user -u serene-upgrade\`"' EXIT

exec 9> "${XDG_RUNTIME_DIR:-/tmp}/serene-upgrade.lock"
flock -n 9 || { echo "another upgrade is running"; exit 0; }

# A deploy restarts hearth's recorders and watchers: not while the market is open. A run caught
# up after the machine was off waits for the next weekend.
dow=$(TZ=Asia/Kolkata date +%u) hm=$(TZ=Asia/Kolkata date +%H%M)
if ((dow <= 5)) && ((10#$hm >= 845 && 10#$hm < 1630)); then
  echo "market hours: skipped"
  slack ":hourglass: serene upgrade skipped: market hours. It runs next weekend, or \`systemctl --user start serene-upgrade\` after 16:30."
  exit 0
fi

step="AWS login"
aws sts get-caller-identity > /dev/null 2>&1 || {
  echo "AWS login expired" >&2
  slack ":key: serene upgrade not run: the AWS login (profile $AWS_PROFILE) has expired. \`aws sso login --profile $AWS_PROFILE\`, then \`systemctl --user start serene-upgrade\`."
  trap - EXIT
  exit 1
}

step="git fetch"
git fetch -q origin main
wt=$(mktemp -d "${TMPDIR:-/tmp}/serene-upgrade.XXXXXX")
cleanup() { git -C "$repo" worktree remove --force "$wt" 2> /dev/null || rm -rf "$wt"; git -C "$repo" worktree prune; }
trap 'rc=$?; cleanup; [[ $rc == 0 ]] || slack ":x: serene upgrade failed at *$step* (exit $rc). \`journalctl --user -u serene-upgrade\`"' EXIT
git worktree add -q --detach "$wt" origin/main
# deploy.sh ships data/equities/adjust/factors.parquet from the checkout's data.
ln -s "$repo/data" "$wt/data"
cd "$wt"

step="go upgrade"
go get -u ./...
go mod tidy
step="npm upgrade"
(
  cd web
  npm ci --no-audit --no-fund --loglevel=error
  mapfile -t pkgs < <(npm outdated --json | jq -r 'to_entries[] | "\(.key)@\(.value.latest)"')
  ((${#pkgs[@]} == 0)) || npm install --save-exact --no-audit --no-fund --loglevel=error "${pkgs[@]}"
)

if git diff --quiet -- go.mod go.sum web/package.json web/package-lock.json; then
  echo "nothing to upgrade"
  slack ":white_check_mark: serene upgrade: everything already up to date."
  exit 0
fi

step="go build/vet/test"
go build ./...
go vet ./...
go test ./...
step="web test/build"
(cd web && npm test && npm run build)

# The commit message lists what moved.
summary=$(
  git diff -U0 go.mod | sed -nE 's/^-\t([^ ]+) ([^ ]+).*/\1 \2/p' | sort > "$wt/.old"
  git diff -U0 go.mod | sed -nE 's/^\+\t([^ ]+) ([^ ]+).*/\1 \2/p' | sort > "$wt/.new"
  join "$wt/.old" "$wt/.new" | awk '{print "- " $1 " " $2 " → " $3}'
  git diff -U0 web/package.json | sed -nE 's/^-\s+"([^"]+)": "([^"]+)".*/\1 \2/p' | sort > "$wt/.old"
  git diff -U0 web/package.json | sed -nE 's/^\+\s+"([^"]+)": "([^"]+)".*/\1 \2/p' | sort > "$wt/.new"
  join "$wt/.old" "$wt/.new" | awk '{print "- " $1 " " $2 " → " $3}'
  rm -f "$wt/.old" "$wt/.new"
)
step="commit"
git add -A go.mod go.sum web
git commit -q -m "deps: weekly upgrade of Go modules and web packages" -m "$summary"
rev=$(git rev-parse --short HEAD)
step="push"
git push -q origin HEAD:main
step="deploy"
deploy/hearth/deploy.sh
step="local binary"
go build -o "$HOME/.local/bin/serene" ./cmd/serene

# The checkout follows if it is on main and its own changes don't overlap the upgrade.
note=""
cd "$repo"
git fetch -q origin main
if [[ $(git branch --show-current) == main ]] && git merge -q --ff-only origin/main 2> /dev/null; then
  note="checkout fast-forwarded"
else
  note="checkout NOT updated: \`git pull --ff-only\` by hand"
fi

slack ":package: serene upgrade $rev pushed and deployed to hearth; $note.
$summary"
echo "upgraded: $rev"

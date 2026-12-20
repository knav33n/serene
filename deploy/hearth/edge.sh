#!/usr/bin/env bash
# Put the Traders edge trades (default ~/INSIGHTS/traders-edge/trades.json) on hearth and run a pass,
# through Systems Manager. No deploy needed: run it after adding a trade to the file. The posters' own
# entries and exits go from here to the sheet's Their trades tab. Last, the calls of the channel
# Multi-Asset Trading with SD (~/INSIGHTS/multi-asset-sd/calls.json) go to their own sheet.
set -euo pipefail
export AWS_PROFILE=${AWS_PROFILE:-iac} AWS_REGION=${AWS_REGION:-ap-south-1}
file=${1:-$HOME/INSIGHTS/traders-edge/trades.json}
jq -e 'type == "array" and length > 0 and all(.[]; .id and .stock and .entry and .expiry and (.legs | length > 0))' "$file" > /dev/null ||
  { echo "$file: every trade needs id, stock, entry, expiry and legs" >&2; exit 1; }
b64=$(jq -c . "$file" | base64 -w0)

instance=$(aws ec2 describe-instances --filters Name=tag:Name,Values=hearth Name=instance-state-name,Values=running \
  --query 'Reservations[].Instances[].InstanceId' --output text)
[[ $instance =~ ^i-[0-9a-f]+$ ]] || { echo "hearth isn't running (found '$instance')" >&2; exit 1; }
script="set -e; d=/home/serene/app/data/edge; install -d -o serene -g serene \$d; echo $b64 | base64 -d > \$d/.new; chown serene:serene \$d/.new; mv \$d/.new \$d/trades.json; systemctl start serene-edge.service || true; journalctl -u serene-edge.service -n 25 --no-pager -o cat; systemctl show -P Result serene-edge.service | grep -qx success"
id=$(aws ssm send-command --instance-ids "$instance" --document-name AWS-RunShellScript --comment "serene edge trades" \
  --parameters "$(jq -cn --arg s "$script" '{commands: [$s]}')" --query Command.CommandId --output text)
for _ in $(seq 100); do
  sleep 3
  status=$(aws ssm get-command-invocation --command-id "$id" --instance-id "$instance" --query Status --output text 2> /dev/null || echo Pending)
  [[ $status == Pending || $status == InProgress || $status == Delayed ]] || break
done
aws ssm get-command-invocation --command-id "$id" --instance-id "$instance" --query '[StandardOutputContent,StandardErrorContent]' --output text
[[ $status == Success ]] || { echo "edge trades: $status" >&2; exit 1; }
file=$(realpath "$file")
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)" # for secrets/
serene paper edge --posted --trades "$file"
serene paper sd # the channel Multi-Asset Trading with SD, scored into its own sheet

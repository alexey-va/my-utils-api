#!/usr/bin/env bash
# Run only under unshare --net. All counters and interfaces are fixtures.
set -euo pipefail
[[ "$(readlink /proc/self/ns/net)" != "$(readlink /proc/1/ns/net)" ]] || exit 2
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
helper=$(dirname "$0")/../traffic-counters.py
chain=MYUTILS-WG-TRAFFIC
sync_counters() {
  python3 -B "$helper" "$dir/desired" "$chain" wg-users ens3 awg-exit+ 0x51890 > "$dir/out"
}
inspect() {
  iptables-save -c -t mangle | grep -v '^#'
}
printf '%s\n' '{"peers":[{"publicKey":"one","allowedIp":"10.89.0.2/32"}]}' > "$dir/desired"
iptables-restore --counters <<'TABLE'
*mangle
:MYUTILS-WG-TRAFFIC - [0:0]
[4:506] -A FORWARD -j MYUTILS-WG-TRAFFIC
[2:209] -A FORWARD -i test0 -j RETURN
[4:400] -A MYUTILS-WG-TRAFFIC -s 10.89.0.2/32 -i wg-users -m mark --mark 0x51890 -m comment --comment "myutils:10.89.0.2:ru-upload" -j RETURN
[5:500] -A MYUTILS-WG-TRAFFIC -s 10.89.0.2/32 -i wg-users -m comment --comment "myutils:10.89.0.2:non-ru-upload" -j RETURN
[6:600] -A MYUTILS-WG-TRAFFIC -d 10.89.0.2/32 -i ens3 -o wg-users -m comment --comment "myutils:10.89.0.2:ru-download" -j RETURN
[7:700] -A MYUTILS-WG-TRAFFIC -d 10.89.0.2/32 -i awg-exit+ -o wg-users -m comment --comment "myutils:10.89.0.2:non-ru-download" -j RETURN
COMMIT
TABLE
sync_counters
python3 -c 'import json,sys; assert sum(json.load(open(sys.argv[1]))["one"].values()) == 0' "$dir/out"
# Set distinct counter values on the newly owned rules using synthetic packets.
{
  echo '*mangle'
  echo "-F $chain"
  inspect | awk -v owner="$chain" '$2=="-A" && $3==owner {n++; $1="[" (n+3) ":" (n+3)*100 "]"; print}'
  echo COMMIT
} >"$dir/traffic"
iptables-restore --noflush --counters <"$dir/traffic"
inspect >"$dir/first"
sync_counters 2>"$dir/log"
test ! -s "$dir/log"
inspect >"$dir/second"
cmp "$dir/first" "$dir/second"
python3 -c 'import json,sys; assert json.load(open(sys.argv[1]))=={"one":{"ruUploadBytes":400,"nonRuUploadBytes":500,"ruDownloadBytes":600,"nonRuDownloadBytes":700}}' "$dir/out"
printf '%s\n' '{"peers":[{"publicKey":"two","allowedIp":"10.89.0.3/32"},{"publicKey":"one","allowedIp":"10.89.0.2/32"}]}' > "$dir/desired"
sync_counters
test "$(inspect | grep -c -- "-A $chain ")" = 8
inspect | grep -v '10.89.0.3/' > "$dir/unrelated"
cmp "$dir/first" "$dir/unrelated"
printf '%s\n' '{"peers":[{"publicKey":"new","allowedIp":"10.89.0.2/32"}]}' > "$dir/desired"
sync_counters
sync_counters 2>"$dir/log"
test ! -s "$dir/log"
python3 -c 'import json,sys; assert sum(json.load(open(sys.argv[1]))["new"].values()) == 0' "$dir/out"
test "$(inspect | grep -c -- "-A $chain ")" = 4
inspect | grep -F '[2:209] -A FORWARD -i test0 -j RETURN'
iptables -t mangle -F "$chain"
iptables -t mangle -D FORWARD -j "$chain"
iptables -t mangle -X "$chain"
sync_counters
test "$(inspect | grep -c -- "-A $chain ")" = 4
test "$(inspect | grep -c -- "-A FORWARD -j $chain$")" = 1
echo 'Traffic counters OK'

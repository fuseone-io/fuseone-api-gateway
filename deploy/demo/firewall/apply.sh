#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# FuseOne API Gateway demo firewall, in its own nftables table
# (inet fuseone_gw_demo), so Docker's rules and every other table on the host
# (the other demos' included) stay untouched.
#
# 1. Port 2087 (Caddy) accepts only Cloudflare's ranges.
# 2. The demo's containers (bridges br-fogw and br-fogwdb) cannot open
#    connections to the host, nor anywhere outside their own bridge: none of
#    them needs the internet, so a gateway plugin pointed at an outside URL
#    (http-logger, forward-auth, http-callout...) goes nowhere. Traffic inside
#    each bridge and replies to incoming connections are unaffected.
#
# Also writes generated/cloudflare-ips.caddy for the Caddyfile.
set -euo pipefail

cd "$(dirname "$0")/.."
port="${CADDY_PORT:-2087}"
bridge="${FOGW_BRIDGE:-br-fogw}"
dbbridge="${FOGW_DB_BRIDGE:-br-fogwdb}"
iface="${WAN_IFACE:-$(ip -o route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "dev") print $(i + 1)}')}"
out=generated
mkdir -p "$out"

fetch() {
	local list
	list=$(curl -fsS --max-time 20 "https://www.cloudflare.com/$1") || return 1
	grep -Eq '^[0-9a-f:.]+/[0-9]+$' <<<"$list" || return 1
	tr '\n' ' ' <<<"$list"
}

v4=$(fetch ips-v4) || { echo "could not fetch Cloudflare IPv4 ranges" >&2; exit 1; }
v6=$(fetch ips-v6) || { echo "could not fetch Cloudflare IPv6 ranges" >&2; exit 1; }

cat >"$out/fuseone-gw-demo.nft" <<NFT
table inet fuseone_gw_demo
delete table inet fuseone_gw_demo
table inet fuseone_gw_demo {
	set cloudflare_v4 {
		type ipv4_addr
		flags interval
		elements = { $(sed 's/ $//; s/ /, /g' <<<"$v4") }
	}
	set cloudflare_v6 {
		type ipv6_addr
		flags interval
		elements = { $(sed 's/ $//; s/ /, /g' <<<"$v6") }
	}
	chain prerouting {
		type filter hook prerouting priority -150; policy accept;
		iifname "$iface" tcp dport $port ip saddr @cloudflare_v4 accept
		iifname "$iface" tcp dport $port ip6 saddr @cloudflare_v6 accept
		iifname "$iface" tcp dport $port drop
	}
	chain input {
		type filter hook input priority -10; policy accept;
		iifname { "$bridge", "$dbbridge" } ct state established,related accept
		iifname { "$bridge", "$dbbridge" } counter drop
	}
	chain forward {
		type filter hook forward priority -10; policy accept;
		iifname "$bridge" oifname "$bridge" accept
		iifname "$dbbridge" oifname "$dbbridge" accept
		iifname { "$bridge", "$dbbridge" } ct state established,related accept
		iifname { "$bridge", "$dbbridge" } counter drop
	}
}
NFT
echo "trusted_proxies static $v4$v6" >"$out/cloudflare-ips.caddy"

nft -c -f "$out/fuseone-gw-demo.nft"
nft -f "$out/fuseone-gw-demo.nft"

unit=/etc/systemd/system/fuseone-gw-demo-firewall.service
sed "s#@NFT_FILE@#$PWD/$out/fuseone-gw-demo.nft#" firewall/fuseone-gw-demo-firewall.service >"$unit"
systemctl daemon-reload
systemctl enable fuseone-gw-demo-firewall.service >/dev/null
echo "port $port on $iface: Cloudflare only; $bridge, $dbbridge: no host access, no egress"

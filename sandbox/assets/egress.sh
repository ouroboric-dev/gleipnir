#!/bin/sh
# egress.sh HOSTS [SERVICES]: the egress firewall of a leaf's sandbox (spec §6.2). It runs as root in the
# firewall sidecar, which owns the network namespace the work container joins; the agent's container
# has no capabilities, so it can't change a rule. Output, input and forwarding are dropped, except
# loopback, replies, DNS to one resolver, 443/tcp to the addresses of the hosts in HOSTS (one
# name per line), and the listed ports of the services in SERVICES (one "name port" per line; the
# containers beside the work container, such as a database). A service may still be starting, so a
# name that does not resolve is tried again each second, up to YGG_SERVICE_WAIT times (default 30).
# Names are resolved to addresses, so the script resolves them again every
# YGG_REFRESH seconds (default 300) and swaps the rules in without a gap. Without a resolvable
# host at the start it exits 1, so the sandbox never opens half closed.
#
# The resolver is the nameserver of /etc/resolv.conf inside the subnet of the interface that carries the default
# route (from /proc/net/route); without one the script exits 1. The firewall may also sit on internal networks (the
# services', the model server's), each with a resolver of its own, listed in no fixed order. Each answers every name
# the firewall can see (aardvark-dns answers by who asks), but an internal one answers outside names only by
# forwarding them, which nothing promises. So this one resolver answers everything: the rules allow DNS to it alone,
# and the script's own lookups, the only ones that leave this container, ask it alone, because the script rewrites
# its resolv.conf to name it alone (keeping the search and options lines; the work container shares that file, and
# its queries go to dnsmasq whatever it names). YGG_FW_RESOLV and YGG_FW_ROUTE name other files for tests.
#
# The work container asks the same resolver the firewall asked, and a name served from a large pool (the Go
# proxy and the vulnerability databases are Google's) answers with another address from time to time, which
# the rules would not allow. So the work container is not left to ask: every DNS query of a process that is
# not root (root's are this script's own lookups) is redirected to a dnsmasq in this
# namespace, which answers from the addresses the rules allow, the hosts' and the services' alike, and asks nobody:
# no query of the work container leaves this container. A name below a service's gets the answer of a name on no
# list. The rules are swapped before the answers change.
set -eu
HOSTS="${1:?usage: egress.sh HOSTS [SERVICES]}"
SERVICES="${2:-}"
WAIT="${YGG_SERVICE_WAIT:-30}"
DNSPORT=5353
STATE="${YGG_FW_STATE:-/run/ygg-fw}"
REFRESH="${YGG_REFRESH:-300}"
RESOLV="${YGG_FW_RESOLV:-/etc/resolv.conf}"
ROUTE="${YGG_FW_ROUTE:-/proc/net/route}"
mkdir -p "$STATE"

# NET is awk that reads /proc/net/route's text: each address is the hex of its 32 bits in memory, so its last byte is
# the first octet. The default route has destination and mask 00000000 (a split route such as 0.0.0.0/1 is not one).
# A connected route has gateway 00000000: a route through a gateway is not the interface's subnet. isdef holds the
# interfaces with a default route. dev is that of the one with the lowest metric, then the first listed. holds says
# whether connected route i holds the address. POSIX awk: no bit operations, no hex.
# shellcheck disable=SC2016 # the dollars are awk's
NET='
    function hex(s,   i, n) {
      n = 0
      for (i = 1; i <= length(s); i++) n = n * 16 + index("0123456789ABCDEF", toupper(substr(s, i, 1))) - 1
      return n
    }
    function octet(h, k) { return hex(substr(h, 9 - 2 * k, 2)) }
    function band(x, y,   r, b) {
      r = 0
      for (b = 1; b < 256; b *= 2) { if (x % 2 == 1 && y % 2 == 1) r += b; x = int(x / 2); y = int(y / 2) }
      return r
    }
    function holds(i, address,   ip, k) {
      if (address !~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) return 0
      split(address, ip, ".")
      for (k = 1; k <= 4; k++) if (band(ip[k] + 0, octet(msk[i], k)) != octet(dst[i], k)) return 0
      return 1
    }
    function say(msg) { print "egress: " msg | "cat 1>&2"; close("cat 1>&2") }
    NR > 1 && $2 == "00000000" && $8 == "00000000" { isdef[$1] = 1; if (dev == "" || $7 + 0 < metric) { dev = $1; metric = $7 + 0 } }
    NR > 1 && $8 != "00000000" && $3 == "00000000" { n++; ifc[n] = $1; dst[n] = $2; msk[n] = $8 }
'

# default_resolver ROUTE RESOLV prints the first IPv4 nameserver of RESOLV that lies in a subnet connected to the
# interface of the default route in ROUTE, or fails and says why.
default_resolver() {
  awk -v resolv="$2" "$NET"'
    END {
      if (dev == "") { say("no default route in " FILENAME); exit 1 }
      while ((getline line < resolv) > 0) {
        split(line, f)
        if (f[1] != "nameserver") continue
        for (i = 1; i <= n; i++) if (ifc[i] == dev && holds(i, f[2])) { print f[2]; exit 0 }
      }
      say("no nameserver of " resolv " lies in the network of the default route (" dev ")")
      exit 1
    }' "$1"
}

# internal ROUTE NAME ADDRESSES prints those of ADDRESSES that a service or a gateway can have: in a subnet connected to
# an interface with no default route, and in none of an interface with one. It says which others were found for NAME.
internal() {
  awk -v name="$2" -v found="$3" "$NET"'
    END {
      m = split(found, a, " ")
      for (j = 1; j <= m; j++) {
        inside = 0; outside = 0
        for (i = 1; i <= n; i++) if (holds(i, a[j])) { if (ifc[i] in isdef) outside = 1; else inside = 1 }
        if (inside && !outside) print a[j]
        else say(a[j] " is no address for " name ": it is on no internal network of this sandbox")
      }
    }' "$1"
}

ns_out="$(default_resolver "$ROUTE" "$RESOLV")" || exit 1
# The script's own lookups (getent) ask the nameservers of resolv.conf in order, so the script rewrites resolv.conf
# to name ns_out alone: no lookup asks a resolver the rules drop. Written in place: the engine bind-mounts the file.
# A failed redirection of a compound command does not stop dash under set -e, so the script checks it.
kept="$(grep -E '^(search|domain|options)[[:space:]]' "$RESOLV" || true)"
{ [ -z "$kept" ] || printf '%s\n' "$kept"; echo "nameserver $ns_out"; } > "$RESOLV" ||
  { echo "egress: cannot rewrite $RESOLV" >&2; exit 1; }

# resolve prints "address host" for every IPv4 address of every host, one per line, or fails on a host with none.
resolve() {
  while read -r host; do
    [ -n "$host" ] || continue
    found="$(getent ahostsv4 "$host" | awk '{ print $1 }' | sort -u)"
    [ -n "$found" ] || { echo "egress: $host does not resolve" >&2; return 1; }
    for ip in $found; do echo "$ip $host"; done
  done < "$HOSTS"
}

# resolve_services prints "address port name" for every port of every service, or fails on a service that
# has no address on an internal network after WAIT tries. The name is looked up in the engine's own domain.
resolve_services() {
  [ -n "$SERVICES" ] && [ -s "$SERVICES" ] || return 0
  while read -r name port; do
    [ -n "$name" ] || continue
    tries=0
    while :; do
      found="$(getent ahostsv4 "$name.dns.podman." | awk '{ print $1 }' | sort -u | tr '\n' ' ')"
      found="$(internal "$ROUTE" "$name" "$found")"
      [ -n "$found" ] && break
      tries=$((tries + 1))
      if [ "$tries" -ge "$WAIT" ]; then echo "egress: service $name does not resolve" >&2; return 1; fi
      sleep 1
    done
    for ip in $found; do echo "$ip $port $name"; done
  done < "$SERVICES"
}

base() {
  # Only root sends DNS out of this namespace. The kernel redirects a flow by its first packet, and here a redirected
  # query already has dnsmasq's port: a packet to port 53 of anyone else belongs to a flow that root began. So this
  # comes before the rule for established flows. Root in a user namespace of the work container is not this root.
  for proto in udp tcp; do
    iptables -A OUTPUT -p "$proto" --dport 53 -m owner ! --uid-owner 0 -j DROP
  done
  for t in iptables ip6tables; do
    command -v "$t" >/dev/null 2>&1 || continue
    "$t" -P INPUT DROP
    "$t" -P FORWARD DROP
    "$t" -P OUTPUT DROP
    "$t" -A INPUT -i lo -j ACCEPT
    "$t" -A OUTPUT -o lo -j ACCEPT
    "$t" -A INPUT -m state --state ESTABLISHED,RELATED -j ACCEPT
    "$t" -A OUTPUT -m state --state ESTABLISHED,RELATED -j ACCEPT
  done
  iptables -A OUTPUT -p udp -d "$ns_out" --dport 53 -j ACCEPT
  iptables -A OUTPUT -p tcp -d "$ns_out" --dport 53 -j ACCEPT
  # A process that is not root asks dnsmasq, not the resolvers. The kernel keeps the output
  # interface of the route the packet had before its destination changed, so the filter does not see the
  # redirected query as loopback traffic, and the query to dnsmasq is allowed by its address and port.
  iptables -t nat -F OUTPUT
  for proto in udp tcp; do
    iptables -A OUTPUT -p "$proto" -d 127.0.0.1 --dport "$DNSPORT" -j ACCEPT
    iptables -t nat -A OUTPUT -p "$proto" --dport 53 -m owner --uid-owner 0 -j RETURN
    iptables -t nat -A OUTPUT -p "$proto" --dport 53 -j REDIRECT --to-ports "$DNSPORT"
  done
}

# answers writes the addresses dnsmasq gives, whole, in one move: the allowed hosts' ("address host" lines) and the
# services' ("address port name" lines), each address of a service once, whatever ports it has.
answers() {
  {
    printf '%s\n' "$1"
    printf '%s\n' "$2" | awk 'NF == 3 { print $1, $3 }' | sort -u
  } > "$STATE/hosts.new"
  mv "$STATE/hosts.new" "$STATE/hosts"
}

# dns_conf writes dnsmasq's configuration: it answers from the file of addresses and from nothing else, and has no
# resolver to ask. For a service's name that a query asks another type of than an address, local=/NAME/ makes the
# answer "there is none", which lets a client that asks for IPv6 go on with IPv4. Such a line is for the names below
# it too, so a second one gives those the answer of a name on no list: # is the standard servers, of which there are
# none (no-resolv).
dns_conf() {
  {
    echo "port=$DNSPORT"
    echo "listen-address=127.0.0.1"
    echo "bind-interfaces"
    echo "no-resolv"
    echo "no-hosts"
    echo "cache-size=0"
    echo "local-ttl=5"
    echo "user=nobody"
    echo "pid-file=$STATE/dnsmasq.pid"
    echo "addn-hosts=$STATE/hosts"
    if [ -n "$SERVICES" ] && [ -s "$SERVICES" ]; then
      awk '{ print $1 }' "$SERVICES" | sort -u | while read -r name; do
        [ -n "$name" ] && printf 'local=/%s/\nserver=/*.%s/#\n' "$name" "$name"
      done
    fi
  } > "$STATE/dnsmasq.conf"
}

# start_dns starts dnsmasq and waits until it says it is listening (its pid file), or gives up.
start_dns() {
  rm -f "$STATE/dnsmasq.pid"
  dnsmasq --keep-in-foreground --conf-file="$STATE/dnsmasq.conf" >&2 &
  tries=0
  while [ ! -s "$STATE/dnsmasq.pid" ]; do
    tries=$((tries + 1))
    if [ "$tries" -ge 10 ] || ! kill -0 "$!" 2>/dev/null; then echo "egress: dnsmasq did not start" >&2; return 1; fi
    sleep 1
  done
}

# apply swaps in a fresh chain of host rules: the new chain is reachable before the old one goes.
apply() {
  addrs="$(printf '%s\n' "$1" | awk '{ print $1 }' | sort -u)"
  svc="$2"
  old="$(cat "$STATE/chain" 2>/dev/null || true)"
  if [ "$old" = YGG_HOSTS_A ]; then new=YGG_HOSTS_B; else new=YGG_HOSTS_A; fi
  iptables -N "$new" 2>/dev/null || iptables -F "$new"
  for ip in $addrs; do
    iptables -A "$new" -p tcp -d "$ip" --dport 443 -j ACCEPT
  done
  while read -r ip port _; do
    [ -n "$ip" ] || continue
    iptables -A "$new" -p tcp -d "$ip" --dport "$port" -j ACCEPT
  done <<EOF
$svc
EOF
  iptables -A OUTPUT -j "$new"
  if [ -n "$old" ]; then
    iptables -D OUTPUT -j "$old"
    iptables -F "$old"
  fi
  echo "$new" > "$STATE/chain"
}

hosts="$(resolve)"
svcs="$(resolve_services)"
base
apply "$hosts" "$svcs"
answers "$hosts" "$svcs"
dns_conf
start_dns
touch "$STATE/ready"
[ "${YGG_ONCE:-}" = 1 ] && exit 0
n=0
while sleep "$REFRESH"; do
  # The rules are swapped first, then the answers: whatever dnsmasq gives out is already allowed.
  if hosts="$(resolve)" && svcs="$(resolve_services)"; then
    apply "$hosts" "$svcs"
    answers "$hosts" "$svcs"
    kill -HUP "$(cat "$STATE/dnsmasq.pid")"
  else
    echo "egress: keeping the earlier addresses" >&2
  fi
  n=$((n + 1))
  [ "$n" -ne "${YGG_MAX_REFRESH:--1}" ] || exit 0
done

#!/usr/bin/env bash
set -eo pipefail

# Replicate conntrack entries directly into the gateway Pod's kernel table.
# NAT gateways use IPv4 FTFW. Routed gateways use best-effort NOTRACK, which
# does not drop updates based on a shared sequence number across senders.
# Routed gateways can also use IPv6 multicast.
#
# Environment:
#   POD_IPS                   - addresses of the gateway subnet interface, comma-separated; the
#                               IPv4 one is used as the source of the synchronization messages.
#                               Never an EIP: EIPs move between replicas.
#   CONNTRACK_SYNC_INTERFACE  - interface the entries are synchronized over (default: eth0)
#   CONNTRACK_SYNC_GROUP      - multicast group the replicas synchronize over
#   CONNTRACK_SYNC_PORT       - UDP port the replicas synchronize over (default: 3780)
#   CONNTRACK_SYNC_ROUTED     - use dual-stack forwarding mode (default: false)
#   CONNTRACK_RESYNC_INTERVAL - seconds between two rebuilds of the internal cache from the kernel
#                               table (default: 10), see resync_loop

SYNC_INTERFACE=${CONNTRACK_SYNC_INTERFACE:-eth0}
SYNC_GROUP=${CONNTRACK_SYNC_GROUP:-}
SYNC_PORT=${CONNTRACK_SYNC_PORT:-3780}
# conntrackd -s, which the readiness probe runs, reads the default path, so the rendered
# configuration has to land there. CONNTRACKD_CONF only exists so that tests can write elsewhere.
CONNTRACKD_CONF=${CONNTRACKD_CONF:-/etc/conntrackd/conntrackd.conf}
ROUTED=${CONNTRACK_SYNC_ROUTED:-false}
PEER_READY_FILE=/run/conntrackd-peer-ready

if [ "${1:-}" = peer-ready ]; then
    # The receive counter is sampled every 10 seconds by the sidecar.
    updated=$(stat -c %Y "$PEER_READY_FILE" 2>/dev/null) || exit 1
    [ "$(( $(date +%s) - updated ))" -lt 25 ]
    exit $?
fi

SYNC_VRF=
master_if=$(ip -o link show dev "$SYNC_INTERFACE" 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "master") {print $(i+1); exit}}' || true)
master_details=
if [ -n "$master_if" ]; then
    master_details=$(ip -d link show dev "$master_if" 2>/dev/null || true)
fi
if [ -n "$master_if" ] && grep -q 'vrf table' <<< "$master_details"; then
    SYNC_VRF=$master_if
fi

if [ -z "$SYNC_GROUP" ]; then
    >&2 echo "Error: CONNTRACK_SYNC_GROUP is not set"
    exit 1
fi

if ! ip link show "$SYNC_INTERFACE" >/dev/null 2>&1; then
    >&2 echo "Error: sync interface '$SYNC_INTERFACE' not found"
    exit 1
fi

# Pick the same iptables backend as nat-gateway.sh.
iptables_cmd=$(which iptables)
if [ "$ROUTED" != true ] && iptables-legacy -t nat -S INPUT 1 2>/dev/null >/dev/null; then
    iptables_cmd=$(which iptables-legacy)
fi

SYNC_IP=
sync_group_setting="IPv4_address $SYNC_GROUP"
sync_source_setting=
sync_firewall=$iptables_cmd
if [ "$ROUTED" = true ] && [[ "$SYNC_GROUP" == *:* ]]; then
    if ! [[ "${SYNC_GROUP,,}" =~ ^ff1[3458e]:[0-9a-f:]+$ ]]; then
        >&2 echo "Error: CONNTRACK_SYNC_GROUP $SYNC_GROUP is not a non-link-local transient IPv6 multicast address"
        exit 1
    fi
    if [ -z "$(ip -6 -o addr show dev "$SYNC_INTERFACE" scope global)" ]; then
        >&2 echo "Error: no IPv6 address on sync interface '$SYNC_INTERFACE'"
        exit 1
    fi
    sync_group_setting="IPv6_address $SYNC_GROUP"
    sync_firewall=ip6tables
else
    # Exclude 224.0.0.0/24, which carries the IPv4 link-local control groups.
    if ! grep -qE '^(22[4-9]|23[0-9])\.[0-9]+\.[0-9]+\.[0-9]+$' <<< "$SYNC_GROUP" ||
       grep -qE '^224\.0\.0\.[0-9]+$' <<< "$SYNC_GROUP"; then
        >&2 echo "Error: CONNTRACK_SYNC_GROUP $SYNC_GROUP is not a usable IPv4 multicast address"
        exit 1
    fi
    # Select the IPv4 address even if the downward API lists IPv6 first.
    SYNC_IP=$(echo "${POD_IPS:-}" | tr ',' '\n' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$' | head -n1 || true)
    if [ -z "$SYNC_IP" ]; then
        SYNC_IP=$(ip -4 -o addr show dev "$SYNC_INTERFACE" | awk '{print $4}' | cut -d/ -f1 | head -n1)
    fi
    if [ -z "$SYNC_IP" ]; then
        >&2 echo "Error: no IPv4 address on sync interface '$SYNC_INTERFACE'"
        exit 1
    fi
    sync_source_setting="IPv4_interface $SYNC_IP"
fi

echo "synchronizing conntrack entries to $SYNC_GROUP (UDP port $SYNC_PORT) on $SYNC_INTERFACE"

# Insert a rule once, at the head of its chain.
function ensure_rule() {
    local command=$1 table=$2 chain=$3
    shift 3
    if ! "$command" -t "$table" -C "$chain" "$@" 2>/dev/null; then
        "$command" -t "$table" -I "$chain" "$@"
    fi
}

# The synchronization traffic has to reach the daemon whatever the gateway does with the VPC
# traffic: accept it explicitly, keep it out of the conntrack table (the entries would be
# replicated back to the peers), and out of the mangle PREROUTING chain, whose mark sends the
# traffic received on the VPC interface to the policy routing table of the external network.
ensure_rule "$sync_firewall" filter INPUT -i "$SYNC_INTERFACE" -p udp -d "$SYNC_GROUP" --dport "$SYNC_PORT" -j ACCEPT
ensure_rule "$sync_firewall" filter OUTPUT -o "$SYNC_INTERFACE" -p udp -d "$SYNC_GROUP" --dport "$SYNC_PORT" -j ACCEPT
ensure_rule "$sync_firewall" raw PREROUTING -i "$SYNC_INTERFACE" -p udp -d "$SYNC_GROUP" --dport "$SYNC_PORT" -j CT --notrack
ensure_rule "$sync_firewall" raw OUTPUT -o "$SYNC_INTERFACE" -p udp -d "$SYNC_GROUP" --dport "$SYNC_PORT" -j CT --notrack
ensure_rule "$sync_firewall" mangle PREROUTING -i "$SYNC_INTERFACE" -p udp -d "$SYNC_GROUP" --dport "$SYNC_PORT" -j ACCEPT

if [ "$ROUTED" = true ]; then
    # Routed gateways do not install NAT rules. A conntrack match registers the
    # hooks in this namespace. Omitting a target preserves the forwarding verdict.
    if [ -n "$SYNC_IP" ] || [ -n "$(ip -4 -o addr show dev "$SYNC_INTERFACE" scope global)" ]; then
        ensure_rule "$iptables_cmd" filter FORWARD -m conntrack --ctstate ESTABLISHED
    fi
    if [ -n "$(ip -6 -o addr show dev "$SYNC_INTERFACE" scope global)" ]; then
        ensure_rule ip6tables filter FORWARD -m conntrack --ctstate ESTABLISHED
    fi
fi

# A synchronized entry carries the TCP window state of the replica that created it, which does not
# match what this replica observes: without a liberal tracker the kernel marks the packets of a
# recovered flow INVALID. Both sysctls live in the network namespace shared with the gateway.
for sysctl in net.netfilter.nf_conntrack_tcp_be_liberal net.netfilter.nf_conntrack_tcp_loose; do
    if ! sysctl -w "$sysctl=1" >/dev/null 2>&1; then
        >&2 echo "WARNING: failed to set $sysctl, flows recovered from a peer may be seen as invalid"
    fi
done

sync_mode='Mode FTFW {
        DisableExternalCache on
        StartupResync on
    }'
extra_protocols=
ignored_addresses="IPv6_address ::/0
            IPv4_address $SYNC_IP"
if [ "$ROUTED" = true ]; then
    sync_mode='Mode NOTRACK {
        DisableExternalCache on
    }'
    extra_protocols='IPv6-ICMP'
    # Keep replica-local conntrack state, including BGP and BFD sessions, out
    # of the replication channel. Collect addresses from both interfaces.
    ignored_addresses=$(ip -o address show | awk '
        $3 == "inet" || $3 == "inet6" {
            split($4, address, "/")
            family = ($3 == "inet" ? "IPv4_address" : "IPv6_address")
            print family, address[1]
        }')
    rm -f "$PEER_READY_FILE"
fi

mkdir -p "$(dirname "$CONNTRACKD_CONF")"
cat > "$CONNTRACKD_CONF" <<EOF
# Generated by start-conntrackd.sh, do not edit.
Sync {
    $sync_mode

    Multicast {
        $sync_group_setting
        # conntrackd calls the UDP port of the multicast channel its group.
        Group $SYNC_PORT
        $sync_source_setting
        Interface $SYNC_INTERFACE
        SndSocketBuffer 1249280
        RcvSocketBuffer 1249280
        Checksum on
    }
}

General {
    HashSize 32768
    HashLimit 262144
    LogFile off
    Syslog off
    LockFile /var/lock/conntrackd.lock

    UNIX {
        Path /var/run/conntrackd.ctl
    }

    # A gateway tracks the flows of a whole VPC: a small netlink buffer loses events under load.
    NetlinkBufferSize 2097152
    NetlinkBufferSizeMaxGrowth 8388608

    # Filtering in kernel space drops the irrelevant events before they wake the daemon up.
    Filter From Kernelspace {
        # The protocols the gateway translates. Entries of any other protocol, SCTP and DCCP
        # included, stay local to the replica that created them.
        Protocol Accept {
            tcp
            udp
            icmp
            $extra_protocols
        }

        # Exclude replica-local connections and synchronization traffic.
        Address Ignore {
            $ignored_addresses
            IPv4_address 127.0.0.1
            $sync_group_setting
        }
    }
}
EOF

# conntrackd skips the kernel events of the entries it writes itself, so the flows a replica learns
# from its peers never enter its internal cache, and the internal cache is all it sends to a peer
# asking for a resync. A replacement Pod would then get none of the flows of the replica it
# replaces, and they would be lost at the next failover. Rebuilding the internal cache from the
# kernel table (-R) brings them in; it is local and sends nothing to the peers. A new replica asks
# its peers again (-n) once every one of them rebuilt its cache after it started, which covers the
# flows they learned between their last rebuild and its StartupResync.
RESYNC_INTERVAL=${CONNTRACK_RESYNC_INTERVAL:-10}

function resync_loop() {
    local rounds=0 received previous=0 request_resync
    while sleep "$RESYNC_INTERVAL"; do
        if ! conntrackd -C "$CONNTRACKD_CONF" -R >/dev/null 2>&1; then
            >&2 echo "WARNING: failed to rebuild the conntrackd internal cache from the kernel table"
        fi
        rounds=$((rounds + 1))
        request_resync=false
        if [ "$rounds" -eq 2 ] || { [ "$ROUTED" = true ] && [ "$rounds" -eq 1 ]; }; then
            request_resync=true
        fi
        if [ "$ROUTED" = true ]; then
            # Keepalives also advance the receive counter on a quiet channel.
            if received=$(conntrackd -C "$CONNTRACKD_CONF" -s network |
                awk '$5 == "Pckts" && $6 == "recv" {print $4}') &&
                [[ "$received" =~ ^[0-9]+$ ]]; then
                if [ "$received" -gt "$previous" ]; then
                    if [ ! -f "$PEER_READY_FILE" ]; then
                        request_resync=true
                    fi
                    touch "$PEER_READY_FILE"
                else
                    rm -f "$PEER_READY_FILE"
                fi
                previous=$received
            else
                rm -f "$PEER_READY_FILE"
            fi
        fi
        if [ "$request_resync" = true ] && ! conntrackd -C "$CONNTRACKD_CONF" -n >/dev/null 2>&1; then
            >&2 echo "WARNING: failed to request a resync from the peers"
        fi
    done
}

conntrackd_cmd=(conntrackd -C "$CONNTRACKD_CONF")
if [ -n "$SYNC_VRF" ]; then
    # Sockets created in the default VRF do not receive traffic from an interface enslaved to a VRF.
    conntrackd_cmd=(ip vrf exec "$SYNC_VRF" "${conntrackd_cmd[@]}")
fi
"${conntrackd_cmd[@]}" &
conntrackd_pid=$!
trap 'kill -TERM "$conntrackd_pid" 2>/dev/null' TERM INT
resync_loop &
resync_pid=$!

# A trapped signal interrupts wait before conntrackd exits: wait until it does.
status=0
wait "$conntrackd_pid" || status=$?
while kill -0 "$conntrackd_pid" 2>/dev/null; do
    wait "$conntrackd_pid" || status=$?
done
kill "$resync_pid" 2>/dev/null || true
exit "$status"

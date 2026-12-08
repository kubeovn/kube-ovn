#!/usr/bin/env bash
# Network interfaces configuration
#
# ============================================================================
# IMPORTANT: tc classid Format Notes (READ BEFORE MODIFYING QoS CODE!)
# ============================================================================
#
# tc uses "major:minor" format for classid (e.g., "1:100" or "1:0x64").
# The minor part interpretation varies depending on context:
#
# 1. CREATION (tc class add / tc filter add):
#    - "1:0x64" -> minor = 100 (0x64 interpreted as hex)
#    - "1:64"   -> minor = 64  (64 interpreted as decimal)
#    - ALWAYS use "1:0x..." format to ensure hex interpretation
#
# 2. DISPLAY (tc filter show / tc class show):
#    - Outputs WITHOUT 0x prefix: "flowid 1:64" (this is hex, not decimal!)
#    - "flowid 1:64" means minor = 0x64 = 100 (decimal)
#
# 3. DELETION (tc class del / tc filter del):
#    - Must match the internal representation
#    - Use "1:0x64" to delete a class created with "1:0x64"
#
# COMMON BUG PATTERN:
#   - Create class with: tc class add ... classid 1:0x64   (minor = 100)
#   - tc shows: flowid 1:64 (hex display without prefix)
#   - Wrong deletion: tc class del ... classid 1:64        (minor = 64, WRONG!)
#   - Correct deletion: tc class del ... classid 1:0x64    (minor = 100, CORRECT!)
#
# RULE: When extracting classid from tc output for deletion, ALWAYS add "0x" prefix!
#       old_classid=$(... | sed 's/flowid 1:/0x/')  # Correct!
#       Then use: tc class del ... classid 1:$old_classid
#
# ============================================================================

# Where the interface configuration is persisted. It lives in the container's
# writable layer, so a restarted vpc-nat-gw container starts without it and the
# init command has to write it again. NAT_GW_ENV_FILE only exists so that tests
# can keep the absolute system path untouched.
NAT_GW_ENV_FILE=${NAT_GW_ENV_FILE:-/etc/kube-ovn/nat-gateway.env}

# Read interfaces from persistent file
if [ -f "$NAT_GW_ENV_FILE" ]; then
    # shellcheck disable=SC1091
    source "$NAT_GW_ENV_FILE"
fi
# Default interfaces
VPC_INTERFACE=${VPC_INTERFACE:-"eth0"}
EXTERNAL_INTERFACE=${EXTERNAL_INTERFACE:-"net1"}
# Debug mode: set to "true" to enable verbose QoS debugging output
# In production, leave this as "false" to reduce log volume
QOS_DEBUG=${QOS_DEBUG:-"false"}

iptables_cmd=$(which iptables)
iptables_save_cmd=$(which iptables-save)
if iptables-legacy -t nat -S INPUT 1 2>/dev/null; then
    # use iptables-legacy for centos 7
    iptables_cmd=$(which iptables-legacy)
    iptables_save_cmd=$(which iptables-legacy-save)
fi

function show_help() {
    echo "NAT Gateway Configuration Script"
    echo ""
    echo "Environment Variables:"
    echo "  VPC_INTERFACE       - Interface connecting to VPC (default: eth0)"
    echo "  EXTERNAL_INTERFACE  - Interface connecting to external network (default: net1)"
    echo "  QOS_DEBUG           - Enable verbose QoS debugging output (default: false)"
    echo ""
    echo "Usage: $0 [COMMAND] [ARGS...]"
    echo ""
    echo "Commands:"
    echo "  init                     - Initialize iptables chains"
    echo "  subnet-route-add         - Add VPC internal routes"
    echo "  subnet-route-del         - Delete VPC internal routes"
    echo "  eip-add                  - Add external IP"
    echo "  eip-del                  - Delete external IP"
    echo "  eip-garp                 - Send gratuitous ARPs for the held external IPs"
    echo "  vip-addr-sync            - Hold exactly the given share-DNAT VIPs (Service ClusterIPs) on lo"
    echo "  vip-hairpin-add          - Add a per-identity hairpin SNAT rule for a VIP"
    echo "  vip-hairpin-del          - Delete a per-identity hairpin SNAT rule for a VIP"
    echo "  floating-ip-add          - Add floating IP mapping"
    echo "  floating-ip-del          - Delete floating IP mapping"
    echo "  dnat-add                 - Add DNAT rule"
    echo "  dnat-del                 - Delete DNAT rule"
    echo "  nft-dnat-map-add         - Add nft map-based DNAT rule (Share type)"
    echo "  nft-dnat-map-del         - Delete nft map-based DNAT rule (Share type)"
    echo "  snat-add                 - Add SNAT rule"
    echo "  snat-del                 - Delete SNAT rule"
    echo "  qos-add                  - Add QoS rule"
    echo "  qos-del                  - Delete QoS rule"
    echo "  eip-ingress-qos-add      - Add EIP ingress QoS"
    echo "  eip-egress-qos-add       - Add EIP egress QoS"
    echo "  eip-ingress-qos-del      - Delete EIP ingress QoS"
    echo "  eip-egress-qos-del       - Delete EIP egress QoS"
    echo "  get-iptables-version     - Show iptables version"
    echo ""
    echo "Examples:"
    echo "  # Use custom interfaces"
    echo "  $0 init net1, net2"
    echo ""
    echo "  # Use default interfaces (eth0,net1)"
    echo "  $0 init"
    echo ""
    echo "  # Environment variable override"
    echo "  VPC_INTERFACE=net1 EXTERNAL_INTERFACE=net2 $0 init"
}

function exec_cmd() {
    cmd=${@:1:${#}}
    $cmd
    ret=$?
    if [ $ret -ne 0 ]; then
        >&2 echo "failed to exec command \"$cmd\""
        exit $ret
    fi
}

function check_inited() {
    $iptables_save_cmd -t nat | grep SNAT_FILTER | grep SHARED_SNAT
    if [ $? -ne 0 ]; then
        >&2 echo "nat gateway not initialized"
        exit 1
    fi
}

function init() {
    interfaces=$1
    echo "init $interfaces"
    if [ -n "$interfaces" ]; then
        # First, remove all spaces around commas
        interfaces=$(echo "$interfaces" | sed 's/[[:space:]]*,[[:space:]]*/,/g')
        IFS=',' read -r -a interface_array <<< "$interfaces"
        if [ ${#interface_array[@]} -ne 2 ]; then
            >&2 echo "Error: Expected two interfaces separated by a comma (e.g., net1,net2)"
            exit 1
        fi

        # Trim any remaining leading and trailing whitespace
        VPC_INTERFACE=$(echo "${interface_array[0]}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
        EXTERNAL_INTERFACE=$(echo "${interface_array[1]}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')

        # Validate interface names are not empty after trimming
        if [ -z "$VPC_INTERFACE" ] || [ -z "$EXTERNAL_INTERFACE" ]; then
            >&2 echo "Error: Interface names cannot be empty"
            exit 1
        fi
    fi
    echo "using VPC interface: $VPC_INTERFACE"
    echo "using External interface: $EXTERNAL_INTERFACE"
    # check if interfaces exist
    if ! ip link show "$VPC_INTERFACE" >/dev/null 2>&1; then
        >&2 echo "Error: VPC interface '$VPC_INTERFACE' not found"
        exit 1
    fi
    if ! ip link show "$EXTERNAL_INTERFACE" >/dev/null 2>&1; then
        >&2 echo "Error: External interface '$EXTERNAL_INTERFACE' not found"
        exit 1
    fi
    # Store interfaces persistently
    mkdir -p "$(dirname "$NAT_GW_ENV_FILE")"
    echo "VPC_INTERFACE=$VPC_INTERFACE" > "$NAT_GW_ENV_FILE"
    echo "EXTERNAL_INTERFACE=$EXTERNAL_INTERFACE" >> "$NAT_GW_ENV_FILE"

    # run once is enough
    $iptables_save_cmd | grep DNAT_FILTER && exit 0
    # add static chain
    # this also a flag to make sure init once
    $iptables_cmd -t nat -N DNAT_FILTER

    # add static chain
    $iptables_cmd -t nat -N SNAT_FILTER
    $iptables_cmd -t nat -N EXCLUSIVE_DNAT # floatingIp DNAT
    $iptables_cmd -t nat -N EXCLUSIVE_SNAT # floatingIp SNAT
    $iptables_cmd -t nat -N SHARED_DNAT
    $iptables_cmd -t nat -N SHARED_SNAT
    $iptables_cmd -t nat -N HAIRPIN_SNAT
    $iptables_cmd -t mangle -N VPC_MARK

    $iptables_cmd -t nat -A PREROUTING -j DNAT_FILTER
    $iptables_cmd -t nat -A DNAT_FILTER -j EXCLUSIVE_DNAT
    $iptables_cmd -t nat -A DNAT_FILTER -j SHARED_DNAT

    $iptables_cmd -t nat -A POSTROUTING -j SNAT_FILTER
    $iptables_cmd -t nat -A SNAT_FILTER -j EXCLUSIVE_SNAT
    $iptables_cmd -t nat -A SNAT_FILTER -j SHARED_SNAT
    $iptables_cmd -t nat -A SNAT_FILTER -j HAIRPIN_SNAT

    $iptables_cmd -t mangle -A PREROUTING -j VPC_MARK
    $iptables_cmd -t mangle -A VPC_MARK -i "$VPC_INTERFACE" -j MARK --set-xmark 0x1/0x1

    # Load IFB kernel module for ingress QoS traffic shaping
    # IFB (Intermediate Functional Block) is required for ingress rate limiting using HTB
    # Load it early in init to detect any issues before QoS rules are applied
    echo "Loading IFB kernel module for ingress QoS support..."
    if ! modprobe ifb 2>/dev/null; then
        # Check if IFB module is already loaded
        if lsmod | grep -q "^ifb "; then
            echo "IFB kernel module already loaded"
        else
            echo "WARNING: Failed to load IFB kernel module. Ingress QoS may not work correctly."
            echo "         This is expected in some container environments. The system will attempt"
            echo "         to create IFB devices directly, which may work if the module is built-in."
        fi
    else
        echo "IFB kernel module loaded successfully"
    fi

    # Send gratuitous ARP for all the IPs on the external network interface at initialization
    # This is especially useful to update the MAC of the nexthop we announce to the BGP speaker
    # Only send ARP if there are IP addresses on the external interface (skip in no-IPAM mode)
    external_ips=$(ip -4 addr show dev $EXTERNAL_INTERFACE | awk '/inet /{print $2}' | cut -d/ -f1)
    if [ -n "$external_ips" ]; then
        echo "Sending gratuitous ARP for external IPs on $EXTERNAL_INTERFACE"
        echo "$external_ips" | xargs -n1 arping -I $EXTERNAL_INTERFACE -c 3 -U
        echo "Gratuitous ARP completed"
    else
        echo "INFO: No IP addresses on $EXTERNAL_INTERFACE, skipping gratuitous ARP (no-IPAM mode or waiting for EIP allocation)"
    fi

    # The controller records this Pod as initialized only after this command succeeds, so the
    # chains have to exist by then. The chain creation above does not go through exec_cmd, so
    # without this check a failed iptables call would still end the script with exit code 0.
    check_inited
}


function get_iptables_version() {
  exec_cmd "$iptables_cmd --version"
}

function add_vpc_internal_route() {
    # make sure inited
    check_inited
    for rule in $@
    do
        arr=(${rule//,/ })
        cidr=${arr[0]}
        nextHop=${arr[1]}

        exec_cmd "ip route replace $cidr via $nextHop dev $VPC_INTERFACE"
    done
}

function del_vpc_internal_route() {
    # make sure inited
    check_inited
    for rule in $@
    do
        arr=(${rule//,/ })
        cidr=${arr[0]}

        exec_cmd "ip route del $cidr dev $VPC_INTERFACE"
    done
}

function del_vpc_external_route() {
    # make sure inited
    check_inited
    # never do this, if deleted, will cause error

    # for rule in $@
    # do
    #     arr=(${rule//,/ })
    #     cidr=${arr[0]}
    #     exec_cmd "ip route del $cidr dev $EXTERNAL_INTERFACE"
    #     sleep 1
    #     exec_cmd "ip route del default dev $EXTERNAL_INTERFACE"
    # done
}

function add_eip() {
    # make sure inited
    check_inited
    for rule in $@
    do
        eip=${rule}
        eip_without_prefix=(${eip//\// })
        # Announce the address only when this command adds it: re-adding a held EIP is a no-op, so
        # the controller can make sure the active replica of an ActiveBackup gateway holds every
        # EIP on each reconcile. A single gratuitous ARP keeps a failover fast, the controller
        # sends more with eip-garp once the traffic has moved.
        local held=false
        if eip_held "$eip_without_prefix"; then
            held=true
        fi
        exec_cmd "ip addr replace $eip dev $EXTERNAL_INTERFACE"
        if [ "$held" = false ]; then
            exec_cmd "arping -q -I $EXTERNAL_INTERFACE -c 1 -U $eip_without_prefix"
        fi

        # Add hairpin SNAT rule for this EIP
        # This rule SNATs traffic originating from the VPC and targeting an EIP back to the same EIP
        # when it is DNAT'd and routed back to the VPC. This avoids asymmetric routing issues.
        local hairpin_rule="-m mark --mark 0x1/0x1 -o $VPC_INTERFACE -m conntrack --ctstate DNAT --ctorigdst $eip_without_prefix -j SNAT --to-source $eip_without_prefix"
        # Check if the rule already exists to maintain idempotency
        if ! $iptables_cmd -t nat -C HAIRPIN_SNAT $hairpin_rule --random-fully >/dev/null 2>&1; then
            exec_cmd "$iptables_cmd -t nat -A HAIRPIN_SNAT $hairpin_rule --random-fully"
        fi
    done

    # Use "onlink" to skip the kernel's "gateway must be directly reachable" check.
    # This allows EIPs from a different external subnet to share the NAT gateway's
    # default route, as long as the gateway is L2-reachable (same VLAN/broadcast domain).
    # When the gateway IS on the same subnet, "onlink" has no behavioral difference
    # from the non-onlink form — the forwarding path and ARP resolution are identical.
    if [ -n "$GATEWAY_V4" ]; then
        exec_cmd "ip route replace default via $GATEWAY_V4 dev $EXTERNAL_INTERFACE onlink"
    fi

    if [ -n "$GATEWAY_V6" ]; then
        exec_cmd "ip -6 route replace default via $GATEWAY_V6 dev $EXTERNAL_INTERFACE onlink"
    fi
}

# eip_held reports whether the external interface holds the given address.
function eip_held() {
    [ -n "$(ip -o addr show dev "$EXTERNAL_INTERFACE" to "$1" 2>/dev/null)" ]
}

# Send gratuitous ARPs for the given EIPs this replica holds, so that the peers whose ARP cache
# still points to a former holder of an EIP update it. EIPs not held are skipped.
function garp_eip() {
    for rule in "$@"
    do
        eip=${rule}
        eip_without_prefix=(${eip//\// })
        if eip_held "$eip_without_prefix"; then
            exec_cmd "arping -q -I $EXTERNAL_INTERFACE -c 2 -U $eip_without_prefix"
        fi
    done
}

function del_eip() {
    # Deletion is idempotent. A restarted gateway may not have initialized its
    # NAT chains yet, in which case the EIP is already absent.
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=${arr[0]}
        eip_without_prefix=(${eip//\// })
        ipCidr=`ip addr show "$EXTERNAL_INTERFACE" | grep -w "$eip" | awk '{print $2 }'`
        if [ -n "$ipCidr" ]; then
            exec_cmd "ip addr del $ipCidr dev $EXTERNAL_INTERFACE"
        fi

        # Remove hairpin SNAT rule for this EIP
        local hairpin_rule="-m mark --mark 0x1/0x1 -o $VPC_INTERFACE -m conntrack --ctstate DNAT --ctorigdst $eip_without_prefix -j SNAT --to-source $eip_without_prefix"
        # Check if the rule exists before attempting to delete it
        if $iptables_cmd -t nat -C HAIRPIN_SNAT $hairpin_rule --random-fully >/dev/null 2>&1; then
            exec_cmd "$iptables_cmd -t nat -D HAIRPIN_SNAT $hairpin_rule --random-fully"
        fi
    done
}

# ===== share-DNAT VIPs (nftable LoadBalancer services) =====
#
# A Service handled by the nft share-DNAT feature is reachable from the VPC both through its EIP
# and through its ClusterIP. Both are programmed as nft share-DNAT identities by the controller
# and both need the same local support here:
#   - the ClusterIP is held on lo (/32) so the gateway owns the VIP locally;
#   - VPC-originated traffic that was DNAT'd back into the VPC is SNAT'd to this gateway's own VPC
#     address, so the backend's reply returns to the exact instance that holds the conntrack.
#
# The SNAT source is deliberately the gateway's own address and not the VIP: with more than one
# gateway replica, a reply addressed to the VIP can be load balanced to another replica, which has
# no conntrack entry for the connection. The gateway's own address is instance-local, so the reply
# always lands on the replica that performed the DNAT. (add_eip keeps its VIP-wide rule that SNATs
# to the EIP for hand-managed EIP/FIP rules; the per-identity rules added here are more specific
# and are inserted before it, see vip_hairpin_add.)
#
# TODO: unify the hairpin SNAT source on the gateway's own VPC-side address. The HAIRPIN_SNAT chain
# currently carries two policies: add_eip/del_eip install one VIP-wide rule per EIP that SNATs to
# the EIP itself (pre-existing, and the only one a hand-managed EIP rule has), while vip_hairpin_add
# installs a per-identity rule that SNATs to the instance's own address (this feature). Only the
# second is correct when the gateway has more than one replica, because an EIP-sourced reply is
# delivered to whichever replica the VIP is routed to, which has no conntrack for the connection;
# a single-replica gateway happens to be correct either way (its VPC address is spec.lanIp).
# Unifying therefore means: build every hairpin rule with the gateway instance's VPC address as the
# source (that is what "the gateway's lanIp" is in the single-replica case, and each replica's own
# address under HA), and let that one rule shape cover the VIPs of this feature as well (including
# the ClusterIPs, which have no EIP and so get no add_eip rule today, and which is why the
# per-identity rules exist). The egress SNAT rules are not affected: EXCLUSIVE_SNAT and SHARED_SNAT
# must keep SNATing to the EIP, that is what egress NAT means.

function local_vpc_ipv4() {
    # The address the gateway uses to talk to the VPC. Each replica has its own, which is what
    # makes the hairpin SNAT instance-local.
    local ip
    ip=$(ip -4 addr show dev "$VPC_INTERFACE" 2>/dev/null | awk '/inet /{print $2}' | cut -d/ -f1 | head -1)
    if [ -z "$ip" ]; then
        echo "Error: no IPv4 address on VPC interface $VPC_INTERFACE" >&2
        return 1
    fi
    echo "$ip"
}

# The label scopes the addresses this feature owns on lo, so the sync can release the ones no
# service needs any more without touching anything else the gateway holds there.
VIP_ADDR_LABEL="lo:ko-vip"

function vip_addr_sync() {
    check_inited
    local want=" $* "
    local vip addr ip
    for vip in "$@"
    do
        if ! [[ "$vip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
            echo "Error: invalid vip in vip-addr-sync: $vip" >&2
            exit 1
        fi
    done
    # Release what the controller no longer asks for. This is the only path that removes these
    # addresses, so a VIP whose service is gone cannot outlive the next sync of its gateway.
    for addr in $(ip -4 addr show dev lo label "$VIP_ADDR_LABEL" | awk '/inet /{print $2}')
    do
        ip=${addr%/*}
        if [[ "$want" != *" $ip "* ]]; then
            exec_cmd "ip addr del $addr dev lo"
        fi
    done
    for vip in "$@"
    do
        # /32 on lo keeps the VIP from claiming a whole ClusterIP range on the VPC interface.
        if ! ip -4 addr show dev lo label "$VIP_ADDR_LABEL" | grep -qw "$vip/32"; then
            exec_cmd "ip addr add $vip/32 dev lo label $VIP_ADDR_LABEL"
        fi
    done
}

function vip_hairpin_add() {
    check_inited
    local local_ip
    local_ip=$(local_vpc_ipv4) || exit 1
    for rule in "$@"
    do
        IFS=',' read -r vip port protocol <<< "$rule"
        # The controller may pass the protocol in either case (like add_nft_dnat_map accepts);
        # the kernel only knows the lower case names.
        protocol=$(echo "$protocol" | tr '[:upper:]' '[:lower:]')
        if [ -z "$vip" ] || [ -z "$port" ] || [ -z "$protocol" ]; then
            echo "Error: invalid vip-hairpin-add rule: $rule" >&2
            exit 1
        fi
        if ! [[ "$vip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
            echo "Error: invalid vip in vip-hairpin-add rule: $vip" >&2
            exit 1
        fi
        if ! [[ "$port" =~ ^[0-9]+$ ]] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
            echo "Error: invalid port in vip-hairpin-add rule: $port" >&2
            exit 1
        fi
        case "$protocol" in
            tcp|udp) ;;
            *)
                echo "Error: invalid protocol in vip-hairpin-add rule: $protocol" >&2
                exit 1
                ;;
        esac

        # --ctorigdstport matches the destination port before DNAT rewrote it, so the rule stays
        # scoped to one service identity even though the packet's port is already the backend's.
        # The stable comment lets deletion recover the complete installed rule (including its old
        # --to-source) after the interface address changes or disappears.
        local marker="kube-ovn-vip-hairpin-$protocol-$vip-$port"
        local hairpin_rule="-m mark --mark 0x1/0x1 -o $VPC_INTERFACE -p $protocol -m conntrack --ctstate DNAT --ctorigdst $vip --ctorigdstport $port -m comment --comment $marker -j SNAT --to-source $local_ip"
        if ! $iptables_cmd -t nat -C HAIRPIN_SNAT $hairpin_rule --random-fully >/dev/null 2>&1; then
            # Insert at the head: add_eip installs a VIP-wide hairpin rule (SNAT to the EIP) that
            # would otherwise match this traffic first and SNAT it to the VIP instead.
            exec_cmd "$iptables_cmd -t nat -I HAIRPIN_SNAT 1 $hairpin_rule --random-fully"
        fi
    done
}

function vip_hairpin_del() {
    # Deletion is idempotent and does not read the current interface address. The source address
    # may have changed or disappeared since add; recover the exact installed rule by its stable
    # identity comment so stale SNAT rules cannot survive either case.
    for rule in "$@"
    do
        IFS=',' read -r vip port protocol <<< "$rule"
        protocol=$(echo "$protocol" | tr '[:upper:]' '[:lower:]')
        if [ -z "$vip" ] || [ -z "$port" ] || [ -z "$protocol" ]; then
            echo "Error: invalid vip-hairpin-del rule: $rule" >&2
            exit 1
        fi
        if ! [[ "$vip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
            echo "Error: invalid vip in vip-hairpin-del rule: $vip" >&2
            exit 1
        fi
        if ! [[ "$port" =~ ^[0-9]+$ ]] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
            echo "Error: invalid port in vip-hairpin-del rule: $port" >&2
            exit 1
        fi
        case "$protocol" in
            tcp|udp) ;;
            *)
                echo "Error: invalid protocol in vip-hairpin-del rule: $protocol" >&2
                exit 1
                ;;
        esac

        local marker="kube-ovn-vip-hairpin-$protocol-$vip-$port"
        local saved_rules saved_rule
        saved_rules=$($iptables_save_cmd -t nat | grep HAIRPIN_SNAT | grep -F -- "$marker" || true)
        while IFS= read -r saved_rule
        do
            [ -z "$saved_rule" ] && continue
            saved_rule=$(echo "$saved_rule" | sed 's/^-A //')
            saved_rule=${saved_rule//\"/}
            if ! $iptables_cmd -t nat -D $saved_rule; then
                # Another reconcile may have deleted the same rule after iptables-save.
                # Only suppress the error when the desired absent state was reached.
                if $iptables_cmd -t nat -C $saved_rule >/dev/null 2>&1; then
                    >&2 echo "failed to delete hairpin rule \"$saved_rule\""
                    exit 1
                fi
            fi
        done <<< "$saved_rules"
    done
}

function add_floating_ip() {
    # Strict validation before adding (FIP is 1:1, identity = EIP):
    # 1. If EIP rule does not exist -> create DNAT + SNAT rules
    # 2. If EIP rule exists and internalIp matches -> return success (idempotent)
    # 3. If EIP rule exists but internalIp mismatches -> return error (reject stale/conflicting data)
    #
    # iptables-save output format:
    #   -A EXCLUSIVE_DNAT -d <eip>/32 -j DNAT --to-destination <internalIp>
    #   -A EXCLUSIVE_SNAT -s <internalIp>/32 -j SNAT --to-source <eip>
    # NOTE: Current FIP CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    # make sure inited
    check_inited
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=(${arr[0]//\// })
        internalIp=${arr[1]}
        # check if DNAT rule already exists for this eip: match "-d <eip>/32"
        existingRule=$($iptables_save_cmd | grep EXCLUSIVE_DNAT | grep -w -- "-d $eip/32")
        if [ -n "$existingRule" ]; then
            # eip rule exists, check if internalIp matches: match "--to-destination <internalIp>"
            echo "$existingRule" | grep -w -- "--to-destination $internalIp" > /dev/null 2>&1 && exit 0
            # eip exists but internalIp mismatch
            echo "eip $eip already bindTo rule: $existingRule, but expected internalIp $internalIp"
            exit 1
        fi
        exec_cmd "$iptables_cmd -t nat -A EXCLUSIVE_DNAT -d $eip -j DNAT --to-destination $internalIp"
        exec_cmd "$iptables_cmd -t nat -A EXCLUSIVE_SNAT -s $internalIp -j SNAT --to-source $eip"
    done
}

function del_floating_ip() {
    # Lenient deletion (FIP is 1:1, identity = EIP): match by EIP only.
    # If the rule exists -> extract the full rule from iptables-save and delete it
    # If the rule does not exist -> treat as already deleted (no error)
    #
    # iptables-save output format:
    #   -A EXCLUSIVE_DNAT -d <eip>/32 -j DNAT --to-destination <internalIp>
    #   -A EXCLUSIVE_SNAT -s <internalIp>/32 -j SNAT --to-source <eip>
    # NOTE: Current FIP CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    # Deletion is idempotent. A restarted gateway may not have initialized its
    # NAT chains yet, in which case there is no FIP rule to remove.
    for eip in "$@"
    do
        # delete DNAT rule: match "-d <eip>/32" (/32 suffix prevents prefix match)
        # head -1: FIP is 1:1, at most one rule per EIP; guard against unexpected duplicates
        dnatRule=$($iptables_save_cmd | grep EXCLUSIVE_DNAT | grep -w -- "-d $eip/32" | head -1)
        if [ -n "$dnatRule" ]; then
            dnatRule=$(echo "$dnatRule" | sed 's/^-A //')
            exec_cmd "$iptables_cmd -t nat -D $dnatRule"
            conntrack -D -d "$eip" 2>/dev/null || true
        fi
        # delete SNAT rule: match "--to-source <eip>" (-w prevents prefix match,
        # e.g., 10.0.0.1 will not match 10.0.0.10)
        snatRule=$($iptables_save_cmd | grep EXCLUSIVE_SNAT | grep -w -- "--to-source $eip" | head -1)
        if [ -n "$snatRule" ]; then
            snatRule=$(echo "$snatRule" | sed 's/^-A //')
            exec_cmd "$iptables_cmd -t nat -D $snatRule"
        fi
    done
}

function add_snat() {
    # Validation before adding (SNAT identity = (EIP, InternalCIDR), 1:N model):
    # One EIP can serve multiple CIDRs, and one CIDR can have multiple EIPs
    # (for port exhaustion mitigation via --random-fully).
    # 1. If exact (eip, internalCIDR) pair does not exist -> create rule
    # 2. If exact (eip, internalCIDR) pair already exists -> return success (idempotent)
    #
    # iptables-save output format:
    #   -A SHARED_SNAT -s <internalCIDR> -o <ext_iface> -j SNAT --to-source <eip>
    # NOTE: Current SNAT CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    #
    # Ordering: iptables evaluates rules in a chain top-down (first-match wins).
    # When multiple SHARED_SNAT rules have overlapping CIDRs (e.g., 10.0.0.0/16 and
    # 10.0.1.0/24), the more specific rule must come first to honor longest-prefix
    # match. We therefore insert each new rule at the position right after all
    # existing rules whose prefix length is equal to or greater (more specific)
    # than the new rule's prefix, yielding a descending-prefix order in the chain.
    # make sure inited
    check_inited
    local all_shared_snat_rules
    all_shared_snat_rules=$($iptables_save_cmd -t nat | grep SHARED_SNAT)
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=(${arr[0]//\// })
        internalCIDR=${arr[1]}
        randomFullyOption=${arr[2]}
        # check if exact (eip, internalCIDR) pair already exists (idempotent)
        ruleMatch=$(echo "$all_shared_snat_rules" | grep -w -- "-s $internalCIDR" | grep -E -- "--to-source $eip(\$| )")
        if [ -n "$ruleMatch" ]; then
            continue
        fi
        # Compute insert position: 1 + number of existing SHARED_SNAT rules whose
        # source CIDR prefix length is >= new rule's prefix length. This keeps the
        # chain sorted by descending prefix length so longer/more-specific matches
        # are evaluated first. The controller normalizes bare IPv4 inputs to
        # "<ip>/32" before sending (see normalizeSnatInternalCIDR), so every
        # internalCIDR here is guaranteed to carry an explicit prefix length.
        local new_prefix=${internalCIDR##*/}
        local pos
        pos=$(echo "$all_shared_snat_rules" | awk -v p="$new_prefix" '
            /^-A SHARED_SNAT / {
                if (match($0, /-s [0-9.]+\/[0-9]+/)) {
                    s = substr($0, RSTART, RLENGTH)
                    sub(/.*\//, "", s)
                    if (s + 0 >= p + 0) n++
                }
            }
            END { print n + 1 }
        ')
        exec_cmd "$iptables_cmd -t nat -I SHARED_SNAT $pos -o $EXTERNAL_INTERFACE -s $internalCIDR -j SNAT --to-source $eip $randomFullyOption"
        # Keep the local snapshot in sync so subsequent iterations in this
        # invocation compute position correctly.
        all_shared_snat_rules="$all_shared_snat_rules
-A SHARED_SNAT -o $EXTERNAL_INTERFACE -s $internalCIDR -j SNAT --to-source $eip $randomFullyOption"
    done
}
function flush_snat_conntrack() {
    # Delete the conntrack entries that a SHARED_SNAT rule (eip, internalCIDR)
    # translated, so established flows stop being SNATed once the rule is gone.
    #
    # An entry is matched by original source in internalCIDR and reply
    # destination equal to the EIP. A FIP whose internal IP is inside
    # internalCIDR and that shares the EIP produces outbound entries with the
    # same tuple, so those sources are skipped: EXCLUSIVE_SNAT is evaluated
    # before SHARED_SNAT, so their flows belong to the FIP, not to this rule.
    local eip=$1
    local internalCIDR=$2
    local fipIps
    fipIps=$($iptables_save_cmd -t nat | grep EXCLUSIVE_SNAT | grep -E -- "--to-source $eip(\$| )" |
        sed -n 's/.* -s \([0-9.]*\)[/ ].*/\1/p' || true)
    if [ -z "$fipIps" ]; then
        conntrack -D --orig-src "$internalCIDR" --reply-dst "$eip" >/dev/null 2>&1 || true
        return 0
    fi
    # conntrack cannot exclude sources, so delete the remaining ones one by one.
    local src
    for src in $(conntrack -L --orig-src "$internalCIDR" --reply-dst "$eip" 2>/dev/null |
        awk '{for (i = 1; i <= NF; i++) if ($i ~ /^src=/) {print substr($i, 5); break}}' | sort -u || true); do
        if echo "$fipIps" | grep -qxF -- "$src"; then
            continue
        fi
        conntrack -D --orig-src "$src" --reply-dst "$eip" >/dev/null 2>&1 || true
    done
}

function del_snat() {
    # Lenient deletion (SNAT identity = (EIP, InternalCIDR)): delete the rule if
    # it exists, then flush the conntrack entries it translated. The flush also
    # runs when the rule is already gone, so a retried deletion still cleans up.
    # NOTE: Current SNAT CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    # make sure inited
    check_inited
    local all_shared_snat_rules
    all_shared_snat_rules=$($iptables_save_cmd -t nat | grep SHARED_SNAT || true)
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=(${arr[0]//\// })
        internalCIDR=${arr[1]}
        # check if already exist
        ruleMatch=$(echo "$all_shared_snat_rules" | grep -w -- "-s $internalCIDR" | grep -E -- "--to-source $eip(\$| )" | head -1 || true)
        if [ -n "$ruleMatch" ]; then
          ruleMatch=$(echo "$ruleMatch" | sed 's/^-A //')
          exec_cmd "$iptables_cmd -t nat -D $ruleMatch"
        fi
        flush_snat_conntrack "$eip" "$internalCIDR"
    done
}

# Hairpin SNAT: Enables internal VM to access another internal VM's EIP/FIP
# Packet flow when VM A (internal) accesses VM B's EIP (external IP):
# 1. VM A (10.0.1.6) -> EIP (10.1.69.216) arrives at NAT GW via VPC_INTERFACE
# 2. DNAT translates destination to VM B's internal IP (10.0.1.11)
# 3. Packet is now (src: 10.0.1.6, dst: 10.0.1.11) and routed back out VPC_INTERFACE
# 4. Without hairpin SNAT, reply from VM B goes directly to VM A (same subnet or VPC),
#    bypassing NAT GW. VM A expects reply from EIP, causing connection failure.
# 5. Hairpin SNAT translates source to EIP, ensuring symmetric return path via NAT GW.
function add_dnat() {
    # Strict validation before adding (DNAT identity = (EIP, ExternalPort, Protocol)):
    # 1. If identity does not exist -> create rule
    # 2. If identity exists and internalIp:internalPort matches -> return success (idempotent)
    # 3. If identity exists but internalIp:internalPort mismatches -> return error (reject stale/conflicting data)
    #
    # iptables-save output format:
    #   -A SHARED_DNAT -d <eip>/32 -p <protocol> -m <protocol> --dport <dport> -j DNAT --to-destination <internalIp>:<internalPort>
    # NOTE: Current DNAT CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    # make sure inited
    check_inited
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=(${arr[0]//\// })
        dport=${arr[1]}
        protocol=${arr[2]}
        internalIp=${arr[3]}
        internalPort=${arr[4]}
        # check if identity triplet (eip, dport, protocol) already exists
        existingRule=$($iptables_save_cmd | grep SHARED_DNAT | grep -w -- "-d $eip/32" | grep -w -- "-p $protocol" | grep -w "dport $dport")
        if [ -n "$existingRule" ]; then
            # identity exists, check if internalIp:internalPort matches
            echo "$existingRule" | grep -w "destination $internalIp:$internalPort" > /dev/null 2>&1 && exit 0
            # identity exists but internalIp:internalPort mismatch
            echo "dnat ($eip, $dport, $protocol) already exists: $existingRule, but expected $internalIp:$internalPort"
            exit 1
        fi
        exec_cmd "$iptables_cmd -t nat -A SHARED_DNAT -p $protocol -d $eip --dport $dport -j DNAT --to-destination $internalIp:$internalPort"
    done
}


function del_dnat() {
    # Lenient deletion (DNAT identity = (EIP, ExternalPort, Protocol)):
    # Match by identity only, ignore internalIp:internalPort.
    # If the rule exists -> extract the full rule from iptables-save and delete it
    # If the rule does not exist -> treat as already deleted (no error)
    # NOTE: Current DNAT CRD/controller path sends one rule per invocation.
    # The for-loop is currently of limited practical value.
    # TODO: Consider removing the for-loop and avoid cache optimizations driven only by loop batching.
    # make sure inited
    check_inited
    for rule in "$@"
    do
        arr=(${rule//,/ })
        eip=(${arr[0]//\// })
        dport=${arr[1]}
        protocol=${arr[2]}
        # match by identity triplet; head -1 guards against unexpected duplicates
        existingRule=$($iptables_save_cmd | grep SHARED_DNAT | grep -w -- "-d $eip/32" | grep -w -- "-p $protocol" | grep -w "dport $dport" | head -1)
        if [ -n "$existingRule" ]; then
          existingRule=$(echo "$existingRule" | sed 's/^-A //')
          exec_cmd "$iptables_cmd -t nat -D $existingRule"
          conntrack -D -d "$eip" -p "$protocol" --dport "$dport" 2>/dev/null || true
        fi
    done
}

# ===== nftables share DNAT (follows kube-proxy nftables pattern) =====
#
# Architecture (two-layer dispatch, same as kube-proxy):
#   Table: kube-ovn
#   ├── Base chain: prerouting (type nat hook prerouting priority -150)
#   │   └── Rule: ip daddr . meta l4proto . th dport vmap @service-ips
#   ├── Named vmap: service-ips
#   │   └── Elements: { vip . protocol . port : goto dnat-XXXXX }  (element-level add/delete)
#   └── Per-identity chains: dnat-XXXXX (one per vip:port:protocol)
#       └── Rule: numgen random mod N dnat to ip addr . port map { backends }
#
# The vip is the address a Service is served through: the address of the EIP a LoadBalancer
# Service publishes, or the ClusterIP the gateway holds on lo (see vip_addr_sync). Both are the
# same identity shape and are programmed by the same commands; the $eip variable names below are
# historical.
#
# Protocols: tcp and udp for now. The transport protocol is just a key field of the service map
# (inet_proto) and the port is read from the transport header (th dport), exactly like kube-proxy's
# nftables proxier, so nothing here is protocol specific -- see the TODO on util.ValidateProtocol.
#
# Atomicity: all operations use `nft -f` (single netlink batch transaction).
# When backends change, only the per-identity chain is flushed + rebuilt.
# The vmap element is stable (only added/removed when an identity is created/destroyed).
#
# Naming conventions:
#   Shell variables: UPPER_CASE
#   nft object names: lower_case (Linux/nftables convention, case-sensitive)

NFT_TABLE="kube-ovn"
NFT_SERVICES_MAP="service-ips"
# WARNING: this base chain is owned exclusively by the share-dnat feature. add_nft_dnat_map
# flushes it on every add/update and re-adds its single vmap dispatch rule, so any other rule
# injected into this chain would be silently wiped. Do NOT reuse NFT_PREROUTING_CHAIN for other
# components; add a separate chain (or a different priority hook) if new prerouting rules are needed.
NFT_PREROUTING_CHAIN="prerouting"

# Generate a per-identity chain name from eip:port:protocol.
# Uses md5 hash prefix for uniqueness (same idea as kube-proxy's hashAndTruncate).
# Tradeoff: only the first 12 hex chars (48 bits) of the md5 are used. Collision probability
# is negligible for the number of identities on a single gateway; a collision would make two
# identities share (and mutually flush) the same per-identity chain. Widen the prefix if the
# per-gateway identity count ever grows large enough for this to matter.
function nft_identity_chain_name() {
    local eip=$1 dport=$2 protocol=$3
    local hash
    hash=$(echo -n "${eip}:${dport}:${protocol}" | md5sum | cut -c1-12)
    echo "dnat-${hash}"
}

# Execute an atomic nft transaction. All arguments are nft commands (one per arg).
# Submitted as a single netlink batch via `nft -f`.
# Returns 0 on success, non-zero on failure.
function nft_transaction() {
    printf '%s\n' "$@" | nft -f -
}

# Same as nft_transaction but ignores errors (for idempotent cleanup).
function nft_transaction_ignore_errors() {
    printf '%s\n' "$@" | nft -f - 2>/dev/null || true
}

# Compute the identity hash (md5 prefix of eip:dport:protocol). This is the suffix used by
# the per-identity chain name (dnat-<idhash>) and the prefix of the per-endpoint affinity
# objects (ep-<idhash>-<bkhash>, aff-<idhash>-<bkhash>), which lets us enumerate and clean up
# only the affinity objects that belong to one identity.
function nft_identity_hash() {
    local eip=$1 dport=$2 protocol=$3
    echo -n "${eip}:${dport}:${protocol}" | md5sum | cut -c1-12
}

# Compute the per-endpoint hash (md5 prefix of ip:port). Combined with the identity hash it
# yields a stable per-backend name, so affinity state for a surviving backend is preserved
# when other backends are added or removed (kube-proxy names endpoint objects by endpoint,
# not by index, for the same reason). 16 hex chars (64 bits) keeps collisions negligible even
# for identities with thousands of backends, while still staying well under nft name limits.
function nft_backend_hash() {
    local ip=$1 port=$2
    echo -n "${ip}:${port}" | md5sum | cut -c1-16
}

# Remove per-endpoint affinity chains/sets of one identity that are no longer wanted.
# Args: idhash, keep (space-separated list of backend hashes to keep; empty removes all).
# Stale endpoint chains are unreferenced once the identity chain has been rebuilt, so they
# are safe to flush+delete here; all operations are best-effort (idempotent cleanup).
function cleanup_nft_affinity_objects() {
    local idhash=$1 keep=$2
    local obj bk

    # nft 1.0.x does not support `list chains ip <table>` or `list sets ip <table>`.
    # Enumerate the table once and select only objects owned by this identity.
    local table_dump
    table_dump=$(nft list table ip "$NFT_TABLE" 2>/dev/null || true)

    for obj in $(printf '%s\n' "$table_dump" | grep -oE "chain ep-${idhash}-[0-9a-f]+" | awk '{print $2}'); do
        bk=${obj#ep-${idhash}-}
        if ! printf ' %s ' $keep | grep -q " ${bk} "; then
            nft_transaction_ignore_errors \
                "flush chain ip $NFT_TABLE $obj" \
                "delete chain ip $NFT_TABLE $obj"
        fi
    done

    for obj in $(printf '%s\n' "$table_dump" | grep -oE "set aff-${idhash}-[0-9a-f]+" | awk '{print $2}'); do
        bk=${obj#aff-${idhash}-}
        if ! printf ' %s ' $keep | grep -q " ${bk} "; then
            nft_transaction_ignore_errors "delete set ip $NFT_TABLE $obj"
        fi
    done
}

function add_nft_dnat_map() {
    # Add or update share-type DNAT backends for a given identity.
    # Uses atomic nft transaction: ensure infrastructure + flush per-identity chain + re-add rule.
    # All nft add operations are idempotent (no-op if already exists).
    # Format: eip,dport,protocol,affinity,timeout,ip1:port1@ip2:port2@ip3:port3
    #   affinity: "none" (stateless numgen-random map) or "clientip" (per-backend affinity sets)
    #   timeout:  client-IP sticky window in seconds (only used when affinity=clientip)
    # Legacy format (eip,dport,protocol,backends) is still accepted for compatibility with an
    # older controller during a rolling upgrade; it is treated as affinity=none.
    # Backends are '@'-separated (not ';') because the rule is passed as a single argument
    # through pod-exec into a shell context, where ';' would act as a command separator.
    check_inited
    for rule in "$@"
    do
        # Detect the format by field count (backends never contain ',', they use '@'):
        # 4 fields = legacy (no affinity), 6 fields = new (affinity + timeout).
        local nfields affinity timeout
        nfields=$(awk -F',' '{print NF}' <<< "$rule")
        if [ "$nfields" -eq 4 ]; then
            IFS=',' read -r eip dport protocol backends <<< "$rule"
            affinity="none"
            timeout="0"
        elif [ "$nfields" -eq 6 ]; then
            IFS=',' read -r eip dport protocol affinity timeout backends <<< "$rule"
        else
            echo "Error: invalid nft-dnat-map rule (expected 4 or 6 fields): $rule"
            exit 1
        fi

        if [ -z "$eip" ] || [ -z "$dport" ] || [ -z "$protocol" ] || [ -z "$affinity" ] || [ -z "$backends" ]; then
            echo "Error: invalid nft-dnat-map rule: $rule"
            exit 1
        fi

        # Defense-in-depth format validation: the controller and webhook already validate
        # these fields, but the shell must not blindly interpolate values into the nft
        # transaction if an upstream check is ever bypassed (manual call / future call site).
        if ! [[ "$eip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
            echo "Error: invalid eip in nft-dnat-map rule: $eip"
            exit 1
        fi
        if ! [[ "$dport" =~ ^[0-9]+$ ]] || [ "$dport" -lt 1 ] || [ "$dport" -gt 65535 ]; then
            echo "Error: invalid external port in nft-dnat-map rule: $dport"
            exit 1
        fi
        protocol=$(echo "$protocol" | tr '[:upper:]' '[:lower:]')
        case "$protocol" in
            tcp|udp) ;;
            *)
                echo "Error: invalid protocol in nft-dnat-map rule: $protocol"
                exit 1
                ;;
        esac
        if [ "$affinity" != "none" ] && [ "$affinity" != "clientip" ]; then
            echo "Error: invalid affinity in nft-dnat-map rule: $affinity"
            exit 1
        fi
        if [ "$affinity" = "clientip" ]; then
            if ! [[ "$timeout" =~ ^[0-9]+$ ]] || [ "$timeout" -lt 1 ] || [ "$timeout" -gt 86400 ]; then
                echo "Error: invalid affinity timeout in nft-dnat-map rule: $timeout"
                exit 1
            fi
        fi

        # Parse backends and count them
        IFS='@' read -ra backend_list <<< "$backends"
        local count=${#backend_list[@]}

        if [ "$count" -eq 0 ]; then
            echo "Error: no backends specified in rule: $rule"
            exit 1
        fi

        # Map protocol name to nft inet_proto keyword (already normalized above)
        local nft_proto
        nft_proto=$protocol

        # Determine per-identity chain name and identity hash.
        # Both are computed from the protocol as the controller sent it, exactly as before (the
        # protocol is normalized to lower case earlier, for the whitelist above). A rule that
        # somehow carried an upper case protocol would previously hash differently than today, so
        # its old per-identity chain would be orphaned instead of reused; the webhook only accepts
        # the lower case names, so this is a note rather than a live concern.
        local identity_chain idhash
        identity_chain=$(nft_identity_chain_name "$eip" "$dport" "$protocol")
        idhash=$(nft_identity_hash "$eip" "$dport" "$protocol")

        # Validate backends up front (shared by both affinity modes)
        local i ip port
        for i in "${!backend_list[@]}"; do
            IFS=':' read -r ip port <<< "${backend_list[$i]}"
            if ! [[ "$ip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
                echo "Error: invalid backend ip in nft-dnat-map rule: $ip"
                exit 1
            fi
            if ! [[ "$port" =~ ^[0-9]+$ ]] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
                echo "Error: invalid backend port in nft-dnat-map rule: $port"
                exit 1
            fi
        done

        # Common infrastructure commands (idempotent): table, base chain, service vmap,
        # and the base-chain dispatch rule. The base chain is share-dnat-exclusive; flushing
        # it wipes any other rule in it (see NFT_PREROUTING_CHAIN).
        local -a cmds=(
            "add table ip $NFT_TABLE"
            "add chain ip $NFT_TABLE $NFT_PREROUTING_CHAIN { type nat hook prerouting priority -150 ; }"
            "add map ip $NFT_TABLE $NFT_SERVICES_MAP { type ipv4_addr . inet_proto . inet_service : verdict ; }"
            "flush chain ip $NFT_TABLE $NFT_PREROUTING_CHAIN"
            "add rule ip $NFT_TABLE $NFT_PREROUTING_CHAIN ip daddr . meta l4proto . th dport vmap @$NFT_SERVICES_MAP"
            "add chain ip $NFT_TABLE $identity_chain"
        )

        local keep_bkhashes=""

        if [ "$affinity" = "clientip" ]; then
            # Client-IP session affinity (kube-proxy nftables pattern):
            #   per-backend chain ep-<idhash>-<bkhash>:
            #       update @aff-<idhash>-<bkhash> { ip saddr }   # record/refresh source IP
            #       meta l4proto <proto> dnat to <ip>:<port>
            #   identity chain:
            #       ip saddr @aff-<...> goto ep-<...>            # pin known clients
            #       numgen random mod N vmap { i : goto ep-<...> }  # random for new clients
            # `add set`/`add chain` are idempotent, so surviving backends keep their affinity
            # state across backend changes; stale backends are cleaned up afterwards.
            local bkhash ep_chain aff_set
            local vmap_entries=""
            local -a ep_chains=()
            local -a bkhashes=()
            for i in "${!backend_list[@]}"; do
                IFS=':' read -r ip port <<< "${backend_list[$i]}"
                bkhash=$(nft_backend_hash "$ip" "$port")
                ep_chain="ep-${idhash}-${bkhash}"
                aff_set="aff-${idhash}-${bkhash}"
                ep_chains[$i]="$ep_chain"
                bkhashes[$i]="$bkhash"
                keep_bkhashes="$keep_bkhashes $bkhash"

                cmds+=("add set ip $NFT_TABLE $aff_set { type ipv4_addr ; flags dynamic,timeout ; timeout ${timeout}s ; }")
                cmds+=("add chain ip $NFT_TABLE $ep_chain")
                cmds+=("flush chain ip $NFT_TABLE $ep_chain")
                cmds+=("add rule ip $NFT_TABLE $ep_chain update @$aff_set { ip saddr }")
                cmds+=("add rule ip $NFT_TABLE $ep_chain meta l4proto $nft_proto dnat to ${ip}:${port}")
            done

            cmds+=("flush chain ip $NFT_TABLE $identity_chain")
            for i in "${!backend_list[@]}"; do
                cmds+=("add rule ip $NFT_TABLE $identity_chain ip saddr @aff-${idhash}-${bkhashes[$i]} goto ${ep_chains[$i]}")
                if [ -n "$vmap_entries" ]; then
                    vmap_entries="$vmap_entries, "
                fi
                vmap_entries="$vmap_entries$i : goto ${ep_chains[$i]}"
            done
            cmds+=("add rule ip $NFT_TABLE $identity_chain numgen random mod $count vmap { $vmap_entries }")
        else
            # Stateless: single per-identity rule with a numgen random dnat map.
            # (the `meta l4proto $nft_proto` match is technically redundant here, since a packet
            #  only reaches this chain via the vmap key that already selects by protocol; it is
            #  kept for parity with kube-proxy's per-service dnat rule and as an explicit guard)
            local map_entries=""
            for i in "${!backend_list[@]}"; do
                IFS=':' read -r ip port <<< "${backend_list[$i]}"
                if [ -n "$map_entries" ]; then
                    map_entries="$map_entries, "
                fi
                map_entries="$map_entries$i : $ip . $port"
            done
            cmds+=("flush chain ip $NFT_TABLE $identity_chain")
            cmds+=("add rule ip $NFT_TABLE $identity_chain meta l4proto $nft_proto dnat ip addr . port to numgen random mod $count map { $map_entries }")
        fi

        cmds+=("add element ip $NFT_TABLE $NFT_SERVICES_MAP { $eip . $nft_proto . $dport : goto $identity_chain }")

        if ! nft_transaction "${cmds[@]}"; then
            echo "Error: failed to update nft share dnat for $eip:$dport ($protocol)"
            exit 1
        fi

        # Remove affinity chains/sets for backends that no longer exist (or all of them when
        # affinity is disabled). Stale endpoint chains are unreferenced after the rebuild above.
        cleanup_nft_affinity_objects "$idhash" "$keep_bkhashes"

        echo "Updated nft share dnat: $eip:$dport ($protocol, affinity=$affinity) -> $backends (chain=$identity_chain)"
    done
}

function del_nft_dnat_map() {
    # Delete a share-type DNAT identity entirely.
    # Removes vmap element + flushes and deletes per-identity chain.
    # Format: eip,dport,protocol
    check_inited

    # Check if table exists (global precondition): if absent there is nothing to delete
    # for any rule, so return early. Kept outside the loop so a missing table does not
    # silently skip the remaining rules in a batch call.
    if ! nft list table ip $NFT_TABLE >/dev/null 2>&1; then
        echo "NFT table $NFT_TABLE does not exist, nothing to delete"
        return 0
    fi

    for rule in "$@"
    do
        IFS=',' read -r eip dport protocol <<< "$rule"

        if [ -z "$eip" ] || [ -z "$dport" ] || [ -z "$protocol" ]; then
            echo "Error: invalid nft-dnat-map identity: $rule"
            exit 1
        fi

        # Defense-in-depth format validation, matching add_nft_dnat_map: the shell must not
        # blindly interpolate values into nft delete element / conntrack if an upstream check
        # is ever bypassed (manual call / future call site).
        if ! [[ "$eip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
            echo "Error: invalid eip in nft-dnat-map identity: $eip"
            exit 1
        fi
        if ! [[ "$dport" =~ ^[0-9]+$ ]] || [ "$dport" -lt 1 ] || [ "$dport" -gt 65535 ]; then
            echo "Error: invalid external port in nft-dnat-map identity: $dport"
            exit 1
        fi
        protocol=$(echo "$protocol" | tr '[:upper:]' '[:lower:]')
        case "$protocol" in
            tcp|udp) ;;
            *)
                echo "Error: invalid protocol in nft-dnat-map identity: $protocol"
                exit 1
                ;;
        esac

        local identity_chain nft_proto idhash
        nft_proto=$protocol
        identity_chain=$(nft_identity_chain_name "$eip" "$dport" "$protocol")
        idhash=$(nft_identity_hash "$eip" "$dport" "$protocol")

        # Delete vmap element and per-identity chain.
        # These are separate operations because nft -f is transactional (all-or-nothing):
        # if the element doesn't exist, a single transaction would roll back and
        # leave the chain behind. By splitting, each step is independently idempotent.
        nft delete element ip $NFT_TABLE $NFT_SERVICES_MAP "{ $eip . $nft_proto . $dport }" 2>/dev/null || true
        nft_transaction_ignore_errors \
            "flush chain ip $NFT_TABLE $identity_chain" \
            "delete chain ip $NFT_TABLE $identity_chain"

        # Remove any per-backend client-IP affinity chains/sets belonging to this identity.
        cleanup_nft_affinity_objects "$idhash" ""

        # Clean up conntrack entries for this identity
        conntrack -D -d "$eip" -p "$nft_proto" --dport "$dport" 2>/dev/null || true

        echo "Deleted nft share dnat: $eip:$dport ($protocol) (chain=$identity_chain)"
    done
}


# Escape dots for grep regex matching (e.g., "192.168.1.1/32" -> "192\.168\.1\.1/32")
function escape_for_regex() {
    echo "$1" | sed 's/\./\\./g'
}

# Preserve backslashes when passing an escaped expression through awk -v.
# awk parses backslash escapes in -v values before evaluating the expression,
# so a grep-compatible "\." must be passed as "\\." to retain the literal dot.
function escape_for_awk_regex() {
    printf '%s\n' "$1" | sed 's/\\/\\\\/g'
}

# Convert burst value (in MB, may be decimal like 1.5) to bytes for tc command
# tc has issues parsing decimal values with unit suffixes (e.g., "1.5m" for cburst)
# By converting to bytes (integer), we avoid these parsing issues
# Args: burst_mb (value in megabytes, can be decimal)
# Returns: burst in bytes (integer)
function burst_mb_to_bytes() {
    local burst_mb=$1
    # Convert MB to bytes: multiply by 1048576 (1024*1024)
    # Use awk for floating point arithmetic
    local burst_bytes
    burst_bytes=$(awk "BEGIN {printf \"%.0f\", $burst_mb * 1048576}")
    echo "$burst_bytes"
}

# ============================================================================
# QoS Debugging and Verification Functions
# ============================================================================

# Log debug message only if QOS_DEBUG is enabled
# Args: message
function qos_debug() {
    [ "$QOS_DEBUG" = "true" ] || return 0
    echo "DEBUG: $*" >&2
}

# Dump all tc QoS rules on a device for debugging
# Args: dev (device name), label (optional description)
# Only outputs when QOS_DEBUG=true
function dump_tc_qos_rules() {
    [ "$QOS_DEBUG" != "true" ] && return 0
    local dev=$1
    local label=${2:-""}
    echo "=== TC QoS Dump: $dev ${label:+($label)} ===" >&2
    echo "--- Qdisc ---" >&2
    tc qdisc show dev "$dev" 2>/dev/null || echo "(no qdisc)" >&2
    echo "--- Classes ---" >&2
    tc class show dev "$dev" 2>/dev/null || echo "(no classes)" >&2
    echo "--- Filters (with IP) ---" >&2
    tc -p filter show dev "$dev" parent 1: 2>/dev/null || echo "(no filters)" >&2
    echo "=== End of TC QoS Dump ===" >&2
}

# Verify a tc class exists with expected rate
# Args: dev, classid_hex (e.g., "0x4586"), expected_rate (e.g., "0.5" or "10")
# Returns: 0 if verified, 1 if failed
# Only outputs debug info when QOS_DEBUG=true
function verify_tc_class_exists() {
    local dev=$1
    local classid_hex=$2
    local expected_rate=$3

    local class_output
    class_output=$(tc class show dev "$dev" classid "1:$classid_hex" 2>/dev/null)

    if [ -z "$class_output" ]; then
        echo "ERROR: Class 1:$classid_hex not found on $dev" >&2
        return 1
    fi

    # Check if rate matches (tc shows rate in various formats)
    # tc may display rates as: "10Mbit", "0.5Mbit", "500Kbit", etc.
    # Convert expected_rate to Kbit for comparison: 0.5 Mbit = 500 Kbit
    local expected_kbit
    expected_kbit=$(awk "BEGIN {printf \"%.0f\", $expected_rate * 1000}")
    if echo "$class_output" | grep -qiE "rate ${expected_rate}[Mm]bit|rate ${expected_kbit}[Kk]bit"; then
        qos_debug "Verified class 1:$classid_hex exists with rate ~${expected_rate}Mbit on $dev"
        return 0
    else
        qos_debug "Class 1:$classid_hex exists but rate may not match expected ${expected_rate}Mbit"
        qos_debug "Actual class output: $class_output"
        return 0  # Still return success as class exists
    fi
}

# Verify a tc filter exists for a specific IP
# Args: dev, ip (e.g., "192.168.1.1"), match_direction (src/dst)
# Returns: 0 if found, 1 if not found
# Only outputs debug info when QOS_DEBUG=true
function verify_tc_filter_exists() {
    local dev=$1
    local ip=$2
    local match_direction=$3

    local ip_escaped
    ip_escaped=$(escape_for_regex "$ip/32")

    local filter_output
    filter_output=$(tc -p filter show dev "$dev" parent 1: 2>/dev/null)

    if echo "$filter_output" | grep -qiE "match ip $match_direction $ip_escaped"; then
        qos_debug "Verified filter for $ip ($match_direction) exists on $dev"
        return 0
    else
        echo "ERROR: Filter for $ip ($match_direction) NOT found on $dev" >&2
        return 1
    fi
}

# ============================================================================
# End of QoS Debugging and Verification Functions
# ============================================================================

# Generate a unique classid from IP address for HTB class
# Uses all 4 octets with weighted sum to minimize collision probability
# Range: 0x1-0x7ffe (1-32766). The shared default class 1:9999 is
# hexadecimal 0x9999, so it is outside this range.
# Note: Same IP will always produce same classid (deterministic)
# Collision probability is low for typical deployments (<100 EIPs)
#
# IMPORTANT: Returns classid WITH 0x prefix (e.g., "0x4586")
# - tc commands accept 0x prefix: tc class add ... classid 1:0x4586
# - tc filter show outputs WITHOUT prefix: flowid 1:4586
# - When grep'ing tc output, strip 0x prefix first: ${classid#0x}
function ip_to_classid() {
    local ip=$1
    # Validate IP format to prevent command injection in arithmetic expansion
    if ! [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        echo "WARNING: Invalid IP format '$ip' passed to ip_to_classid. Using default classid 0x1." >&2
        echo "0x1"  # Default classid for invalid IP
        return
    fi
    IFS='.' read -r -a octets <<< "$ip"
    # Weighted hash using prime multipliers for better distribution
    # Formula ensures different IPs get different classids in most cases
    local hash=$(( (octets[0] * 251 + octets[1] * 241 + octets[2] * 239 + octets[3] * 233) % 32766 ))
    # classid range: 0x1-0x7ffe (add 1 to avoid 0)
    printf "0x%x" $((hash + 1))
}

# Find an available classid, handling collision with different IP
# Args: dev, initial_classid (hex format), target_ip (the IP we want to assign this classid to), match_direction (src/dst)
# Returns: available classid in hex format (may be same as initial if no collision or collision with same IP)
function find_available_classid() {
    local dev=$1
    local classid_hex=$2
    local target_ip=$3
    local match_direction=$4

    # Convert hex to decimal for arithmetic
    local classid=$((classid_hex))
    # tc filter show outputs classid WITHOUT 0x prefix (e.g., "flowid 1:4586")
    # Strip 0x prefix for grep matching
    local classid_no_prefix=${classid_hex#0x}

    local filter_output
    filter_output=$(tc -p filter show dev "$dev" parent 1: 2>/dev/null)
    local class_pattern="flowid 1:$classid_no_prefix([^0-9a-fA-F]|$)"

    if echo "$filter_output" | grep -qE "$class_pattern"; then
        local target_ip_escaped
        target_ip_escaped=$(escape_for_regex "$target_ip/32")
        local target_ip_awk_escaped
        target_ip_awk_escaped=$(escape_for_awk_regex "$target_ip_escaped")
        if echo "$filter_output" | awk -v class_pattern="$class_pattern" -v match_pattern="match ip $match_direction $target_ip_awk_escaped([^0-9./]|$)" '
            /flowid/ { owns_class = $0 ~ class_pattern }
            tolower($0) ~ tolower(match_pattern) && owns_class { found = 1 }
            END { exit !found }
        '; then
            printf "0x%x" $classid
            return
        fi

        # Collision with different IP - find alternative classid.
        # Ten deterministic probes bound the script latency; widen this to a
        # preloaded full-range scan only if real gateways exhaust the chain.
        local attempts=0
        while [ $attempts -lt 10 ]; do
            classid=$((classid + 3571))  # Use prime offset for better distribution
            if [ $classid -gt 32766 ]; then
                classid=$((classid - 32766))
            fi
            if [ $classid -lt 1 ]; then
                classid=1
            fi
            local new_classid_hex
            new_classid_hex=$(printf "0x%x" $classid)
            local existing
            existing=$(tc class show dev "$dev" classid 1:$new_classid_hex 2>/dev/null)
            if [ -z "$existing" ]; then
                # Found available classid
                printf "0x%x" $classid
                return
            fi
            attempts=$((attempts + 1))
        done

        echo "ERROR: no available EIP QoS classid for IP '$target_ip' on dev '$dev'" >&2
        return 1
    fi

    printf "0x%x" $classid
}

# Delete existing HTB u32 filter and class
# Args: dev, ip_escaped, match_direction, class_range (eip/natgw), priority (optional)
function delete_htb_filter_and_class() {
    local dev=$1
    local ip_escaped=$2
    local match_direction=$3
    local class_range=$4
    local priority=${5:-}

    qos_debug "delete_htb_filter_and_class called: dev=$dev, ip_escaped=$ip_escaped, match_direction=$match_direction, class_range=$class_range"

    local filter_output
    # -p: use human-readable IP format (192.168.1.1 instead of hex c0a80101)
    if ! filter_output=$(tc -p filter show dev "$dev" parent 1:); then
        echo "ERROR: failed to list QoS filters on $dev" >&2
        return 1
    fi

    qos_debug "filter_output length: ${#filter_output}"

    # Use -i for case-insensitive match (tc output may use "IP" or "ip" depending on version)
    if echo "$filter_output" | grep -qiE "match ip $match_direction $ip_escaped"; then
        qos_debug "Found matching filter for $ip_escaped on $dev"
        # Keep the flowid immediately preceding the matching IP line. A fixed number
        # of preceding lines is unsafe when multiple filters share the same priority.
        local match_pattern="match ip $match_direction $ip_escaped([^0-9./]|$)"
        local class_pattern
        case "$class_range" in
            eip) class_pattern='flowid 1:[0-7][0-9a-fA-F]*([^0-9a-fA-F]|$)' ;;
            natgw) class_pattern='flowid 1:[89a-fA-F][0-9a-fA-F]*([^0-9a-fA-F]|$)' ;;
            *) echo "ERROR: unknown QoS class range '$class_range'" >&2; return 1 ;;
        esac
        local flowid_line
        local awk_match_pattern
        awk_match_pattern=$(escape_for_awk_regex "$match_pattern")
        flowid_line=$(echo "$filter_output" | awk -v pattern="$awk_match_pattern" -v class_pattern="$class_pattern" -v priority="$priority" '
            /flowid/ {
                priority_pattern = "pref " priority "([^0-9]|$)"
                flowid = ($0 ~ class_pattern && (priority == "" || $0 ~ priority_pattern)) ? $0 : ""
            }
            tolower($0) ~ tolower(pattern) && flowid != "" { print flowid; exit }
        ')
        qos_debug "flowid_line: $flowid_line"
        # tc rewrites some requested priorities before storing them (a configured
        # priority 0 is stored as 49152), so a filter written before this
        # constraint may carry no pref matching the rule. Such a filter is only
        # accepted when it is the sole candidate for this identity, so a filter
        # belonging to a different rule is never picked up by accident.
        if [ -z "$flowid_line" ] && [ -n "$priority" ]; then
            local candidates
            candidates=$(echo "$filter_output" | awk -v pattern="$awk_match_pattern" -v class_pattern="$class_pattern" '
                /flowid/ { flowid = ($0 ~ class_pattern) ? $0 : "" }
                tolower($0) ~ tolower(pattern) && flowid != "" { print flowid }
            ')
            if [ "$(printf '%s\n' "$candidates" | grep -c .)" -eq 1 ]; then
                flowid_line=$candidates
                qos_debug "Single filter matches this identity without a matching pref: $flowid_line"
            fi
        fi
        [ -n "$flowid_line" ] || return 0
        local old_handle old_prio old_classid
        old_handle=$(echo "$flowid_line" | grep -oE 'fh [0-9a-f:]+' | awk '{print $2}')
        old_prio=$(echo "$flowid_line" | grep -oE 'pref [0-9]+' | awk '{print $2}')
        # tc filter show outputs classid WITHOUT 0x prefix (e.g., "flowid 1:4586")
        # Add 0x prefix so tc class del interprets it as hex (tc accepts 0x prefix)
        old_classid=$(echo "$flowid_line" | grep -oE 'flowid 1:[0-9a-fA-F]+' | sed 's/flowid 1:/0x/')
        qos_debug "Extracted - old_handle=$old_handle, old_prio=$old_prio, old_classid=$old_classid"
        if [ -z "$old_handle" ] || [ -z "$old_prio" ] || [ -z "$old_classid" ]; then
            echo "ERROR: failed to parse QoS filter identity for $ip_escaped on $dev" >&2
            return 1
        fi
        qos_debug "Deleting filter: tc filter del dev $dev parent 1: prio $old_prio handle $old_handle u32"
        if ! tc filter del dev "$dev" parent 1: prio "$old_prio" handle "$old_handle" u32; then
            echo "ERROR: failed to delete QoS filter for $ip_escaped on $dev" >&2
            return 1
        fi
        qos_debug "Deleting class: tc class del dev $dev classid 1:$old_classid"
        if ! tc class del dev "$dev" classid 1:"$old_classid" 2>/dev/null; then
            echo "WARNING: failed to delete orphan QoS class 1:$old_classid on $dev" >&2
        fi

    else
        qos_debug "No matching filter found for pattern 'match ip $match_direction $ip_escaped' on $dev"
    fi
}

# Delete existing HTB matchall filter and class by its fixed target classid.
# Args:
#   dev: network device name
#   target_classid: classid of the matchall rule to delete
#
# Note: tc requires filter to be deleted BEFORE its associated class can be deleted.
#   This function first deletes the exact filter (if found), then the class.
function delete_htb_matchall_filter_and_class() {
    local dev=$1
    local target_classid=${2:-}
    if [ -z "$target_classid" ]; then
        qos_debug "delete_htb_matchall_filter_and_class called without a target classid on $dev; skipping"
        return
    fi

    local filter_output
    if ! filter_output=$(tc filter show dev "$dev" parent 1:); then
        echo "ERROR: failed to list matchall filters on $dev" >&2
        return 1
    fi

    local target_no_prefix=${target_classid#0x}
    local flowid_line
    # Multiple matchall filters can coexist on the same parent, so only the
    # filter whose flowid is exactly the requested classid may be removed.
    flowid_line=$(echo "$filter_output" | grep -iE "flowid 1:${target_no_prefix}([^0-9a-fA-F]|$)" | head -1)
    qos_debug "delete_htb_matchall_filter_and_class: target=$target_classid, flowid_line=$flowid_line"
    if [ -n "$flowid_line" ]; then
        local old_handle old_prio
        # matchall filter uses "handle 0xNNNN" format, not "fh" like u32 filters
        old_handle=$(echo "$flowid_line" | grep -oE 'handle 0x[0-9a-fA-F]+' | sed 's/handle //')
        old_prio=$(echo "$flowid_line" | grep -oE 'pref [0-9]+' | awk '{print $2}')
        if [ -z "$old_handle" ] || [ -z "$old_prio" ]; then
            echo "ERROR: failed to parse matchall filter identity for class $target_classid on $dev" >&2
            return 1
        fi
        qos_debug "Deleting matchall filter: tc filter del dev $dev parent 1: prio $old_prio handle $old_handle matchall"
        if ! tc filter del dev "$dev" parent 1: prio "$old_prio" handle "$old_handle" matchall; then
            echo "ERROR: failed to delete matchall filter for class $target_classid on $dev" >&2
            return 1
        fi
    fi

    local class_output
    if ! class_output=$(tc class show dev "$dev" classid 1:"$target_classid"); then
        echo "ERROR: failed to list matchall class $target_classid on $dev" >&2
        return 1
    fi
    if [ -n "$class_output" ] && ! tc class del dev "$dev" classid 1:"$target_classid"; then
        echo "ERROR: failed to delete matchall class $target_classid on $dev" >&2
        return 1
    fi
}

# Get or create the IFB device name for a given interface
# IFB (Intermediate Functional Block) allows ingress traffic shaping using HTB
# by redirecting ingress traffic to the IFB device and applying egress shaping there
function get_ifb_device() {
    local dev=$1
    echo "ifb-${dev}"
}

# Setup IFB device for ingress traffic shaping
# This creates the IFB device and sets up the redirect from the physical interface
function setup_ifb_device() {
    local dev=$1
    local ifb_dev
    ifb_dev=$(get_ifb_device "$dev")

    # IFB module should already be loaded during init phase
    # Create IFB device if it doesn't exist
    if ! ip link show "$ifb_dev" >/dev/null 2>&1; then
        if ! ip link add "$ifb_dev" type ifb; then
            >&2 echo "failed to create IFB device $ifb_dev (is IFB kernel module loaded?)"
            exit 1
        fi
    fi

    # Set txqueuelen to 1000 (same as physical interface) to prevent queue overflow
    # Default qlen=32 is too small and causes packet drops during traffic bursts
    # This is critical for ingress QoS to work properly
    ip link set "$ifb_dev" txqueuelen 1000

    # Bring up the IFB device
    if ! ip link set "$ifb_dev" up; then
        >&2 echo "failed to bring up IFB device $ifb_dev"
        exit 1
    fi

    # Setup ingress qdisc on the physical interface to redirect traffic to IFB
    tc qdisc add dev "$dev" ingress 2>/dev/null || true

    # The HTB root and the default class 1:9999 on the IFB device are owned by
    # ensure_qos_root, which every caller runs right after this function.

    # Add redirect action from physical interface ingress to IFB
    # Check if redirect filter already exists
    local existing_redirect
    existing_redirect=$(tc filter show dev "$dev" parent ffff: 2>/dev/null | grep -c "mirred" || true)
    if [ "$existing_redirect" -eq 0 ]; then
        # Redirect all ingress traffic to IFB device
        # Use lowest priority (65535, highest number = lowest priority) so it runs after all other filters
        if ! tc filter add dev "$dev" parent ffff: protocol all prio 65535 u32 match u32 0 0 action mirred egress redirect dev "$ifb_dev"; then
            >&2 echo "failed to add redirect filter from $dev to $ifb_dev"
            exit 1
        fi
    fi

    echo "$ifb_dev"
}

# Reconcile the HTB root qdisc and the default class 1:9999 on a device. Both
# are shared by every QoS rule on that device, so this only ever creates or
# refreshes them and never touches a per-rule class.
# Args: dev
function ensure_qos_root() {
    local dev=$1
    if ! tc qdisc show dev "$dev" | grep -q "htb 1:"; then
        exec_cmd "tc qdisc replace dev $dev root handle 1: htb default 9999"
    fi
    exec_cmd "tc class replace dev $dev parent 1: classid 1:9999 htb rate 10000mbit ceil 10000mbit"
}

# Delete IFB filter and class for a specific IP
# Args: ifb_dev, ip_escaped (regex-escaped IP/32), match_direction (src/dst)
function delete_ifb_filter_and_class() {
    local ifb_dev=$1
    local ip_escaped=$2
    local match_direction=$3

    # Reuse the HTB deletion logic since IFB uses HTB.
    delete_htb_filter_and_class "$ifb_dev" "$ip_escaped" "$match_direction" eip
}

# EIP-level ingress QoS using IFB + HTB (TCP-friendly, queues instead of drops)
# Caller: controller via execNatGwRules(gwPod, natGwEipIngressQoSAdd, rules)
# Flow: external --> $EXTERNAL_INTERFACE --> ingress redirect --> IFB --> HTB class --> internal
#
# Parameter count: 4 fields (comma-separated)
# Format: "ip,priority,rate,burst"
#
# Field definitions:
#   arr[0] ip       - pure IPv4 address without CIDR suffix (e.g., "192.168.1.1")
#   arr[1] priority - filter priority (lower = higher precedence)
#   arr[2] rate     - rate limit in Mbit/s (supports decimals, e.g., "1.5")
#   arr[3] burst    - burst size in MB (supports decimals, e.g., "1.5")
#
# Example: "172.21.0.23,2,25,25"
#
# Why IFB + HTB instead of police:
# - police drops packets exceeding the rate limit, which is very unfriendly to TCP
# - HTB queues packets and applies backpressure, allowing TCP to adapt smoothly
# - This results in actual throughput close to the configured rate limit
function eip_ingress_qos_add() {
    qos_debug "eip_ingress_qos_add called with args: $@"
    for rule in $@
    do
        arr=(${rule//,/ })
        local v4ip=${arr[0]}      # 172.21.0.23
        local priority=${arr[1]} # 2
        local rate=${arr[2]}     # Mbit/s
        local burst=${arr[3]}    # MB
        local dev="$EXTERNAL_INTERFACE"
        local matchDirection="dst"

        qos_debug "Processing ingress QoS rule - v4ip=$v4ip, priority=$priority, rate=$rate, burst=$burst, dev=$dev"

        local ifb_dev
        ifb_dev=$(setup_ifb_device "$dev")
        ensure_qos_root "$ifb_dev"
        qos_debug "IFB device = $ifb_dev"

        # Replace cannot update an existing u32 filter on all supported tc versions.
        local v4ip_escaped
        v4ip_escaped=$(escape_for_regex "$v4ip/32")
        delete_ifb_filter_and_class "$ifb_dev" "$v4ip_escaped" "$matchDirection" || return 1

        # Generate classid for this IP (reuse the same function as egress)
        local initial_classid
        initial_classid=$(ip_to_classid "$v4ip")
        local classid
        classid=$(find_available_classid "$ifb_dev" "$initial_classid" "$v4ip" "$matchDirection") || return 1
        qos_debug "classid for $v4ip = $classid (initial was $initial_classid)"

        # Convert burst from MB to bytes (handles decimal values like 1.5)
        local burst_bytes
        burst_bytes=$(burst_mb_to_bytes "$burst")
        qos_debug "burst_bytes = $burst_bytes (from burst=$burst MB)"

        # Dump tc state BEFORE creating new rules (helps diagnose if old rules were deleted)
        dump_tc_qos_rules "$ifb_dev" "BEFORE creating ingress QoS for $v4ip"

        # Create HTB class with rate limiting on IFB device
        # rate: guaranteed bandwidth, ceil: maximum bandwidth (same for hard limit)
        # burst/cburst: use bytes to avoid tc parsing issues with decimal MB values
        qos_debug "Creating class: tc class replace dev $ifb_dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"
        exec_cmd "tc class replace dev $ifb_dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"

        # Add fq_codel as leaf qdisc for better handling of bursty traffic
        # fq_codel provides:
        # 1. Fair queuing - prevents single flow from monopolizing bandwidth
        # 2. Active Queue Management (AQM) - drops/marks packets before queue is full
        # 3. Reduced bufferbloat - maintains low latency under load
        # This is critical for ingress QoS where traffic arrives at line rate (e.g., 36 Gbps)
        # and needs to be rate-limited to much lower speeds (e.g., 1.5 Mbps)
        # Without fq_codel, the default pfifo_fast queue fills instantly, causing massive packet loss
        # and TCP congestion collapse
        # Use 'replace' instead of 'add' to make this idempotent (avoid "Exclusivity flag" error)
        exec_cmd "tc qdisc replace dev $ifb_dev parent 1:$classid fq_codel"

        # Create filter to classify traffic matching dst IP (ingress to this EIP) to this class
        qos_debug "Creating filter: tc filter replace dev $ifb_dev parent 1: protocol ip prio $priority handle $classid u32 match ip $matchDirection $v4ip/32 flowid 1:$classid"
        exec_cmd "tc filter replace dev $ifb_dev parent 1: protocol ip prio $priority handle $classid u32 match ip $matchDirection $v4ip/32 flowid 1:$classid"

        # Verify the rules were created correctly
        qos_debug "Verifying ingress QoS rules for $v4ip..."
        if ! verify_tc_class_exists "$ifb_dev" "$classid" "$rate"; then
            echo "ERROR: Failed to verify ingress class for $v4ip on $ifb_dev" >&2
        fi
        if ! verify_tc_filter_exists "$ifb_dev" "$v4ip" "$matchDirection"; then
            echo "ERROR: Failed to verify ingress filter for $v4ip on $ifb_dev" >&2
        fi

        # Dump tc state AFTER creating new rules
        dump_tc_qos_rules "$ifb_dev" "AFTER creating ingress QoS for $v4ip"
    done
}

# EIP-level egress QoS using HTB class (TCP-friendly, queues instead of drops)
# Caller: controller via execNatGwRules(gwPod, natGwEipEgressQoSAdd, rules)
#
# Parameter count: 4 fields (comma-separated)
# Format: "ip,priority,rate,burst"
#
# Field definitions:
#   arr[0] ip       - pure IPv4 address without CIDR suffix (e.g., "192.168.1.1")
#   arr[1] priority - filter priority (lower = higher precedence)
#   arr[2] rate     - rate limit in Mbit/s (supports decimals, e.g., "1.5")
#   arr[3] burst    - burst size in MB (supports decimals, e.g., "1.5")
#
# Example: "172.21.0.23,2,25,25"
#
# Flow: internal --> $EXTERNAL_INTERFACE --> HTB class --> external
function eip_egress_qos_add() {
    qos_debug "eip_egress_qos_add called with args: $@"
    for rule in $@
    do
        arr=(${rule//,/ })
        local v4ip=${arr[0]}      # 172.21.0.23
        local priority=${arr[1]} # 2
        local rate=${arr[2]}     # Mbit/s
        local burst=${arr[3]}    # MB
        local dev="$EXTERNAL_INTERFACE"

        qos_debug "Processing egress QoS rule - v4ip=$v4ip, priority=$priority, rate=$rate, burst=$burst, dev=$dev"

        ensure_qos_root "$dev"

        # Replace cannot update an existing u32 filter on all supported tc versions.
        local v4ip_escaped
        v4ip_escaped=$(escape_for_regex "$v4ip/32")
        delete_htb_filter_and_class "$dev" "$v4ip_escaped" "src" eip || return 1

        # ip_to_classid returns classid WITH 0x prefix (e.g., "0x4586")
        # find_available_classid also returns WITH 0x prefix
        local initial_classid
        initial_classid=$(ip_to_classid "$v4ip")
        local classid
        classid=$(find_available_classid "$dev" "$initial_classid" "$v4ip" "src") || return 1
        qos_debug "classid for $v4ip = $classid (initial was $initial_classid)"

        # Convert burst from MB to bytes (handles decimal values like 1.5)
        local burst_bytes
        burst_bytes=$(burst_mb_to_bytes "$burst")
        qos_debug "burst_bytes = $burst_bytes (from burst=$burst MB)"

        # Dump tc state BEFORE creating new rules (helps diagnose if old rules were deleted)
        dump_tc_qos_rules "$dev" "BEFORE creating egress QoS for $v4ip"

        # Create HTB class with rate limiting
        # rate: guaranteed bandwidth, ceil: maximum bandwidth (same for hard limit)
        # burst/cburst: use bytes to avoid tc parsing issues with decimal MB values
        qos_debug "Creating class: tc class replace dev $dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"
        exec_cmd "tc class replace dev $dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"

        # Add fq_codel as leaf qdisc for better handling of bursty traffic
        # This provides fair queuing and active queue management for egress traffic
        # Use 'replace' instead of 'add' to make this idempotent
        exec_cmd "tc qdisc replace dev $dev parent 1:$classid fq_codel"

        # Create filter to classify traffic matching src IP to this class
        # tc u32 match requires CIDR format, so append /32 for single IP
        exec_cmd "tc filter replace dev $dev parent 1: protocol ip prio $priority handle $classid u32 match ip src $v4ip/32 flowid 1:$classid"

        # Verify the rules were created correctly
        qos_debug "Verifying egress QoS rules for $v4ip..."
        if ! verify_tc_class_exists "$dev" "$classid" "$rate"; then
            echo "ERROR: Failed to verify egress class for $v4ip on $dev" >&2
        fi
        if ! verify_tc_filter_exists "$dev" "$v4ip" "src"; then
            echo "ERROR: Failed to verify egress filter for $v4ip on $dev" >&2
        fi

        # Dump tc state AFTER creating new rules
        dump_tc_qos_rules "$dev" "AFTER creating egress QoS for $v4ip"
    done
}

# Generate a unique classid for qos_add egress HTB class
# Range: 0x8000-0xfffe (32768-65534) - reserved for NatGw-level QoS
# Uses hex format for tc compatibility and avoids collision with ip_to_classid (0x1-0x7fff)
#
# IMPORTANT: Returns classid WITH 0x prefix (e.g., "0x8000")
# - tc commands accept 0x prefix: tc class add ... classid 1:0x8000
# - tc filter show outputs WITHOUT prefix: flowid 1:8000
# - When grep'ing tc output, strip 0x prefix first: ${classid#0x}
function cidr_to_classid() {
    local cidr=$1
    local priority=$2
    # For matchall (empty cidr), use a fixed classid based on priority
    # Range: 0xff00-0xfffe (65280-65534, reserved for matchall rules)
    if [ -z "$cidr" ]; then
        local matchall_classid=$((65280 + (priority % 255)))
        printf "0x%x" $matchall_classid
        return
    fi
    local ip=${cidr%%/*}
    # Validate IP format to prevent command injection in arithmetic expansion
    if ! [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        echo "WARNING: Invalid IP format '$ip' in CIDR '$cidr' passed to cidr_to_classid. Using a default classid." >&2
        printf "0x%x" $((32768 + (priority % 255)))  # Default classid for invalid IP
        return
    fi
    IFS='.' read -r -a octets <<< "$ip"
    # Use weighted sum with different primes than ip_to_classid
    local hash=$(( (octets[0] * 11 + octets[1] * 13 + octets[2] * 17 + octets[3] * 19) % 32511 ))
    # Range: 0x8000-0xfeff, excluding shared default class 0x9999.
    local classid=$((hash + 32768))
    if [ "$classid" -eq $((0x9999)) ]; then
        classid=$((0xfeff))
    fi
    printf "0x%x" $classid
}

# Find an available classid for NatGw-level QoS, handling collision with different CIDR
# Args: dev, initial_classid, target_cidr, match_direction, priority
# Returns: available classid in hex format (may be the initial class for the same rule)
# Note: This function handles the 0x8000-0xfeff range (NatGw QoS)
function find_available_classid_for_cidr() {
    local dev=$1
    local classid_hex=$2
    local target_cidr=$3
    local match_direction=$4
    local priority=$5

    # Convert hex to decimal for arithmetic
    local classid=$((classid_hex))
    # tc filter show outputs classid WITHOUT 0x prefix (e.g., "flowid 1:8000")
    # Strip 0x prefix for grep matching
    local classid_no_prefix=${classid_hex#0x}

    local filter_output
    filter_output=$(tc -p filter show dev "$dev" parent 1: 2>/dev/null)
    local class_pattern="flowid 1:$classid_no_prefix([^0-9a-fA-F]|$)"

    if echo "$filter_output" | grep -qE "$class_pattern"; then
        local target_cidr_escaped
        target_cidr_escaped=$(escape_for_regex "$target_cidr")
        local target_cidr_awk_escaped
        target_cidr_awk_escaped=$(escape_for_awk_regex "$target_cidr_escaped")
        if echo "$filter_output" | awk -v class_pattern="$class_pattern" -v match_pattern="match ip $match_direction $target_cidr_awk_escaped([^0-9./]|$)" -v priority="$priority" '
            /flowid/ {
                same_rule = $0 ~ class_pattern && $0 ~ ("pref " priority "([^0-9]|$)")
            }
            tolower($0) ~ tolower(match_pattern) && same_rule { found = 1 }
            END { exit !found }
        '; then
            printf "0x%x" $classid
            return
        fi

        # Collision with different CIDR - find alternative classid.
        # Range: 0x8000-0xfeff (32768-65279, avoids matchall range 0xff00-0xfffe).
        # Ten deterministic probes bound the script latency; widen this to a
        # preloaded full-range scan only if real gateways exhaust the chain.
        local attempts=0
        while [ $attempts -lt 10 ]; do
            classid=$((classid + 3571))  # Use prime offset for better distribution
            if [ $classid -gt 65279 ]; then
                classid=$((classid - 32512))  # Wrap around within range
            fi
            if [ $classid -lt 32768 ]; then
                classid=32768
            fi
            if [ "$classid" -eq $((0x9999)) ]; then
                classid=$((classid + 1))
            fi

            local new_classid_hex
            new_classid_hex=$(printf "0x%x" $classid)
            local existing
            existing=$(tc class show dev "$dev" classid 1:$new_classid_hex 2>/dev/null)
            if [ -z "$existing" ]; then
                # Found available classid
                printf "0x%x" $classid
                return
            fi
            attempts=$((attempts + 1))
        done

        echo "ERROR: no available NAT gateway QoS classid for CIDR '$target_cidr' on dev '$dev'" >&2
        return 1
    fi

    printf "0x%x" $classid
}

# NatGw-level QoS for interface or IP range
# Caller: controller via execNatGwRules(gwPod, QoSAdd, rules)
#
# Parameter count: 9 fields (comma-separated)
# Format: "direction,dev,priority,classifierType,matchType,matchDirection,cidr,rate,burst"
#
# Field definitions:
#   arr[0] direction       - "ingress" or "egress"
#   arr[1] dev             - network device name (e.g., "net1")
#   arr[2] priority        - filter priority (lower = higher precedence), also used for classid calculation
#   arr[3] classifierType  - "u32" (match specific IP) or "matchall" (all traffic on device)
#   arr[4] matchType       - always "ip" for u32, empty for matchall
#   arr[5] matchDirection  - "src" or "dst" for u32, empty for matchall
#   arr[6] cidr            - IP with /32 suffix (e.g., "192.168.1.1/32") for u32, empty for matchall
#   arr[7] rate            - rate limit in Mbit/s (supports decimals, e.g., "1.5")
#   arr[8] burst           - burst size in MB (supports decimals, e.g., "1.5")
#
# Examples:
#   u32 filter:     "egress,net1,2,u32,ip,dst,192.168.1.1/32,25,25"
#   matchall filter: "egress,net1,3,matchall,,,,30,30"
function qos_add() {
    for rule in $@
    do
        IFS=',' read -r -a arr <<< "$rule"
        local qdiscType=${arr[0]}        # ingress|egress
        local dev=${arr[1]}              # net1
        local priority=${arr[2]}         # 2, 3, etc.
        local classifierType=${arr[3]}   # u32|matchall
        local matchType=${arr[4]}        # ip (or empty for matchall)
        local matchDirection=${arr[5]}   # src|dst (or empty for matchall)
        local cidr=${arr[6]}             # 192.168.1.1/32 (or empty for matchall)
        local rate=${arr[7]}             # Mbit/s
        local burst=${arr[8]}            # MB

        if [ "$qdiscType" == "ingress" ]; then
            # Ingress: use IFB + HTB for TCP-friendly traffic shaping
            local ifb_dev
            ifb_dev=$(setup_ifb_device "$dev")
            ensure_qos_root "$ifb_dev"

            # cidr_to_classid returns classid WITH 0x prefix (e.g., "0x8000")
            local initial_classid=$(cidr_to_classid "$cidr" "$priority")
            local classid

            if [ "$classifierType" == "u32" ]; then
                local cidr_escaped
                cidr_escaped=$(escape_for_regex "$cidr")
                delete_htb_filter_and_class "$ifb_dev" "$cidr_escaped" "$matchDirection" natgw "$priority" || return 1
                classid=$(find_available_classid_for_cidr "$ifb_dev" "$initial_classid" "$cidr" "$matchDirection" "$priority") || return 1
            elif [ "$classifierType" == "matchall" ]; then
                classid=$initial_classid
                delete_htb_matchall_filter_and_class "$ifb_dev" "$classid" || return 1
            fi

            # Convert burst from MB to bytes (handles decimal values like 1.5)
            local burst_bytes
            burst_bytes=$(burst_mb_to_bytes "$burst")

            # Create HTB class on IFB
            exec_cmd "tc class replace dev $ifb_dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"

            # Add fq_codel as leaf qdisc for better handling of bursty traffic
            # Use 'replace' instead of 'add' to make this idempotent
            exec_cmd "tc qdisc replace dev $ifb_dev parent 1:$classid fq_codel"

            # Create filter on IFB
            if [ "$classifierType" == "u32" ]; then
                exec_cmd "tc filter replace dev $ifb_dev parent 1: protocol ip prio $priority handle $classid u32 match $matchType $matchDirection $cidr flowid 1:$classid"
            elif [ "$classifierType" == "matchall" ]; then
                exec_cmd "tc filter replace dev $ifb_dev parent 1: protocol ip prio $priority handle $classid matchall flowid 1:$classid"
            fi

        elif [ "$qdiscType" == "egress" ]; then
            # Egress: use HTB class (queue packets instead of dropping)
            ensure_qos_root "$dev"

            # cidr_to_classid returns classid WITH 0x prefix (e.g., "0x8000")
            local initial_classid=$(cidr_to_classid "$cidr" "$priority")
            local classid

            if [ "$classifierType" == "u32" ]; then
                local cidr_escaped
                cidr_escaped=$(escape_for_regex "$cidr")
                delete_htb_filter_and_class "$dev" "$cidr_escaped" "$matchDirection" natgw "$priority" || return 1
                classid=$(find_available_classid_for_cidr "$dev" "$initial_classid" "$cidr" "$matchDirection" "$priority") || return 1
            elif [ "$classifierType" == "matchall" ]; then
                classid=$initial_classid
                delete_htb_matchall_filter_and_class "$dev" "$classid" || return 1
            fi

            # Convert burst from MB to bytes (handles decimal values like 1.5)
            local burst_bytes
            burst_bytes=$(burst_mb_to_bytes "$burst")

            # Create HTB class
            exec_cmd "tc class replace dev $dev parent 1: classid 1:$classid htb rate ${rate}mbit ceil ${rate}mbit burst ${burst_bytes} cburst ${burst_bytes}"

            # Add fq_codel as leaf qdisc for better handling of bursty traffic
            # Use 'replace' instead of 'add' to make this idempotent
            exec_cmd "tc qdisc replace dev $dev parent 1:$classid fq_codel"

            # Create filter
            if [ "$classifierType" == "u32" ]; then
                exec_cmd "tc filter replace dev $dev parent 1: protocol ip prio $priority handle $classid u32 match $matchType $matchDirection $cidr flowid 1:$classid"
            elif [ "$classifierType" == "matchall" ]; then
                exec_cmd "tc filter replace dev $dev parent 1: protocol ip prio $priority handle $classid matchall flowid 1:$classid"
            fi
        fi
    done
}

# Delete NatGw-level QoS rule
# Caller: controller via execNatGwRules(gwPod, QoSDel, rules)
#
# Parameter count: 7 fields (comma-separated)
# Format: "direction,dev,priority,classifierType,matchType,matchDirection,cidr"
#
# Field definitions:
#   arr[0] direction       - "ingress" or "egress"
#   arr[1] dev             - network device name (e.g., "net1")
#   arr[2] priority        - filter priority, used for classid calculation
#   arr[3] classifierType  - "u32" (match specific IP) or "matchall" (all traffic on device)
#   arr[4] matchType       - always "ip" for u32, empty for matchall (unused but kept for API compatibility)
#   arr[5] matchDirection  - "src" or "dst" for u32, empty for matchall
#   arr[6] cidr            - IP with /32 suffix (e.g., "192.168.1.1/32") for u32, empty for matchall
#
# Note: rate and burst are NOT needed for deletion (only 7 fields vs 9 for add)
#
# Examples:
#   u32 filter:     "egress,net1,2,u32,ip,dst,192.168.1.1/32"
#   matchall filter: "egress,net1,3,matchall,,,"
function qos_del() {
    for rule in $@
    do
        IFS=',' read -r -a arr <<< "$rule"
        local qdiscType=${arr[0]}        # ingress|egress
        local dev=${arr[1]}              # net1
        local priority=${arr[2]}         # 2, 3, etc.
        local classifierType=${arr[3]}   # u32|matchall
        # arr[4] matchType - always "ip" for u32, unused but kept for API compatibility
        local matchDirection=${arr[5]}   # src|dst (or empty for matchall)
        local cidr=${arr[6]}             # 192.168.1.1/32 (or empty for matchall)

        if [ "$qdiscType" == "ingress" ]; then
            # Ingress rules are on IFB device
            local ifb_dev
            ifb_dev=$(get_ifb_device "$dev")

            # Check if IFB device exists and has HTB qdisc
            if ! ip link show "$ifb_dev" >/dev/null 2>&1; then
                continue
            fi
            if ! tc qdisc show dev "$ifb_dev" | grep -q "htb 1:"; then
                continue
            fi

            if [ "$classifierType" == "u32" ]; then
                local cidr_escaped
                cidr_escaped=$(escape_for_regex "$cidr")
                delete_htb_filter_and_class "$ifb_dev" "$cidr_escaped" "$matchDirection" natgw "$priority" || return 1
            elif [ "$classifierType" == "matchall" ]; then
                delete_htb_matchall_filter_and_class "$ifb_dev" "$(cidr_to_classid "$cidr" "$priority")" || return 1
            fi
        elif [ "$qdiscType" == "egress" ]; then
            # Ensure HTB root qdisc exists
            if ! tc qdisc show dev "$dev" | grep -q "htb 1:"; then
                continue
            fi

            if [ "$classifierType" == "u32" ]; then
                local cidr_escaped
                cidr_escaped=$(escape_for_regex "$cidr")
                delete_htb_filter_and_class "$dev" "$cidr_escaped" "$matchDirection" natgw "$priority" || return 1
            elif [ "$classifierType" == "matchall" ]; then
                delete_htb_matchall_filter_and_class "$dev" "$(cidr_to_classid "$cidr" "$priority")" || return 1
            fi
        fi
    done
}

# Delete EIP-level ingress QoS rule
# Caller: controller via execNatGwRules(gwPod, natGwEipIngressQoSDel, rules)
#
# Parameter count: 1 field
# Format: "ip"
#
# Field definitions:
#   arr[0] ip - pure IPv4 address without CIDR suffix (e.g., "192.168.1.1")
#
# Example: "172.21.0.23"
#
# Note: Only IP is needed for deletion (rate/burst/priority not required)
function eip_ingress_qos_del() {
    for rule in $@
    do
        arr=(${rule//,/ })
        local v4ip=${arr[0]}  # 172.21.0.23
        local matchDirection="dst"
        local dev="$EXTERNAL_INTERFACE"
        local ifb_dev
        ifb_dev=$(get_ifb_device "$dev")

        # Check if IFB device exists and has HTB qdisc
        if ! ip link show "$ifb_dev" >/dev/null 2>&1; then
            continue
        fi
        if ! tc qdisc show dev "$ifb_dev" | grep -q "htb 1:"; then
            continue
        fi

        # Use helper function to delete HTB filter and class by IP match on IFB
        local v4ip_escaped
        v4ip_escaped=$(escape_for_regex "$v4ip/32")
        delete_ifb_filter_and_class "$ifb_dev" "$v4ip_escaped" "$matchDirection" || return 1
    done
}

# Delete EIP-level egress QoS rule
# Caller: controller via execNatGwRules(gwPod, natGwEipEgressQoSDel, rules)
#
# Parameter count: 1 field
# Format: "ip"
#
# Field definitions:
#   arr[0] ip - pure IPv4 address without CIDR suffix (e.g., "192.168.1.1")
#
# Example: "172.21.0.23"
#
# Note: Only IP is needed for deletion (rate/burst/priority not required)
function eip_egress_qos_del() {
    for rule in $@
    do
        arr=(${rule//,/ })
        local v4ip=${arr[0]}  # 172.21.0.23
        local dev="$EXTERNAL_INTERFACE"

        # Ensure HTB root qdisc exists before trying to delete
        if ! tc qdisc show dev "$dev" | grep -q "htb 1:"; then
            continue
        fi

        # Use helper function to delete HTB filter and class by IP match
        local v4ip_escaped
        v4ip_escaped=$(escape_for_regex "$v4ip/32")
        delete_htb_filter_and_class "$dev" "$v4ip_escaped" "src" eip || return 1
    done
}


opt=$1
shift
case $opt in
    init)
        # get user interfaces if provided from input
        # Use "$*" so manual invocations like `init net1, net2` (with whitespace
        # after the comma, as documented in show_help) get re-joined into a single
        # comma-separated argument. Controller-driven calls always pass a single
        # pre-joined arg, so behavior is unchanged for them.
        init "$*"
        ;;
    subnet-route-add)
        echo "subnet-route-add $*"
        add_vpc_internal_route "$@"
        ;;
    subnet-route-del)
        echo "subnet-route-del $*"
        del_vpc_internal_route "$@"
        ;;
    eip-add)
        echo "eip-add $*"
        add_eip "$@"
        ;;
    eip-del)
        echo "eip-del $*"
        del_eip "$@"
        ;;
    eip-garp)
        echo "eip-garp $*"
        garp_eip "$@"
        ;;
    vip-addr-sync)
        echo "vip-addr-sync $*"
        vip_addr_sync "$@"
        ;;
    vip-hairpin-add)
        echo "vip-hairpin-add $*"
        vip_hairpin_add "$@"
        ;;
    vip-hairpin-del)
        echo "vip-hairpin-del $*"
        vip_hairpin_del "$@"
        ;;
    dnat-add)
        echo "dnat-add $*"
        add_dnat "$@"
        ;;
    dnat-del)
        echo "dnat-del $*"
        del_dnat "$@"
        ;;
    nft-dnat-map-add)
        echo "nft-dnat-map-add $*"
        add_nft_dnat_map "$@"
        ;;
    nft-dnat-map-del)
        echo "nft-dnat-map-del $*"
        del_nft_dnat_map "$@"
        ;;
    snat-add)
        echo "snat-add $*"
        add_snat "$@"
        ;;
    snat-del)
        echo "snat-del $*"
        del_snat "$@"
        ;;
    floating-ip-add)
        echo "floating-ip-add $*"
        add_floating_ip "$@"
        ;;
    floating-ip-del)
        echo "floating-ip-del $*"
        del_floating_ip "$@"
        ;;
    get-iptables-version)
        echo "get-iptables-version $*"
        get_iptables_version "$@"
        ;;
    check-inited)
        # Exit status is the answer: 0 when this Pod holds the chains the data plane needs.
        check_inited
        ;;
    help|--help|-h)
        show_help
        ;;
    eip-ingress-qos-add)
        echo "eip-ingress-qos-add $*"
        eip_ingress_qos_add "$@"
        ;;
    eip-egress-qos-add)
        echo "eip-egress-qos-add $*"
        eip_egress_qos_add "$@"
        ;;
    eip-ingress-qos-del)
        echo "eip-ingress-qos-del $*"
        eip_ingress_qos_del "$@"
        ;;
    eip-egress-qos-del)
        echo "eip-egress-qos-del $*"
        eip_egress_qos_del "$@"
        ;;
    qos-add)
        echo "qos-add $*"
        qos_add "$@"
        ;;
    qos-del)
        echo "qos-del $*"
        qos_del "$@"
        ;;
    *)
        echo "Unknown command: $opt"
        echo ""
        show_help
        exit 1
        ;;
esac

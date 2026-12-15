#!/usr/bin/env bash
# wan-bridge.sh: puts the wired uplink on br-wan with its MAC, address and routes,
# or reverts. Sourced by setup.sh; returns 0 always. Test seams: WB_SYS, WB_ETC,
# WB_BACKUP_ROOT, WB_REVERT_SECS, WB_CHECK_SECS, WB_CHECK_TRIES.

WB_SYS="${WB_SYS:-/sys}"
WB_ETC="${WB_ETC:-/etc}"
WB_BRIDGE="br-wan"
WB_BACKUP_ROOT="${WB_BACKUP_ROOT:-/var/lib/spinifex/hostnet-backup}"
WB_CHECK_SECS="${WB_CHECK_SECS:-30}"
WB_REVERT_SECS="${WB_REVERT_SECS:-90}"
# The timer must outlast the apply step and its checks, or it reverts a good change.
if [ "$WB_REVERT_SECS" -lt $((WB_CHECK_SECS + 30)) ]; then
    WB_REVERT_SECS=$((WB_CHECK_SECS + 30))
fi
WB_PROBE_URL="${WB_PROBE_URL:-https://install.mulgadc.com}"
WB_DOCS="https://docs.mulgadc.com/docs/host-network-setup#bridge-setup-physical-network-wiring"
WB_NAT_DOCS="https://docs.mulgadc.com/docs/external-connectivity-modes"

wb_say() { echo "  [wan-bridge] $*"; }

# The device of the route the kernel uses, not the first default route listed:
# a host can carry a lower-priority default on a dead link (Jetson l4tbr0).
wb_uplink() {
    ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="dev"){print $(i+1); exit}}'
}

# The NIC of the first default route, which setup-ovn.sh takes as the uplink.
wb_first_default() {
    ip -4 route show default 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="dev"){print $(i+1); exit}}'
}

wb_default_metric() {
    ip -4 route show default dev "$1" 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="metric"){print $(i+1); exit}}'
}

wb_gateway() {
    ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="via"){print $(i+1); exit}}'
}

# IPv4 routes on the NIC other than its connected subnet, as "dest gateway".
wb_routes() {
    ip -4 route show dev "$1" 2>/dev/null | awk '$0 !~ /proto kernel/ {via="-"; for(i=2;i<NF;i++) if($i=="via") via=$(i+1); print $1, via}'
}

# Static IPv6 routes of the NIC; kernel and RA routes come back on their own.
wb_routes6() {
    ip -6 route show dev "$1" 2>/dev/null | awk '$0 !~ /proto (kernel|ra)/ {via="-"; for(i=2;i<NF;i++) if($i=="via") via=$(i+1); print $1, via}'
}

# The ports sshd listens on (22 when none are found), as an ss filter.
wb_ssh_filter() {
    local ports p f=""
    ports=$(ss -Htlnp 2>/dev/null | awk '/"sshd"/ {n=split($4,a,":"); print a[n]}' | sort -u)
    for p in ${ports:-22}; do f="${f:+$f or }sport = :$p"; done
    echo "( $f )"
}

# Peers of established SSH sessions that reach this host through the NIC,
# as "peer gateway". sudo drops SSH_CONNECTION, so read the sockets.
wb_ssh_peers() {
    local nic="$1" peer dev via
    { ss -Htn4 state established "$(wb_ssh_filter)" 2>/dev/null | awk '{print $4}'
      ss -Htn6 state established "$(wb_ssh_filter)" 2>/dev/null | awk '{print $4}' | sed -n 's/^\[::ffff:\([0-9.]*\)\]\(:[0-9]*\)$/\1\2/p'
      [ -n "${SSH_CONNECTION:-}" ] && echo "${SSH_CONNECTION%% *}:0"
    } | sed -n 's/^\(\[::ffff:\)\{0,1\}\([0-9.]*\)\]\{0,1\}:[0-9]*$/\2/p' | sort -u |
    while read -r peer; do
        [ -n "$peer" ] || continue
        dev=$(ip -4 route get "$peer" 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="dev"){print $(i+1); exit}}')
        [ "$dev" = "$nic" ] || continue
        via=$(ip -4 route get "$peer" 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="via"){print $(i+1); exit}}')
        echo "$peer ${via:--}"
    done
}

# True when any IPv6 SSH session is open: the checks are IPv4 only, and the
# route to a peer does not show which link carries its socket.
wb_ipv6_ssh_on() {
    { ss -Htn6 state established "$(wb_ssh_filter)" 2>/dev/null | awk '{print $4}' | sed -n 's/^\[\(.*\)\]:[0-9]*$/\1/p'
      case "${SSH_CONNECTION%% *}" in *:*) echo "${SSH_CONNECTION%% *}" ;; esac
    } | grep -v '^::ffff:' | grep -q .
}

wb_is_bridge() {
    [ -d "$WB_SYS/class/net/$1/bridge" ] && return 0
    command -v ovs-vsctl >/dev/null 2>&1 && ovs-vsctl br-exists "$1" 2>/dev/null
}

wb_uevent() {
    sed -n "s/^$2=//p" "$WB_SYS/class/net/$1/uevent" 2>/dev/null
}

wb_is_wireless() {
    local nic="$1"
    [ -e "$WB_SYS/class/net/$nic/wireless" ] && return 0
    [ -e "$WB_SYS/class/net/$nic/phy80211" ] && return 0
    case "$(wb_uevent "$nic" DEVTYPE)" in wlan|wwan) return 0 ;; esac
    case "$nic" in wl*|ww*|ppp*) return 0 ;; esac
    return 1
}

# A wired NIC that exists but has no link, for the "connect it" hint.
wb_unplugged_wired() {
    local d nic
    for d in "$WB_SYS"/class/net/*; do
        nic=$(basename "$d")
        [ -e "$d/device" ] || continue
        wb_is_wireless "$nic" && continue
        [ "$(cat "$d/carrier" 2>/dev/null)" = "0" ] || continue
        echo "$nic"
        return 0
    done
    return 1
}

wb_cloud_vendor() {
    local v
    v="$(cat "$WB_SYS/class/dmi/id/sys_vendor" "$WB_SYS/class/dmi/id/product_name" 2>/dev/null | tr '\n' ' ')"
    # Azure by its chassis tag: "Microsoft Corporation" alone is also an on-premises Hyper-V VM.
    if [ "$(cat "$WB_SYS/class/dmi/id/chassis_asset_tag" 2>/dev/null)" = "7783-7084-3265-9085-8269-3286-77" ]; then
        echo "Microsoft Azure"; return 0
    fi
    case "$v" in
        *"Amazon EC2"*|*Google*|*OracleCloud*|*DigitalOcean*|*Hetzner*|*Exoscale*|*Vultr*|*Linode*|*Akamai*|*Scaleway*)
            echo "$v" | sed 's/ *$//'
            return 0 ;;
    esac
    return 1
}

# Every active ruleset: nftables, and iptables through both the nft and the legacy backend.
# firewalld binds each interface to a zone; on a NetworkManager host the bridge
# takes the zone of the NIC, so firewalld's own table follows the move.
wb_firewalld_follows() {
    command -v firewall-cmd >/dev/null 2>&1 && [ "$(firewall-cmd --state 2>/dev/null)" = running ] && wb_nm_manages "$1"
}

# WB_FW_ZONE=<zone> leaves out only firewalld's dispatch of the NIC to that zone, in
# its *_ZONES chains (iifname/oifname "nic" goto <table>_<HOOK>_<zone>).
wb_firewall_rules() {
    local c
    if command -v nft >/dev/null 2>&1; then
        if [ -n "${WB_FW_ZONE:-}" ] && [ -n "${WB_FW_NIC:-}" ]; then
            nft list ruleset 2>/dev/null | awk -v nic="$WB_FW_NIC" -v zone="$WB_FW_ZONE" '
                /^table inet firewalld /{fw=1} fw && /^}/{fw=0}
                fw && $1=="chain" {ch=$2}
                fw && ch ~ /_ZONES$/ && ($1=="iifname" || $1=="oifname") && ($2==nic || $2=="\"" nic "\"") && ($3=="goto" || $3=="jump") && NF==4 && $4 ~ ("^[a-z]+_[A-Z]+_" zone "$") {next}
                {print}'
        else
            nft list ruleset 2>/dev/null
        fi
    fi
    for c in iptables-save ip6tables-save iptables-legacy-save ip6tables-legacy-save; do
        command -v "$c" >/dev/null 2>&1 && "$c" 2>/dev/null
    done
    return 0
}

# Prints why the active rules cannot be read: a loaded netfilter module with no tool
# to list it, or a tool that fails. An unread ruleset is never taken as empty.
wb_firewall_unverified() {
    if [ -d "$WB_SYS/module/nf_tables" ]; then
        command -v nft >/dev/null 2>&1 || { echo "nf_tables is loaded but nft is not installed"; return 0; }
        nft list ruleset >/dev/null 2>&1 || { echo "nft cannot list the ruleset"; return 0; }
    fi
    if [ -d "$WB_SYS/module/ip_tables" ] && ! command -v iptables-legacy-save >/dev/null 2>&1 && ! command -v iptables-save >/dev/null 2>&1; then
        echo "ip_tables is loaded but iptables-save is not installed"; return 0
    fi
    return 1
}

# True when a firewall rule could match the NIC by name, a wildcard included
# (nft "eno*", iptables eno+). Any token that matches counts: a skip is safe.
wb_firewall_names() {
    local nic="$1" tok
    wb_firewall_rules | tr -s ' \t{},"!' '\n' | sort -u |
    while read -r tok; do
        case "$tok" in
            "$nic") echo hit; break ;;
            *'*'|*+)
                case "$nic" in "${tok%[*+]}"*) echo hit; break ;; esac ;;
        esac
    done | grep -q hit
}

# True when a firewall rule matches an interface by something other than its name
# (group, kind, type, bridge name or port), which moving the uplink can change.
wb_firewall_iface_attrs() {
    wb_firewall_rules | grep -qE '(i|o)if(group|kind|type)|(i|o)br(name|iport|vproto|pvid)|devgroup|physdev|--(src|dst)-group'
}

wb_nm_manages() {
    command -v nmcli >/dev/null 2>&1 || return 1
    systemctl is-active --quiet NetworkManager 2>/dev/null || return 1
    local state
    state=$(nmcli -g GENERAL.STATE device show "$1" 2>/dev/null)
    case "$state" in
        *externally*) return 1 ;;
        100*) return 0 ;;
    esac
    return 1
}

# netplan owns the NIC when netplan lists it under ethernets by name. A DHCP or
# static stanza is moved when it has only the keys below.
wb_netplan_names() {
    command -v netplan >/dev/null 2>&1 || return 1
    netplan get ethernets 2>/dev/null | grep -q "^$1:"
}

# Keys that move from the NIC to the bridge; netplan cannot clear a list from a
# later file, so the apply step removes them from the NIC's own file.
WB_NETPLAN_MOVED="addresses routes nameservers gateway4 gateway6"
WB_NETPLAN_OTHER="${WB_NETPLAN_OTHER:-/run/netplan /lib/netplan /usr/lib/netplan}"

wb_netplan_has() {
    local v
    v=$(netplan get "ethernets.$1.$2" 2>/dev/null)
    [ -n "$v" ] && [ "$v" != null ]
}

# Prints the first thing that stops the move, or nothing when the stanza can move.
wb_netplan_blocker() {
    local key keys
    command -v netplan >/dev/null 2>&1 || { echo "no netplan command"; return; }
    keys=$(netplan get "ethernets.$1" 2>/dev/null | awk -F: '/^[a-z]/{print $1}')
    [ -n "$keys" ] || { echo "empty stanza"; return; }
    for key in $keys; do
        case "$key" in
            dhcp4|dhcp6|match|set-name|optional|dhcp-identifier|wakeonlan|mtu|accept-ra|renderer|link-local|ipv6-privacy|dhcp4-overrides|dhcp6-overrides|addresses|routes|nameservers|gateway4|gateway6) ;;
            *) echo "$key"; return ;;
        esac
    done
    if netplan get "ethernets.$1.routes" 2>/dev/null | grep -qE '^[[:space:]-]*table:'; then
        echo "routes with a table"; return
    fi
    if [ "$(netplan get "ethernets.$1.dhcp4" 2>/dev/null)" != "true" ] && ! wb_netplan_has "$1" addresses; then
        echo "no dhcp4 and no addresses"; return
    fi
    # netplan set rewrites the file that defines a key, so every netplan file must be
    # a regular file in the backed-up directory.
    local k f d moves=no
    for k in $WB_NETPLAN_MOVED; do wb_netplan_has "$1" "$k" && moves=yes; done
    [ "$moves" = yes ] || return 0
    for f in "$WB_ETC"/netplan/*.yaml; do
        if [ -L "$f" ]; then echo "$f is a symlink"; return; fi
    done
    for d in $WB_NETPLAN_OTHER; do
        for f in "$d"/*.yaml; do
            if [ -e "$f" ] || [ -L "$f" ]; then echo "$f is a netplan file outside $WB_ETC/netplan"; return; fi
        done
    done
}

wb_ifupdown_method() {
    awk -v nic="$1" '$1=="iface" && $2==nic && $3=="inet" {print $4; exit}' "$WB_ETC/network/interfaces" 2>/dev/null
}

# Prints nm | netplan | ifupdown, or a reason on stderr.
wb_owner() {
    local nic="$1" owners=""
    wb_nm_manages "$nic" && owners="$owners nm"
    if wb_netplan_names "$nic"; then
        case "$owners" in *nm*) ;; *) owners="$owners netplan" ;; esac
    fi
    [ -n "$(wb_ifupdown_method "$nic")" ] && owners="$owners ifupdown"
    owners="${owners# }"
    case "$owners" in
        nm|netplan|ifupdown) echo "$owners"; return 0 ;;
        "") echo "no network tool that this installer supports manages $nic (NetworkManager, netplan or ifupdown)" >&2 ;;
        *) echo "more than one network tool manages $nic ($owners)" >&2 ;;
    esac
    return 1
}

# Prints nothing and returns 0 when the case is clear; else prints the reason.
# A policy rule is safe to keep unless it names the NIC or looks up a table with a
# route on the NIC: after the move that route points at a port with no address.
# Rules that match by source address follow the address to the bridge.
wb_rule_blocker() {
    local nic="$1" fam rules r t
    for fam in 4 6; do
        rules=$(ip -$fam rule show 2>/dev/null)
        r=$(printf '%s\n' "$rules" | grep -E "(iif|oif) $nic( |\$)|suppress_ifgroup" | head -1)
        if [ -n "$r" ]; then echo "$r"; return 0; fi
        for t in $(printf '%s\n' "$rules" | awk '{for(i=1;i<NF;i++) if($i=="lookup"||$i=="table") print $(i+1)}' | sort -u); do
            case "$t" in local|main|default|253|254|255) continue ;; esac
            if ip -$fam route show table "$t" 2>/dev/null | grep -qE "dev $nic( |\$)"; then
                echo "IPv$fam table $t has a route on $nic"; return 0
            fi
        done
    done
    return 1
}

wb_why_not() {
    local nic="$1" n why
    if [ ! -e "$WB_SYS/class/net/$nic/device" ]; then
        echo "$nic is not a physical NIC"; return 1
    fi
    case "$(wb_uevent "$nic" DEVTYPE)" in
        vlan|bond|bridge) echo "$nic is a $(wb_uevent "$nic" DEVTYPE)"; return 1 ;;
    esac
    if [ -e "$WB_SYS/class/net/$nic/master" ]; then
        echo "$nic is already a port of $(basename "$(readlink "$WB_SYS/class/net/$nic/master")")"; return 1
    fi
    if [ -e "$WB_SYS/class/net/$WB_BRIDGE" ]; then
        echo "$WB_BRIDGE exists but is not the uplink"; return 1
    fi
    n=$(ip -4 -o addr show dev "$nic" 2>/dev/null | wc -l)
    if [ "$n" -ne 1 ]; then
        echo "$nic has $n IPv4 addresses (this installer copies exactly one)"; return 1
    fi
    # A global IPv6 address that is not from SLAAC or DHCPv6 is static, and the checks are IPv4 only.
    if ip -6 -o addr show dev "$nic" scope global 2>/dev/null | grep -qv dynamic; then
        echo "$nic has a static IPv6 address, which this installer does not move"; return 1
    fi
    if why=$(wb_rule_blocker "$nic"); then
        echo "a policy routing rule uses $nic ($why)"; return 1
    fi
    if wb_ipv6_ssh_on; then
        echo "an IPv6 SSH session is open, and this installer checks IPv4 only"; return 1
    fi
    local f
    for f in "$WB_ETC/NetworkManager/conf.d/90-spinifex-br-wan.conf" "$WB_ETC/netplan/60-spinifex-br-wan.yaml"; do
        if [ -e "$f" ] || [ -L "$f" ]; then echo "$f exists already"; return 1; fi
    done
    if [ "$(wb_first_default)" != "$nic" ]; then
        echo "the first default route does not use $nic, the NIC of the route to the internet"; return 1
    fi
    if command -v nmcli >/dev/null 2>&1 && nmcli -g NAME connection show 2>/dev/null | grep -qx -e "$WB_BRIDGE" -e "$WB_BRIDGE-port-$nic"; then
        echo "a NetworkManager connection named $WB_BRIDGE exists already"; return 1
    fi
    local fwr
    if fwr=$(wb_firewall_unverified); then
        echo "the firewall rules cannot be checked ($fwr)"; return 1
    fi
    local fwz="" pz
    if wb_firewalld_follows "$nic"; then
        fwz=$(firewall-cmd --get-zone-of-interface="$nic" 2>/dev/null)
        pz=$(wb_nm_get "$(wb_nm_active_uuid "$nic")" connection.zone)
        if [ -n "$pz" ] && [ "$pz" != "$fwz" ]; then
            echo "the live firewalld zone of $nic ($fwz) differs from its NetworkManager zone ($pz)"; return 1
        fi
    fi
    if WB_FW_ZONE=$fwz WB_FW_NIC=$nic wb_firewall_names "$nic"; then
        echo "a firewall rule names $nic, and it would stop matching on $WB_BRIDGE"; return 1
    fi
    if WB_FW_ZONE=$fwz WB_FW_NIC=$nic wb_firewall_names "$WB_BRIDGE"; then
        echo "a firewall rule names $WB_BRIDGE, and it would start to match the uplink traffic"; return 1
    fi
    if WB_FW_ZONE=$fwz WB_FW_NIC=$nic wb_firewall_iface_attrs; then
        echo "a firewall rule matches interfaces by group, kind, type or bridge, and $WB_BRIDGE differs from $nic in those"; return 1
    fi
    local cloud
    if cloud=$(wb_cloud_vendor); then
        echo "this host is a public cloud VM ($cloud); a cloud network drops guest MAC addresses, so use nat mode: $WB_NAT_DOCS"; return 1
    fi
    local owner
    owner=$(wb_owner "$nic" 2>&1) || { echo "$owner"; return 1; }
    if [ "$owner" = nm ]; then
        local uuid
        uuid=$(wb_nm_active_uuid "$nic")
        if [ -n "$(wb_nm_get "$uuid" ipv4.routing-rules)$(wb_nm_get "$uuid" ipv6.routing-rules)" ]; then
            echo "the NetworkManager profile of $nic has routing rules, which the bridge does not copy"; return 1
        fi
    fi
    if [ "$owner" = nm ] && [ -n "$(wb_nm_get "$(wb_nm_active_uuid "$nic")" 802-1x.eap)" ]; then
        echo "$nic uses 802.1X, which this installer does not move"; return 1
    fi
    if [ "$owner" = ifupdown ] && grep -qE '^[[:space:]]*wpa-' "$WB_ETC/network/interfaces" 2>/dev/null; then
        echo "ifupdown uses 802.1X (wpa- options), which this installer does not move"; return 1
    fi
    if [ "$owner" = netplan ] && n=$(wb_netplan_blocker "$nic") && [ -n "$n" ]; then
        echo "netplan gives $nic a config that this installer does not move ($n)"; return 1
    fi
    if [ "$owner" = ifupdown ] && awk -v nic="$nic" '$1=="iface" && $2==nic && $3=="inet6" {f=1} END {exit !f}' "$WB_ETC/network/interfaces" 2>/dev/null; then
        echo "ifupdown gives $nic an inet6 config, which this installer does not move"; return 1
    fi
    if [ "$owner" = ifupdown ]; then
        case "$(wb_ifupdown_method "$nic")" in
            dhcp|static) ;;
            *) echo "ifupdown configures $nic with inet $(wb_ifupdown_method "$nic")"; return 1 ;;
        esac
    fi
    return 0
}

wb_render_netplan() {
    local nic="$1" mac="$2" metric="${3:-}"
    cat <<EOF
# Written by the Spinifex installer: $nic is a port of $WB_BRIDGE, which keeps
# the MAC address and the address config of $nic.
network:
  version: 2
  ethernets:
    $nic:
      dhcp4: false
      dhcp6: false
  bridges:
    $WB_BRIDGE:
      interfaces: [$nic]
      macaddress: "$mac"
      parameters:
        stp: false
EOF
    local dhcp=false key val
    [ "$(netplan get "ethernets.$nic.dhcp4" 2>/dev/null)" = "true" ] && dhcp=true
    printf '      dhcp4: %s\n' "$dhcp"
    if [ "$dhcp" = true ] && [ -n "$metric" ]; then
        printf '      dhcp4-overrides:\n        route-metric: %s\n' "$metric"
    fi
    # A static stanza: its address keys move to the bridge as they are.
    for key in $WB_NETPLAN_MOVED; do
        wb_netplan_has "$nic" "$key" || continue
        val=$(netplan get "ethernets.$nic.$key" 2>/dev/null)
        if [ "$(printf '%s\n' "$val" | wc -l)" -gt 1 ] || [ "${val#- }" != "$val" ]; then
            printf '      %s:\n' "$key"
            printf '%s\n' "$val" | sed 's/^/        /'
        else
            printf '      %s: %s\n' "$key" "$val"
        fi
    done
    # The bridge takes over the IPv6 settings of the NIC, so DHCPv6 and RA still work.
    local k v
    for k in dhcp6 accept-ra; do
        v=$(netplan get "ethernets.$nic.$k" 2>/dev/null)
        case "$v" in true|false) printf '      %s: %s\n' "$k" "$v" ;; esac
    done
}

# Rewrites an interfaces file: the NIC stanza becomes inet manual and its
# options move to a new br-wan stanza with the NIC's method.
wb_render_ifupdown() {
    local nic="$1" mac="$2" file="$3"
    awk -v nic="$nic" -v mac="$mac" -v br="$WB_BRIDGE" '
        function flush() {
            if (!inside) return
            printf "\nauto %s\niface %s inet %s\n", br, br, method
            printf "    bridge_ports %s\n    bridge_hw %s\n    bridge_stp off\n    bridge_fd 0\n    bridge_maxwait 0\n", nic, mac
            printf "%s%s", opts, gap
            inside=0; gap=""
        }
        /^[ \t]*(iface|auto|allow-|mapping|source|source-directory)[ \t]/ { flush() }
        $1=="iface" && $2==nic && $3=="inet" {
            method=$4; inside=1; opts=""
            print "iface " nic " inet manual"
            next
        }
        inside && /^[ \t]+[^ \t#]/ { opts = opts gap $0 "\n"; gap=""; next }
        inside && /^[ \t]*(#.*)?$/ { gap = gap $0 "\n"; next }
        { print }
        END { flush() }
    ' "$file"
}

wb_nm_active_uuid() {
    nmcli -g UUID,DEVICE connection show --active 2>/dev/null | awk -F: -v d="$1" '$2==d {print $1; exit}'
}

wb_nm_get() { [ -n "$1" ] && nmcli -g "$2" connection show uuid "$1" 2>/dev/null; }

wb_write_scripts() {
    local nic="$1" owner="$2" mac="$3" dir="$4" cidr="$5" gw="$6" probe="$7" metric="${8:-}"
    local old_uuid="" old_file="" ipv4m ipv4a ipv4g ipv4d ipv6m cid ipv4r dest via k

    {
        echo "#!/bin/sh"
        echo "# Restores the network config from before the Spinifex installer made $WB_BRIDGE."
        echo "set +e"
        case "$owner" in
            nm)
                echo "nmcli connection delete $WB_BRIDGE-port-$nic $WB_BRIDGE"
                echo "rm -f $WB_ETC/NetworkManager/conf.d/90-spinifex-br-wan.conf"
                echo "nmcli general reload conf"
                ;;
            netplan)
                echo "rm -f $WB_ETC/netplan/60-spinifex-br-wan.yaml"
                echo "cp -a '$dir/netplan/.' $WB_ETC/netplan/"
                echo "ip link del $WB_BRIDGE"
                echo "netplan apply"
                ;;
            ifupdown)
                # Down under the new file, so ifupdown forgets both, then up under the old.
                echo "ifdown $WB_BRIDGE"
                echo "ifdown $nic"
                echo "ip link del $WB_BRIDGE"
                echo "cp '$dir/interfaces' $WB_ETC/network/interfaces"
                echo "ifup $nic"
                ;;
        esac
    } > "$dir/restore.sh"

    {
        echo "#!/bin/sh"
        echo "# Applies $WB_BRIDGE, checks it, and keeps it or restores the old config."
        echo "log() { echo \"\$(date -u +%H:%M:%S) \$*\"; }"
        case "$owner" in
            nm)
                local old_auto
                old_uuid=$(wb_nm_active_uuid "$nic")
                old_auto=$(wb_nm_get "$old_uuid" connection.autoconnect)
                old_file=$(nmcli -g DEVICE,FILENAME connection show --active 2>/dev/null | awk -F: -v d="$nic" '$1==d {print $2; exit}')
                ipv4m=$(wb_nm_get "$old_uuid" ipv4.method); ipv4a=$(wb_nm_get "$old_uuid" ipv4.addresses)
                ipv4g=$(wb_nm_get "$old_uuid" ipv4.gateway); ipv4d=$(wb_nm_get "$old_uuid" ipv4.dns)
                ipv6m=$(wb_nm_get "$old_uuid" ipv6.method); cid=$(wb_nm_get "$old_uuid" ipv4.dhcp-client-id)
                ipv4r=$(wb_nm_get "$old_uuid" ipv4.routes)
                local agm tok
                agm=$(wb_nm_get "$old_uuid" ipv6.addr-gen-mode); tok=$(wb_nm_get "$old_uuid" ipv6.token)
                local r6 g6
                r6=$(wb_nm_get "$old_uuid" ipv6.routes); g6=$(wb_nm_get "$old_uuid" ipv6.gateway)
                local zone
                zone=$(wb_nm_get "$old_uuid" connection.zone)
                if [ -z "$zone" ] && wb_firewalld_follows "$nic"; then
                    zone=$(firewall-cmd --get-zone-of-interface="$nic" 2>/dev/null)
                fi
                printf 'nmcli connection add type bridge ifname %s con-name %s bridge.stp no bridge.mac-address %s ipv4.method %s' \
                    "$WB_BRIDGE" "$WB_BRIDGE" "$mac" "${ipv4m:-auto}"
                [ -n "$ipv4a" ] && printf " ipv4.addresses '%s'" "$ipv4a"
                [ -n "$ipv4g" ] && printf " ipv4.gateway '%s'" "$ipv4g"
                [ -n "$ipv4d" ] && printf " ipv4.dns '%s'" "$ipv4d"
                [ -n "$cid" ] && printf " ipv4.dhcp-client-id '%s'" "$cid"
                [ -n "$ipv4r" ] && printf " ipv4.routes '%s'" "$ipv4r"
                [ -n "$metric" ] && printf " ipv4.route-metric %s" "$metric"
                [ -n "$agm" ] && printf " ipv6.addr-gen-mode '%s'" "$agm"
                [ -n "$tok" ] && printf " ipv6.token '%s'" "$tok"
                [ -n "$zone" ] && printf " connection.zone '%s'" "$zone"
                [ -n "$r6" ] && printf " ipv6.routes '%s'" "$r6"
                [ -n "$g6" ] && printf " ipv6.gateway '%s'" "$g6"
                printf " ipv6.method %s || exit 1\n" "${ipv6m:-auto}"
                echo "nmcli connection add type ethernet ifname $nic con-name $WB_BRIDGE-port-$nic master $WB_BRIDGE slave-type bridge || { sh '$dir/restore.sh' && touch '$dir/restored'; exit 1; }"
                printf "printf '[main]\\\\nno-auto-default=%s\\\\n' > %s/NetworkManager/conf.d/90-spinifex-br-wan.conf\n" "$mac" "$WB_ETC"
                echo "nmcli general reload conf"
                echo "nmcli connection up $WB_BRIDGE-port-$nic"
                # A profile under /run is in memory only; no-auto-default keeps it away.
                if [ -n "$old_uuid" ] && [ "${old_file#/etc/}" != "$old_file" ]; then
                    echo "nmcli connection modify uuid $old_uuid connection.autoconnect no"
                    echo "nmcli connection modify uuid $old_uuid connection.autoconnect ${old_auto:-yes}" >> "$dir/restore.sh"
                fi
                # The original profile, by UUID; an in-memory default profile may be gone.
                if [ -n "$old_uuid" ]; then
                    echo "nmcli connection up uuid $old_uuid ifname $nic || nmcli device connect $nic" >> "$dir/restore.sh"
                else
                    echo "nmcli device connect $nic" >> "$dir/restore.sh"
                fi
                ;;
            netplan)
                for k in $WB_NETPLAN_MOVED; do
                    wb_netplan_has "$nic" "$k" && echo "netplan set 'ethernets.$nic.$k=null' || { sh '$dir/restore.sh' && touch '$dir/restored'; exit 1; }"
                done
                echo "cp '$dir/60-spinifex-br-wan.yaml' $WB_ETC/netplan/60-spinifex-br-wan.yaml"
                echo "chmod 600 $WB_ETC/netplan/60-spinifex-br-wan.yaml"
                echo "netplan apply"
                ;;
            ifupdown)
                echo "ifdown $nic"
                echo "cp '$dir/interfaces.new' $WB_ETC/network/interfaces"
                echo "ifup $nic; ifup $WB_BRIDGE"
                ;;
        esac
        echo "checks_pass() {"
        echo "    ip -4 -o addr show dev $WB_BRIDGE | grep -qF ' $cidr ' || return 1"
        echo "    [ \"\$(ip -4 route show default | awk '{for(i=1;i<NF;i++) if(\$i==\"dev\"){print \$(i+1); exit}}')\" = $WB_BRIDGE ] || return 1"
        echo "    [ \"\$(ip -4 route get 1.1.1.1 | awk 'NR==1 {d=\"\";v=\"-\"; for(i=1;i<NF;i++){if(\$i==\"dev\")d=\$(i+1); if(\$i==\"via\")v=\$(i+1)}; print d, v}')\" = \"$WB_BRIDGE ${gw:--}\" ] || return 1"
        while read -r dest via; do
            [ -n "$dest" ] || continue
            echo "    ip -4 route show dev $WB_BRIDGE | awk '\$1==\"$dest\" {v=\"-\"; for(i=2;i<NF;i++) if(\$i==\"via\") v=\$(i+1); if(v==\"$via\") f=1} END{exit !f}' || return 1"
        done < "$dir/routes"
        while read -r dest via; do
            [ -n "$dest" ] || continue
            echo "    [ \"\$(ip -4 route get $dest | awk 'NR==1 {d=\"\";v=\"-\"; for(i=1;i<NF;i++){if(\$i==\"dev\")d=\$(i+1); if(\$i==\"via\")v=\$(i+1)}; print d, v}')\" = \"$WB_BRIDGE $via\" ] || return 1"
        done < "$dir/ssh-peers"
        while read -r dest via; do
            [ -n "$dest" ] || continue
            echo "    ip -6 route show dev $WB_BRIDGE | awk '\$1==\"$dest\" {v=\"-\"; for(i=2;i<NF;i++) if(\$i==\"via\") v=\$(i+1); if(v==\"$via\") f=1} END{exit !f}' || return 1"
        done < "$dir/routes6"
        if [ -s "$dir/ipv6-stable" ]; then
            echo "    ip -6 -o addr show dev $WB_BRIDGE scope global | grep -vE 'temporary|tentative|dadfailed' | grep -q inet6 || return 1"
        fi
        while read -r p6; do
            [ -n "$p6" ] || continue
            echo "    ip -6 route show dev $WB_BRIDGE | awk '\$1==\"$p6\" {f=1} END{exit !f}' || return 1"
        done < "$dir/ipv6-prefixes"
        while read -r p6; do
            [ -n "$p6" ] || continue
            echo "    ip -6 -o addr show dev $WB_BRIDGE scope global to $p6 | grep -vE 'temporary|tentative|dadfailed' | grep -q inet6 || return 1"
        done < "$dir/ipv6-addr-prefixes"
        while read -r a6; do
            [ -n "$a6" ] || continue
            echo "    ip -6 -o addr show dev $WB_BRIDGE scope global | grep -vE 'tentative|dadfailed' | grep -qF ' $a6 ' || return 1"
        done < "$dir/ipv6-exact"
        if [ -s "$dir/ipv6-default" ]; then
            echo "    ip -6 route show default dev $WB_BRIDGE | grep -q . || return 1"
        fi
        if [ "$probe" = yes ]; then
            echo "    curl -fsS -o /dev/null --max-time 3 '$WB_PROBE_URL' || return 1"
        fi
        echo "    return 0"
        echo "}"
        cat <<EOF
ok=0
i=0
end=\$((\$(date +%s) + ${WB_CHECK_SECS:-30}))
while [ \$i -lt ${WB_CHECK_TRIES:-1000} ] && [ \$(date +%s) -lt \$end ]; do
    i=\$((i+1))
    if checks_pass; then ok=1; break; fi
    sleep 1
done
if [ \$ok = 1 ]; then
    systemctl stop spx-wan-bridge-revert.timer
    log "$WB_BRIDGE is up with $cidr, its routes and its SSH sessions; revert timer stopped"
    exit 0
fi
log "$WB_BRIDGE check failed; restoring the old config"
ip -4 -o addr show dev $WB_BRIDGE; ip -4 route get 1.1.1.1; ip -4 route show default
ip -6 -o addr show dev $WB_BRIDGE scope global; ip -6 route show dev $WB_BRIDGE
sh '$dir/restore.sh'
# The revert timer stays armed until the old address and gateway are back.
i=0
while [ \$i -lt ${WB_CHECK_SECS:-30} ]; do
    i=\$((i+1))
    if ip -4 -o addr show dev $nic | grep -qF ' $cidr ' && [ "\$(ip -4 route get 1.1.1.1 | awk 'NR==1 {d="";v="-"; for(i=1;i<NF;i++){if(\$i=="dev")d=\$(i+1); if(\$i=="via")v=\$(i+1)}; print d, v}')" = "$nic ${gw:--}" ]; then
        systemctl stop spx-wan-bridge-revert.timer
        touch '$dir/restored'
        log "the old config is back; revert timer stopped"
        break
    fi
    sleep 1
done
exit 1
EOF
    } > "$dir/apply.sh"
    chmod 0755 "$dir/apply.sh" "$dir/restore.sh"
}

# wan_bridge_run: the installer stage, run as root. Always returns 0.
wan_bridge_run() {
    local nic gw cidr mac metric owner why dir probe=no rc
    if [ "$(id -u)" -ne 0 ]; then
        wb_say "$WB_BRIDGE not checked: the stage must run as root"
        return 0
    fi

    nic=$(wb_uplink)
    if [ -z "$nic" ]; then
        wb_say "no default route: guests on a public subnet get no WAN access. See $WB_DOCS"
        return 0
    fi
    if wb_is_bridge "$nic"; then
        wb_say "WAN bridge: $nic OK"
        return 0
    fi
    if wb_is_wireless "$nic"; then
        local wired
        wb_say "the uplink $nic is Wi-Fi or cellular, which cannot be a bridge port."
        if wired=$(wb_unplugged_wired); then
            wb_say "$wired has no link: connect it and run the installer again."
        fi
        wb_say "Without a wired uplink, use nat mode: $WB_NAT_DOCS"
        return 0
    fi
    if ! why=$(wb_why_not "$nic"); then
        wb_say "$WB_BRIDGE not created: $why."
        wb_say "Create it by hand: $WB_DOCS"
        return 0
    fi

    owner=$(wb_owner "$nic")
    gw=$(wb_gateway)
    cidr=$(ip -4 -o addr show dev "$nic" | awk '{print $4; exit}')
    mac=$(cat "$WB_SYS/class/net/$nic/address")
    metric=$(wb_default_metric "$nic")
    if [ "$owner" = ifupdown ] && ! command -v brctl >/dev/null 2>&1; then
        wb_say "$WB_BRIDGE not created: ifupdown needs bridge-utils, which is not installed. Create it by hand: $WB_DOCS"
        return 0
    fi
    curl -fsS -o /dev/null --max-time 5 "$WB_PROBE_URL" 2>/dev/null && probe=yes

    dir="$WB_BACKUP_ROOT/$(date -u +%Y%m%dT%H%M%SZ)"
    mkdir -p "$dir"
    chmod 0700 "$dir"
    case "$owner" in
        netplan)
            if ! cp -a "$WB_ETC/netplan" "$dir/netplan"; then
                wb_say "$WB_BRIDGE not created: cannot back up $WB_ETC/netplan. Create it by hand: $WB_DOCS"
                return 0
            fi
            wb_render_netplan "$nic" "$mac" "$metric" > "$dir/60-spinifex-br-wan.yaml"
            ;;
        ifupdown)
            # -L copies the contents when interfaces is a symlink, so restore has the real file.
            if ! cp -L "$WB_ETC/network/interfaces" "$dir/interfaces" || [ -L "$dir/interfaces" ] || [ ! -s "$dir/interfaces" ]; then
                wb_say "$WB_BRIDGE not created: cannot back up $WB_ETC/network/interfaces. Create it by hand: $WB_DOCS"
                return 0
            fi
            wb_render_ifupdown "$nic" "$mac" "$WB_ETC/network/interfaces" > "$dir/interfaces.new"
            ;;
        nm)
            nmcli -g GENERAL.CONNECTION device show "$nic" > "$dir/nm-connection" 2>/dev/null
            ;;
    esac
    wb_routes "$nic" > "$dir/routes"
    wb_routes6 "$nic" > "$dir/routes6"
    # Static IPv6 hosts are skipped, so each address here is SLAAC or DHCPv6. Its value
    # can change on the bridge (stable-privacy hashes the interface name); its prefix must not.
    : > "$dir/ipv6-prefixes"; : > "$dir/ipv6-stable"; : > "$dir/ipv6-addr-prefixes"; : > "$dir/ipv6-exact"
    # An IPv6 default route on the NIC, static or from RA, must come back on the bridge.
    ip -6 route show default dev "$nic" 2>/dev/null | grep -q . && echo yes > "$dir/ipv6-default"
    if ip -6 -o addr show dev "$nic" scope global 2>/dev/null | grep -qv temporary; then
        ip -6 -o addr show dev "$nic" scope global 2>/dev/null | grep -v temporary | awk '{print $4}' > "$dir/ipv6-stable"
        ip -6 route show dev "$nic" 2>/dev/null | awk '$1 ~ /\// && $1 !~ /^fe80/ && / proto (ra|kernel) / {print $1}' | sort -u > "$dir/ipv6-prefixes"
        # Each prefix that held a stable address on the NIC must hold one on the bridge.
        local p6
        while read -r p6; do
            ip -6 -o addr show dev "$nic" scope global to "$p6" 2>/dev/null | grep -v temporary | grep -q inet6 && echo "$p6"
        done < "$dir/ipv6-prefixes" > "$dir/ipv6-addr-prefixes"
        # A stable address in no recorded prefix (a DHCPv6 /128) must come back as it is.
        local a6 covered
        while read -r a6; do
            covered=no
            while read -r p6; do
                ip -6 -o addr show dev "$nic" scope global to "$p6" 2>/dev/null | grep -qF " $a6 " && covered=yes
            done < "$dir/ipv6-addr-prefixes"
            [ "$covered" = no ] && echo "$a6"
        done < "$dir/ipv6-stable" > "$dir/ipv6-exact"
    fi
    wb_ssh_peers "$nic" > "$dir/ssh-peers"
    wb_write_scripts "$nic" "$owner" "$mac" "$dir" "$cidr" "$gw" "$probe" "$metric"

    wb_say "moving $cidr from $nic to $WB_BRIDGE (owner: $owner, MAC $mac kept). The connection pauses for a few seconds."
    wb_say "backup and restore.sh: $dir"
    systemctl stop spx-wan-bridge-revert.timer spx-wan-bridge-apply.service >/dev/null 2>&1 || true
    systemctl reset-failed spx-wan-bridge-revert.service spx-wan-bridge-revert.timer spx-wan-bridge-apply.service >/dev/null 2>&1 || true
    if ! systemd-run --quiet --on-active="$WB_REVERT_SECS" --unit=spx-wan-bridge-revert /bin/sh "$dir/restore.sh"; then
        wb_say "$WB_BRIDGE not created: cannot start the revert timer. Create it by hand: $WB_DOCS"
        return 0
    fi
    # Output goes to the journal, then to apply.log: under SELinux, ip runs as ifconfig_t,
    # which may not write a file in /var/lib that systemd opened for the unit.
    local since
    rc=0; since=$(date +%s)
    systemd-run --quiet --wait --collect --unit=spx-wan-bridge-apply \
        -p StandardOutput=journal -p StandardError=journal \
        /bin/sh "$dir/apply.sh" || rc=$?
    if command -v journalctl >/dev/null 2>&1; then
        journalctl -q --unit=spx-wan-bridge-apply --since="@$since" -o cat >> "$dir/apply.log" 2>/dev/null || true
    fi
    if [ "$rc" -eq 0 ]; then
        wb_say "WAN bridge: $WB_BRIDGE ($nic) OK, $cidr via $gw"
        local a6 new6
        new6=$(ip -6 -o addr show dev "$WB_BRIDGE" scope global 2>/dev/null | grep -v temporary | awk '{print $4}' | paste -sd' ')
        while read -r a6; do
            [ -n "$a6" ] || continue
            case " $new6 " in *" $a6 "*) ;; *) wb_say "the IPv6 address $a6 is now $new6 (SLAAC on the bridge). Update any DNS record that names it." ;; esac
        done < "$dir/ipv6-stable"
    elif [ -e "$dir/restored" ]; then
        wb_say "$WB_BRIDGE did not pass its checks, so the old config is back. Log: $dir/apply.log"
        wb_say "Create it by hand: $WB_DOCS"
    else
        wb_say "$WB_BRIDGE was not applied and the old config is not confirmed back. If the revert timer is still active, it restores it within $WB_REVERT_SECS s; otherwise run: sudo sh $dir/restore.sh"
        wb_say "Log: $dir/apply.log. Create it by hand: $WB_DOCS"
    fi
    return 0
}

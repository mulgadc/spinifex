#!/usr/bin/env bash
# wan-bridge_test.sh: tests for scripts/lib/wan-bridge.sh with a fake sysfs
# and stubbed ip, nmcli, netplan, ss, systemctl and systemd-run. Nothing here
# touches the network of the machine that runs it.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
LIB="$SCRIPT_DIR/wan-bridge.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

fails=0
pass() { echo "  ok   - $1"; }
fail() { echo "  FAIL - $1"; fails=$((fails + 1)); }

echo "-- lib/wan-bridge.sh"

STUB="$TMP/bin"
mkdir -p "$STUB"

# ip: answers from fixture files in $FIX; after the apply step
# ($FIX/applied), the post-change fixtures (*.after) win.
cat > "$STUB/ip" <<'EOF'
#!/usr/bin/env bash
f() { if [ -e "$FIX/applied" ] && [ -e "$FIX/$1.after" ]; then cat "$FIX/$1.after"; elif [ -e "$FIX/$1" ]; then cat "$FIX/$1"; fi; }
args="$*"
case "$args" in
    "-4 route get "*) f "route-get-${args##* }" ;;
    "-4 route show dev "*) f "routes-${args##* }" ;;
    "-4 route show default dev "*) f "routes-${args##* }" | grep '^default' ;;
    "-4 route show default") for r in "$FIX"/routes-*; do d=${r##*/routes-}; d=${d%.after}; [ "$r" = "$FIX/routes-$d" ] || [ ! -e "$FIX/routes-$d" ] || continue; f "routes-$d" | awk -v d="$d" '$1=="default" {$1="default dev " d; print}'; done | sort -t' ' -k3,3 -u ;;
    "-6 route get "*) f "route6-get" ;;
    "-6 route show dev "*) f "routes6-${args##* }" ;;
    "-6 route show default dev "*) f "routes6-${args##* }" | grep '^default' ;;
    "-4 -o addr show dev "*) f "addr-${args##* }" ;;
    "-6 -o addr show dev "*" scope global") d=${args#-6 -o addr show dev }; f "addr6-${d%% *}" ;;
    "-6 -o addr show dev "*" scope global to "*) d=${args#-6 -o addr show dev }; p=${args##* to }; f "addr6-${d%% *}" | grep -F " ${p%%::*}::" ;;
    "-4 rule show") f rules ;;
    "-6 rule show") f rules6 ;;
    "-4 route show table "*) f "table-${args##* }" ;;
    "-6 route show table "*) f "table6-${args##* }" ;;
    "route replace "*) echo "ip $args" >> "$FIX/calls" ;;
    "link del "*) echo "ip $args" >> "$FIX/calls"; [ -e "$FIX/sticky" ] || rm -f "$FIX/applied" ;;
    *) echo "unexpected ip $args" >&2; exit 2 ;;
esac
EOF

cat > "$STUB/nmcli" <<'EOF'
#!/usr/bin/env bash
echo "nmcli $*" >> "$FIX/calls"
case "$*" in
    "-g GENERAL.STATE device show "*) cat "$FIX/nm-state-${!#}" 2>/dev/null ;;
    "-g GENERAL.CONNECTION device show "*) echo "Wired connection 1" ;;
    "-g NAME connection show") cat "$FIX/nm-names" 2>/dev/null ;;
    "-g DEVICE,FILENAME connection show --active") cat "$FIX/nm-active-files" 2>/dev/null ;;
    "-g UUID,DEVICE connection show --active") echo "u-0:lo"; echo "u-1:eno1" ;;
    "-g "*" connection show uuid u-1") f=$(echo "$*" | awk '{print $2}'); cat "$FIX/nmcon-$f" 2>/dev/null ;;
    "-g "*" connection show "*) echo "lookup by name: $*" >> "$FIX/name-lookups" ;;
    "connection up br-wan"*) touch "$FIX/applied" ;;
    "connection delete "*) [ -e "$FIX/sticky" ] || rm -f "$FIX/applied" ;;
esac
exit 0
EOF

cat > "$STUB/netplan" <<'EOF'
#!/usr/bin/env bash
case "$*" in
    "get ethernets") cat "$FIX/netplan-ethernets" 2>/dev/null ;;
    "get ethernets."*) k=${2#ethernets.}; cat "$FIX/netplan-$k" 2>/dev/null ;;
    apply) echo "netplan apply" >> "$FIX/calls"; touch "$FIX/applied" ;;
    "set "*) echo "netplan $*" >> "$FIX/calls" ;;
esac
EOF

cat > "$STUB/systemctl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
    "is-active --quiet NetworkManager") [ -e "$FIX/nm-active" ] ;;
    *) echo "systemctl $*" >> "$FIX/calls" ;;
esac
EOF

# systemd-run: records the call; a --wait run executes the script now.
cat > "$STUB/systemd-run" <<'EOF'
#!/usr/bin/env bash
echo "systemd-run $*" >> "$FIX/calls"
case " $* " in *" --wait "*) [ -e "$FIX/reject-apply" ] && exit 1; exec sh "${@: -1}" >> "$FIX/apply.out" 2>&1 ;; esac
EOF

cat > "$STUB/ss" <<'EOF'
#!/usr/bin/env bash
case "$*" in *-Htlnp*) cat "$FIX/ss-listen" 2>/dev/null ;; *-Htn6*) cat "$FIX/ss6" 2>/dev/null ;; *) cat "$FIX/ss" 2>/dev/null ;; esac
EOF
for c in nft iptables-save ip6tables-save iptables-legacy-save ip6tables-legacy-save; do
    printf '#!/usr/bin/env bash\ncat "$FIX/%s" 2>/dev/null\nexit 0\n' "$c" > "$STUB/$c"
done
# ifup/ifdown keep state as classic ifupdown does: ifup on a configured
# interface does nothing, so a restore must take the NIC down first.
cat > "$STUB/ifup" <<'EOF'
#!/usr/bin/env bash
for x in "$@"; do
    if grep -qx "$x" "$FIX/ifstate" 2>/dev/null; then echo "ifup $x already configured" >> "$FIX/calls"; continue; fi
    m=$(awk -v n="$x" '$1=="iface" && $2==n {print $4; exit}' "$WB_ETC/network/interfaces")
    echo "ifup $x inet $m" >> "$FIX/calls"; echo "$x" >> "$FIX/ifstate"
    [ "$x" = br-wan ] && touch "$FIX/applied"
done
exit 0
EOF
cat > "$STUB/ifdown" <<'EOF'
#!/usr/bin/env bash
for x in "$@"; do
    grep -vx "$x" "$FIX/ifstate" > "$FIX/ifstate.new" 2>/dev/null; mv "$FIX/ifstate.new" "$FIX/ifstate"
    echo "ifdown $x" >> "$FIX/calls"
done
exit 0
EOF
printf '#!/usr/bin/env bash\nexit 0\n' > "$STUB/brctl"
printf '#!/usr/bin/env bash\n[ -e "$FIX/online" ]\n' > "$STUB/curl"
printf '#!/usr/bin/env bash\n[ "$1" = -u ] && { echo 0; exit 0; }\nexec /usr/bin/id "$@"\n' > "$STUB/id"
printf '#!/usr/bin/env bash\nexit 0\n' > "$STUB/sleep"
chmod +x "$STUB"/*

# new_case: a fresh fixture and fake sysfs with one wired NIC, eno1, that
# carries 192.168.1.14/21 and the default route via 192.168.1.1.
new_case() {
    CASE=$((CASE + 1))
    FIX="$TMP/case$CASE"
    SYS="$FIX/sys"
    ETC="$FIX/etc"
    mkdir -p "$SYS/class/net/eno1/device" "$SYS/class/dmi/id" "$ETC/network" "$ETC/NetworkManager/conf.d" "$ETC/netplan"
    echo "aa:bb:cc:dd:ee:01" > "$SYS/class/net/eno1/address"
    echo "1" > "$SYS/class/net/eno1/carrier"
    echo "Supermicro" > "$SYS/class/dmi/id/sys_vendor"
    printf "%s\n    cache\n" "1.1.1.1 via 192.168.1.1 dev eno1 src 192.168.1.14 uid 0" > "$FIX/route-get-1.1.1.1"
    echo "2: eno1    inet 192.168.1.14/21 brd 192.168.7.255 scope global dynamic eno1" > "$FIX/addr-eno1"
    printf 'default via 192.168.1.1 proto dhcp src 192.168.1.14 metric 100\n192.168.0.0/21 proto kernel scope link src 192.168.1.14\n' > "$FIX/routes-eno1"
    printf '0:\tfrom all lookup local\n32766:\tfrom all lookup main\n32767:\tfrom all lookup default\n' > "$FIX/rules"
    : > "$FIX/calls"
    export FIX
}
CASE=0

lib() {
    PATH="$STUB:$PATH" WB_SYS="$SYS" WB_ETC="$ETC" WB_BACKUP_ROOT="$FIX/backup" WB_CHECK_TRIES=2 WB_NETPLAN_OTHER="${WB_NETPLAN_OTHER:-$FIX/none}" \
        bash -c '. "$1"; shift; "$@"' _ "$LIB" "$@"
}

nm_owner() {
    touch "$FIX/nm-active"
    echo "100 (connected)" > "$FIX/nm-state-eno1"
    echo auto > "$FIX/nmcon-ipv4.method"
    echo auto > "$FIX/nmcon-ipv6.method"
}

# The state after a good apply: the address, routes and SSH peer are on br-wan.
good_after() {
    echo "5: br-wan    inet 192.168.1.14/21 brd 192.168.7.255 scope global dynamic br-wan" > "$FIX/addr-br-wan.after"
    printf 'default via 192.168.1.1 proto dhcp src 192.168.1.14 metric 425\n192.168.0.0/21 proto kernel scope link src 192.168.1.14\n' > "$FIX/routes-br-wan.after"
    printf "%s\n    cache\n" "1.1.1.1 via 192.168.1.1 dev br-wan src 192.168.1.14 uid 0" > "$FIX/route-get-1.1.1.1.after"
    printf "%s\n    cache\n" "192.168.1.50 dev br-wan src 192.168.1.14 uid 0" > "$FIX/route-get-192.168.1.50.after"
}

got=$(WB_REVERT_SECS=20 WB_CHECK_SECS=30 bash -c '. "$1"; echo "$WB_REVERT_SECS"' _ "$LIB")
[ "$got" = 60 ] && pass "a revert timer shorter than the checks is raised past them" || fail "revert clamp: got [$got]"

# --------------------------------------------------------------------------
# Route selection.
# --------------------------------------------------------------------------
new_case
echo "1.1.1.1 via 192.168.1.1 dev enP8p1s0 src 192.168.3.113 uid 1000" > "$FIX/route-get-1.1.1.1"
got=$(lib wb_uplink)
[ "$got" = enP8p1s0 ] && pass "the uplink is the device of the route the kernel uses" || fail "uplink: got [$got]"

# --------------------------------------------------------------------------
# Conditions: each gives a skip with its reason.
# --------------------------------------------------------------------------
why() { lib wb_why_not eno1 || true; }

new_case; nm_owner
got=$(why)
[ -z "$got" ] && pass "a wired NIC with one owner and one address is a clear case" || fail "clear case: got [$got]"

new_case; nm_owner; rmdir "$SYS/class/net/eno1/device"
case "$(why)" in *"not a physical NIC"*) pass "a virtual NIC is skipped" ;; *) fail "virtual NIC not skipped" ;; esac

new_case; nm_owner; echo "DEVTYPE=vlan" > "$SYS/class/net/eno1/uevent"
case "$(why)" in *"is a vlan"*) pass "a VLAN is skipped" ;; *) fail "VLAN not skipped" ;; esac

new_case; nm_owner; mkdir -p "$SYS/class/net/bond0"; ln -s ../bond0 "$SYS/class/net/eno1/master"
case "$(why)" in *"already a port of bond0"*) pass "a bond member is skipped" ;; *) fail "bond member not skipped" ;; esac

new_case; nm_owner; echo "2: eno1    inet 10.0.0.2/24 scope global eno1" >> "$FIX/addr-eno1"
case "$(why)" in *"2 IPv4 addresses"*) pass "a NIC with two IPv4 addresses is skipped" ;; *) fail "two addresses not skipped" ;; esac

new_case; nm_owner; printf '220:\tfrom all lookup 220\n100:\tfrom 10.0.0.0/8 lookup 100\n' >> "$FIX/rules"
printf '10.9.0.0/16 dev wg0 scope link\n' > "$FIX/table-100"
[ -z "$(why)" ] && pass "policy rules whose tables have no route on the NIC are not a reason to skip" || fail "unrelated policy rules skipped: [$(why)]"
new_case; nm_owner; printf '100:\tfrom 10.0.0.0/8 lookup 100\n' >> "$FIX/rules"
printf 'default via 192.0.2.1 dev eno1\n' > "$FIX/table-100"
case "$(why)" in *"policy routing rule uses eno1 (IPv4 table 100 has a route on eno1)"*) pass "a rule table with a route on the NIC gives a skip" ;; *) fail "table route on NIC not skipped: [$(why)]" ;; esac
new_case; nm_owner; printf '100:\tfrom all lookup 100\n' > "$FIX/rules6"
printf '2001:db8::/32 dev eno1 metric 1024\n' > "$FIX/table6-100"
case "$(why)" in *"table 100 has a route on eno1"*) pass "an IPv6 rule table with a route on the NIC gives a skip" ;; *) fail "IPv6 table route on NIC not skipped: [$(why)]" ;; esac
new_case; nm_owner; printf '220:\tfrom all lookup 220\n' >> "$FIX/rules"
printf '2001:db8::/32 dev eno1 metric 1024\n' > "$FIX/table6-220"
[ -z "$(why)" ] && pass "an IPv6 table that no IPv6 rule looks up is not a reason to skip" || fail "other-family table skipped: [$(why)]"
new_case; nm_owner; printf '90:\tfrom all fwmark 0x1 lookup main suppress_ifgroup 5\n' >> "$FIX/rules"
case "$(why)" in *"suppress_ifgroup"*) pass "a rule with suppress_ifgroup gives a skip" ;; *) fail "suppress_ifgroup not skipped: [$(why)]" ;; esac
new_case; nm_owner; echo "10.9.0.0/16 table 100" > "$FIX/nmcon-ipv4.routing-rules"
case "$(why)" in *"profile of eno1 has routing rules"*) pass "a NetworkManager profile with routing rules gives a skip" ;; *) fail "nm routing rules not skipped: [$(why)]" ;; esac
new_case; nm_owner; printf '50:\tfrom all iif eno1 lookup main\n' >> "$FIX/rules"
case "$(why)" in *"policy routing rule uses eno1"*"iif eno1"*) pass "a rule that names the NIC gives a skip" ;; *) fail "iif rule not skipped: [$(why)]" ;; esac
new_case; nm_owner; printf '50:\tfrom all iif eno10 lookup main\n' >> "$FIX/rules"
[ -z "$(why)" ] && pass "a rule that names another NIC with the same prefix is not a reason to skip" || fail "eno10 rule skipped: [$(why)]"

new_case; nm_owner; echo '    iifname "eno1" tcp dport 22 accept' > "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "an nft rule that names the NIC gives a skip" ;; *) fail "nft rule not detected" ;; esac
# firewalld: its zone table names the NIC, and the bridge takes the NIC's zone.
fwd_case() {
    new_case; nm_owner
    printf 'table inet firewalld {\n\tchain filter_INPUT_ZONES {\n\t\tiifname "eno1" goto filter_IN_trusted\n\t}\n}\n' > "$FIX/nft"
    printf '#!/bin/sh\ncase "$1" in --state) echo running ;; --get-zone-of-interface=*) echo trusted ;; esac\n' > "$STUB/firewall-cmd"; chmod +x "$STUB/firewall-cmd"
}
fwd_case
[ -z "$(why)" ] && pass "firewalld's zone rule for the NIC on a NetworkManager host is not a reason to skip" || fail "firewalld zone rule skipped: [$(why)]"
fwd_case; printf 'table inet filter {\n\tchain input {\n\t\tiifname "eno1" accept\n\t}\n}\n' >> "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "a rule outside firewalld's table still gives a skip with firewalld running" ;; *) fail "non-firewalld rule missed: [$(why)]" ;; esac
fwd_case; printf 'table inet firewalld {\n\tchain filter_IN_trusted_deny {\n\t\tiifname "eno1" tcp dport 8443 drop\n\t}\n}\n' >> "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "a custom drop rule on the NIC inside firewalld's table still gives a skip" ;; *) fail "custom firewalld rule missed: [$(why)]" ;; esac
fwd_case; printf 'table inet firewalld {\n\tchain nat_POSTROUTING_ZONES {\n\t\toifname "eno1" goto nat_POST_trusted\n\t}\n}\n' >> "$FIX/nft"
[ -z "$(why)" ] && pass "firewalld's nat zone dispatch for the NIC is not a reason to skip" || fail "nat zone dispatch skipped: [$(why)]"
fwd_case; printf 'table inet firewalld {\n\tchain filter_INPUT_ZONES {\n\t\tiifname "eno1" jump filter_IN_dropme\n\t}\n}\n' >> "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "a firewalld jump of the NIC to a chain that is not its zone still gives a skip" ;; *) fail "jump to another zone chain hidden: [$(why)]" ;; esac
fwd_case; printf 'table inet firewalld {\n\tchain filter_IN_trusted_allow {\n\t\tiifname "eno1" goto filter_IN_trusted\n\t}\n}\n' >> "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "a zone-shaped jump outside firewalld's *_ZONES chains still gives a skip" ;; *) fail "jump outside ZONES chain hidden: [$(why)]" ;; esac
fwd_case; echo public > "$FIX/nmcon-connection.zone"
case "$(why)" in *"live firewalld zone of eno1 (trusted) differs from its NetworkManager zone (public)"*) pass "a live firewalld zone that differs from the profile zone gives a skip" ;; *) fail "zone mismatch not skipped: [$(why)]" ;; esac
fwd_case; good_after; lib wan_bridge_run > /dev/null
grep -q "connection.zone trusted" "$FIX/calls" && pass "NetworkManager: the bridge takes the NIC's firewalld zone" || fail "firewalld zone not copied: [$(grep 'type bridge' "$FIX/calls")]"
rm -f "$STUB/firewall-cmd"
new_case; printf 'table inet firewalld {\n\tchain filter_INPUT_ZONES {\n\t\tiifname "eno1" goto filter_IN_public\n\t}\n}\n' > "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "a firewalld zone rule without firewalld running still gives a skip" ;; *) fail "firewalld table skipped with no firewalld: [$(why)]" ;; esac

new_case; nm_owner; echo '-A INPUT -i eno1 -j ACCEPT' > "$FIX/iptables-save"
case "$(why)" in *"firewall rule names eno1"*) pass "an iptables rule that names the NIC gives a skip" ;; *) fail "iptables rule not detected" ;; esac

new_case; nm_owner; echo "Amazon EC2" > "$SYS/class/dmi/id/sys_vendor"
case "$(why)" in *"cloud VM (Amazon EC2)"*"nat mode"*) pass "a cloud VM is skipped and pointed at nat mode" ;; *) fail "cloud VM not skipped" ;; esac
new_case; nm_owner; echo "Microsoft Corporation" > "$SYS/class/dmi/id/sys_vendor"; echo "Virtual Machine" > "$SYS/class/dmi/id/product_name"
[ -z "$(why)" ] && pass "an on-premises Hyper-V VM gets the bridge" || fail "hyper-v skipped: [$(why)]"
new_case; nm_owner; echo "Microsoft Corporation" > "$SYS/class/dmi/id/sys_vendor"; echo "7783-7084-3265-9085-8269-3286-77" > "$SYS/class/dmi/id/chassis_asset_tag"
case "$(why)" in *"public cloud VM (Microsoft Azure)"*) pass "an Azure VM is skipped" ;; *) fail "azure not skipped: [$(why)]" ;; esac
new_case; nm_owner; echo "QEMU" > "$SYS/class/dmi/id/sys_vendor"; echo "Standard PC (i440FX + PIIX, 1996)" > "$SYS/class/dmi/id/product_name"
[ -z "$(why)" ] && pass "a KVM/QEMU VM gets the bridge" || fail "kvm skipped: [$(why)]"

new_case; nm_owner; mkdir -p "$SYS/class/net/br-wan"
case "$(why)" in *"br-wan exists"*) pass "an existing br-wan that is not the uplink gives a skip" ;; *) fail "existing br-wan not skipped" ;; esac

new_case
case "$(why)" in *"no network tool"*) pass "a NIC with no supported owner is skipped" ;; *) fail "no owner not skipped" ;; esac

new_case; nm_owner; printf 'auto eno1\niface eno1 inet dhcp\n' > "$ETC/network/interfaces"
case "$(why)" in *"more than one network tool"*"nm ifupdown"*) pass "a NIC with two owners is skipped" ;; *) fail "two owners not skipped: [$(why)]" ;; esac

# static_netplan: eno1 has a static netplan stanza, as cloud-init writes it.
static_netplan() {
    printf 'eno1:\n  addresses:\n  - 192.168.1.14/21\n' > "$FIX/netplan-ethernets"
    printf 'match:\n  macaddress: aa:bb:cc:dd:ee:01\nset-name: eno1\naddresses:\n- 192.168.1.14/21\nroutes:\n- to: default\n  via: 192.168.1.1\nnameservers:\n  addresses:\n  - 1.1.1.1\n' > "$FIX/netplan-eno1"
    printf -- '- "192.168.1.14/21"\n' > "$FIX/netplan-eno1.addresses"
    printf -- '- to: "default"\n  via: "192.168.1.1"\n' > "$FIX/netplan-eno1.routes"
    printf 'addresses:\n- 1.1.1.1\n' > "$FIX/netplan-eno1.nameservers"
}
new_case; static_netplan
[ -z "$(why)" ] && pass "a static netplan stanza with addresses, routes and DNS is not a reason to skip" || fail "static netplan skipped: [$(why)]"
new_case; static_netplan; printf 'routing-policy:\n- from: 10.0.0.0/8\n' >> "$FIX/netplan-eno1"
case "$(why)" in *"does not move (routing-policy)"*) pass "a netplan stanza with routing-policy gives a skip" ;; *) fail "routing-policy not skipped: [$(why)]" ;; esac
new_case; static_netplan; printf 'network: {}\n' > "$FIX/real.yaml"; ln -s "$FIX/real.yaml" "$ETC/netplan/50-cloud-init.yaml"
case "$(why)" in *"50-cloud-init.yaml is a symlink"*) pass "a static netplan NIC with a symlinked netplan file gives a skip" ;; *) fail "netplan symlink not skipped: [$(why)]" ;; esac
new_case; static_netplan; mkdir -p "$FIX/run-netplan"; printf 'network: {}\n' > "$FIX/run-netplan/90-x.yaml"
case "$(WB_NETPLAN_OTHER="$FIX/run-netplan" why)" in *"90-x.yaml is a netplan file outside"*) pass "a static netplan move with a netplan file outside /etc/netplan gives a skip" ;; *) fail "outside source not skipped: [$(WB_NETPLAN_OTHER="$FIX/run-netplan" why)]" ;; esac
new_case; printf 'eno1:\n  dhcp4: true\n' > "$FIX/netplan-ethernets"; printf 'dhcp4: true\n' > "$FIX/netplan-eno1"; echo true > "$FIX/netplan-eno1.dhcp4"
mkdir -p "$FIX/run-netplan"; printf 'network: {}\n' > "$FIX/run-netplan/90-x.yaml"
[ -z "$(WB_NETPLAN_OTHER="$FIX/run-netplan" why)" ] && pass "a DHCP netplan NIC moves nothing with netplan set, so outside files are not a reason to skip" || fail "dhcp skipped on outside file: [$(WB_NETPLAN_OTHER="$FIX/run-netplan" why)]"
new_case; static_netplan; printf -- '- to: 10.9.0.0/16\n  via: 192.168.1.2\n  table: 100\n' > "$FIX/netplan-eno1.routes"
case "$(why)" in *"routes with a table"*) pass "a netplan route with a table gives a skip" ;; *) fail "route table not skipped: [$(why)]" ;; esac
new_case; static_netplan
got=$(lib wb_render_netplan eno1 aa:bb:cc:dd:ee:01 100 | sed -n '/br-wan:/,$p')
want='    br-wan:
      interfaces: [eno1]
      macaddress: "aa:bb:cc:dd:ee:01"
      parameters:
        stp: false
      dhcp4: false
      addresses:
        - "192.168.1.14/21"
      routes:
        - to: "default"
          via: "192.168.1.1"
      nameservers:
        addresses:
        - 1.1.1.1'
[ "$got" = "$want" ] && pass "netplan: a static stanza moves its addresses, routes and DNS to the bridge, with no DHCP metric" || fail "static render: got [$got]"
new_case; static_netplan; good_after
out=$(lib wan_bridge_run)
case "$out" in *"WAN bridge: br-wan (eno1) OK"*) pass "a static netplan NIC is moved to br-wan" ;; *) fail "static netplan run: [$out]" ;; esac
grep -c "^netplan set ethernets.eno1.\(addresses\|routes\|nameservers\)=null" "$FIX/calls" | grep -qx 3 && pass "netplan: the static keys are removed from the NIC's own file" || fail "netplan set calls: [$(grep 'netplan set' "$FIX/calls")]"
grep -q "cp -a '.*/netplan/.' .*/netplan/" "$(ls -d "$FIX"/backup/*)/restore.sh" && pass "netplan: restore.sh puts back every netplan file" || fail "netplan restore does not copy the files back"

# --------------------------------------------------------------------------
# Owner detection.
# --------------------------------------------------------------------------
new_case; nm_owner
[ "$(lib wb_owner eno1)" = nm ] && pass "NetworkManager is found as the owner" || fail "nm owner"
new_case; printf 'eno1:\n  dhcp4: true\n' > "$FIX/netplan-ethernets"
[ "$(lib wb_owner eno1)" = netplan ] && pass "netplan is found as the owner" || fail "netplan owner"
new_case; printf 'auto eno1\niface eno1 inet static\n    address 192.168.1.14/21\n' > "$ETC/network/interfaces"
[ "$(lib wb_owner eno1)" = ifupdown ] && pass "ifupdown is found as the owner" || fail "ifupdown owner"

# --------------------------------------------------------------------------
# Rendered config.
# --------------------------------------------------------------------------
new_case; echo true > "$FIX/netplan-eno1.dhcp4"
got=$(lib wb_render_netplan eno1 aa:bb:cc:dd:ee:01 | grep -v '^#')
want='network:
  version: 2
  ethernets:
    eno1:
      dhcp4: false
      dhcp6: false
  bridges:
    br-wan:
      interfaces: [eno1]
      macaddress: "aa:bb:cc:dd:ee:01"
      parameters:
        stp: false
      dhcp4: true'
[ "$got" = "$want" ] && pass "netplan: the bridge keeps the NIC MAC, takes DHCP and has STP off" || fail "netplan render: got [$got]"

new_case
cat > "$ETC/network/interfaces" <<'EOF'
source /etc/network/interfaces.d/*

auto lo
iface lo inet loopback

# WAN NIC
auto eno1
iface eno1 inet static
    address 192.168.1.14/21
    gateway 192.168.1.1
    up ip route add 10.20.0.0/16 via 192.168.1.254

auto eno2
iface eno2 inet manual
EOF
got=$(lib wb_render_ifupdown eno1 aa:bb:cc:dd:ee:01 "$ETC/network/interfaces")
want='source /etc/network/interfaces.d/*

auto lo
iface lo inet loopback

# WAN NIC
auto eno1
iface eno1 inet manual

auto br-wan
iface br-wan inet static
    bridge_ports eno1
    bridge_hw aa:bb:cc:dd:ee:01
    bridge_stp off
    bridge_fd 0
    bridge_maxwait 0
    address 192.168.1.14/21
    gateway 192.168.1.1
    up ip route add 10.20.0.0/16 via 192.168.1.254

auto eno2
iface eno2 inet manual'
[ "$got" = "$want" ] && pass "ifupdown: the NIC becomes manual and its address, gateway and route move to br-wan" || fail "ifupdown render: got
$got"

# --------------------------------------------------------------------------
# The stage.
# --------------------------------------------------------------------------
new_case; nm_owner; mkdir -p "$SYS/class/net/eno1/bridge"
out=$(lib wan_bridge_run)
case "$out" in *"WAN bridge: eno1 OK"*) pass "a bridge uplink is reported OK" ;; *) fail "bridge uplink: [$out]" ;; esac
grep -q systemd-run "$FIX/calls" && fail "a bridge uplink changed something" || pass "a bridge uplink changes nothing"

new_case
mkdir -p "$SYS/class/net/wlP1p1s0/device" "$SYS/class/net/wlP1p1s0/wireless" "$SYS/class/net/enP8p1s0/device"
echo 0 > "$SYS/class/net/enP8p1s0/carrier"
printf "%s\n    cache\n" "1.1.1.1 via 192.168.1.1 dev wlP1p1s0 src 192.168.3.113 uid 0" > "$FIX/route-get-1.1.1.1"
out=$(lib wan_bridge_run) && rc=0 || rc=$?
case "$out" in *"Wi-Fi or cellular"*"enP8p1s0 has no link"*"nat mode"*) pass "a Wi-Fi uplink is not changed, and the unplugged wired NIC is named" ;; *) fail "wifi: [$out]" ;; esac
[ "$rc" = 0 ] && ! grep -q systemd-run "$FIX/calls" && pass "a Wi-Fi uplink returns 0 and changes nothing" || fail "wifi rc=$rc or a change was made"

new_case; nm_owner; echo "Amazon EC2" > "$SYS/class/dmi/id/sys_vendor"
out=$(lib wan_bridge_run) && rc=0 || rc=$?
[ "$rc" = 0 ] && ! grep -q systemd-run "$FIX/calls" && pass "a skipped case returns 0 and changes nothing" || fail "skip rc=$rc"

# A good NetworkManager change: revert timer first, apply, checks pass, timer stopped.
new_case; nm_owner; touch "$FIX/online"
printf 'ESTAB 0 0 192.168.1.14:22 192.168.1.50:51234\n' | awk '{print $1, $2, $3, $4, $5}' > /dev/null
printf '0 0 192.168.1.14:22 192.168.1.50:51234\n' > "$FIX/ss"
printf "%s\n    cache\n" "192.168.1.50 dev eno1 src 192.168.1.14 uid 0" > "$FIX/route-get-192.168.1.50"
good_after
out=$(lib wan_bridge_run)
case "$out" in *"WAN bridge: br-wan (eno1) OK"*) pass "NetworkManager: br-wan is created and passes its checks" ;; *) fail "nm good: [$out] $(cat "$FIX/apply.out" 2>/dev/null)" ;; esac
order=$(grep -n -E "systemd-run --quiet --on-active|systemd-run --quiet --wait" "$FIX/calls" | cut -d: -f1 | tr '\n' ' ')
case "$order" in [0-9]*" "[0-9]*" ") a=${order%% *}; b=${order#* }; b=${b%% *}; [ "$a" -lt "$b" ] && pass "the revert timer starts before the change" || fail "timer after change" ;; *) fail "order [$order]" ;; esac
grep -q "nmcli connection add type bridge ifname br-wan con-name br-wan bridge.stp no bridge.mac-address aa:bb:cc:dd:ee:01" "$FIX/calls" \
    && pass "NetworkManager: the bridge takes the NIC MAC" || fail "nm bridge args: $(grep 'type bridge' "$FIX/calls")"
grep -q "systemctl stop spx-wan-bridge-revert.timer" "$FIX/calls" && pass "passing checks stop the revert timer" || fail "timer not stopped"
grep -q "connection delete" "$FIX/calls" && fail "a good change was restored" || pass "a good change is kept"
dir=$(ls -d "$FIX"/backup/*)
grep -q "192.168.1.50 -" "$dir/ssh-peers" && pass "the SSH peer that comes in on the NIC is recorded" || fail "ssh peer not recorded: $(cat "$dir/ssh-peers")"
grep -q "^default 192.168.1.1$" "$dir/routes" && ! grep -q "192.168.0.0/21" "$dir/routes" \
    && pass "the NIC routes are recorded without the connected subnet" || fail "routes: $(cat "$dir/routes")"

# A profile on disk stops autoconnecting; a /run profile is left to no-auto-default.
grep -q "connection.autoconnect no" "$dir/apply.sh" && fail "a /run profile got autoconnect no" || pass "a profile under /run is not changed"
new_case; nm_owner; good_after
echo "eno1:/etc/NetworkManager/system-connections/eno1.nmconnection" > "$FIX/nm-active-files"
echo no > "$FIX/nmcon-connection.autoconnect"
lib wan_bridge_run > /dev/null
dir=$(ls -d "$FIX"/backup/*)
grep -q "nmcli connection modify uuid u-1 connection.autoconnect no" "$dir/apply.sh" \
    && grep -q "nmcli connection modify uuid u-1 connection.autoconnect no$" "$dir/restore.sh" \
    && grep -q "nmcli connection up uuid u-1 ifname eno1" "$dir/restore.sh" \
    && [ ! -e "$FIX/name-lookups" ] \
    && pass "restore.sh reactivates the original profile by UUID with its saved autoconnect" || fail "on-disk profile restore: $(cat "$dir/restore.sh")"

# A change that loses a route: the checks fail and the old config comes back.
new_case; nm_owner
printf 'default via 192.168.1.1 proto dhcp metric 100\n10.20.0.0/16 via 192.168.1.254 proto static metric 100\n192.168.0.0/21 proto kernel scope link\n' > "$FIX/routes-eno1"
good_after
out=$(lib wan_bridge_run) && rc=0 || rc=$?
case "$out" in *"did not pass its checks, so the old config is back"*) pass "a lost route fails the checks" ;; *) fail "lost route: [$out]" ;; esac
grep -q "nmcli connection delete br-wan-port-eno1 br-wan" "$FIX/calls" && grep -q -E "nmcli (device connect eno1|connection up uuid)" "$FIX/calls" \
    && pass "a failed check restores the old NetworkManager config" || fail "restore not run: $(cat "$FIX/calls")"
[ "$rc" = 0 ] && pass "a failed change still returns 0" || fail "failed change rc=$rc"

# A change that moves the SSH session off the bridge fails too.
new_case; nm_owner
printf '0 0 192.168.1.14:22 192.168.1.50:51234\n' > "$FIX/ss"
printf "%s\n    cache\n" "192.168.1.50 dev eno1 src 192.168.1.14 uid 0" > "$FIX/route-get-192.168.1.50"
good_after
printf "%s\n    cache\n" "192.168.1.50 via 192.168.1.1 dev br-wan src 192.168.1.14 uid 0" > "$FIX/route-get-192.168.1.50.after"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a changed route to the SSH peer fails the checks" ;; *) fail "ssh peer route change not caught: [$out]" ;; esac

# A wrong gateway after the change fails the checks.
new_case; nm_owner; good_after
printf '1.1.1.1 via 192.0.2.1 dev br-wan src 192.168.1.14 uid 0\n    cache\n' > "$FIX/route-get-1.1.1.1.after"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a wrong gateway after the change restores the old config" ;; *) fail "wrong gateway: [$out]" ;; esac

# A backup NIC that wins the uplink after the change fails the checks.
new_case; nm_owner; good_after
printf '1.1.1.1 via 192.168.9.1 dev eno2 src 192.168.9.5 uid 0\n    cache\n' > "$FIX/route-get-1.1.1.1.after"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a change that moves the uplink to another NIC restores the old config" ;; *) fail "uplink moved: [$out]" ;; esac

# The default-route metric is carried to the bridge.
new_case; nm_owner; good_after
lib wan_bridge_run > /dev/null
grep -q "ipv4.route-metric 100" "$FIX/calls" && pass "NetworkManager: the bridge keeps the NIC's default-route metric" || fail "nm metric: $(grep 'type bridge' "$FIX/calls")"
echo true > "$FIX/netplan-eno1.dhcp4"
got=$(lib wb_render_netplan eno1 aa:bb:cc:dd:ee:01 100 | tail -2)
[ "$got" = "$(printf '      dhcp4-overrides:\n        route-metric: 100')" ] && pass "netplan: the bridge keeps the NIC's default-route metric" || fail "netplan metric: [$got]"

# ifupdown: a failed change brings the NIC back up under its old method.
new_case
printf 'auto lo\niface lo inet loopback\n\nallow-hotplug eno1\niface eno1 inet dhcp\n' > "$ETC/network/interfaces"
echo eno1 > "$FIX/ifstate"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "ifupdown: a failed change is restored" ;; *) fail "ifupdown restore: [$out]" ;; esac
tail -1 "$FIX/ifstate" | grep -qx eno1 && grep -q "ifup eno1 inet dhcp" "$FIX/calls" \
    && [ "$(grep -c "ifup eno1 inet dhcp" "$FIX/calls")" -ge 1 ] \
    && [ "$(grep -n "ifup eno1" "$FIX/calls" | tail -1 | grep -c "inet dhcp")" = 1 ] \
    && pass "ifupdown: the restore brings eno1 up again with DHCP" || fail "ifupdown: eno1 not back on DHCP: $(grep -E 'ifup|ifdown' "$FIX/calls" | tr '\n' ';')"
cmp -s "$ETC/network/interfaces" "$(ls -d "$FIX"/backup/*)/interfaces" && pass "ifupdown: the original interfaces file is back" || fail "ifupdown: interfaces not restored"
new_case
printf 'auto lo\niface lo inet loopback\n\nallow-hotplug eno1\niface eno1 inet dhcp\n' > "$ETC/network/interfaces.real"
cp "$ETC/network/interfaces.real" "$FIX/interfaces.orig"
ln -sf "$ETC/network/interfaces.real" "$ETC/network/interfaces"
echo eno1 > "$FIX/ifstate"
lib wan_bridge_run > /dev/null
bk="$(ls -d "$FIX"/backup/*)/interfaces"
[ ! -L "$bk" ] && cmp -s "$bk" "$FIX/interfaces.orig" && cmp -s "$ETC/network/interfaces.real" "$FIX/interfaces.orig" \
    && pass "ifupdown: a symlinked interfaces file is backed up by content and restored" || fail "ifupdown symlink backup"

# More conditions.
new_case; nm_owner; echo '    iifname "eno*" tcp dport 8443 drop' > "$FIX/nft"
case "$(why)" in *"firewall rule names eno1"*) pass "an nft wildcard that matches the NIC gives a skip" ;; *) fail "nft wildcard not detected" ;; esac
new_case; nm_owner; echo '-A INPUT -i eno+ -p tcp --dport 8443 -j DROP' > "$FIX/iptables-save"
case "$(why)" in *"firewall rule names eno1"*) pass "an iptables wildcard that matches the NIC gives a skip" ;; *) fail "iptables wildcard not detected" ;; esac
new_case; nm_owner; echo '    iifname "br-wan" tcp dport 8443 accept' > "$FIX/nft"
case "$(why)" in *"firewall rule names br-wan"*) pass "an nft rule that names br-wan gives a skip" ;; *) fail "br-wan rule not detected: [$(why)]" ;; esac
new_case; nm_owner; echo '    iifgroup 5 tcp dport 8443 drop' > "$FIX/nft"
case "$(why)" in *"by group, kind, type or bridge"*) pass "an nft interface-group rule gives a skip" ;; *) fail "iifgroup rule not detected: [$(why)]" ;; esac
new_case; nm_owner; printf -- '-A INPUT -m devgroup --src-group 0x5 -j DROP\n' > "$FIX/iptables-save"
case "$(why)" in *"by group, kind, type or bridge"*) pass "an iptables devgroup rule gives a skip" ;; *) fail "devgroup rule not detected: [$(why)]" ;; esac
new_case; nm_owner; echo '    iifkind "bridge" tcp dport 8443 accept' > "$FIX/nft"
case "$(why)" in *"by group, kind, type or bridge"*) pass "an nft interface-kind rule gives a skip" ;; *) fail "iifkind rule not detected: [$(why)]" ;; esac
new_case; nm_owner; echo '-A FORWARD -m physdev --physdev-in eno1 -j ACCEPT' > "$FIX/iptables-save"
case "$(why)" in *"names eno1"*|*"by group, kind, type or bridge"*) pass "an iptables physdev rule gives a skip" ;; *) fail "physdev rule not detected: [$(why)]" ;; esac
new_case; nm_owner; echo '    iifname "ime-*" accept' > "$FIX/nft"
[ -z "$(why)" ] && pass "a wildcard that does not match the NIC is not a reason to skip" || fail "ime-* wildcard skipped: [$(why)]"
new_case; nm_owner
printf '0 0 [2001:db8::14]:22 [2001:db8::50]:51234\n' > "$FIX/ss6"
echo "2001:db8::50 from :: dev eno1 proto kernel src 2001:db8::14 metric 100 pref medium" > "$FIX/route6-get"
case "$(why)" in *"IPv6 SSH session is open"*) pass "an IPv6 SSH session on the uplink gives a skip" ;; *) fail "ipv6 ssh not detected: [$(why)]" ;; esac
new_case; nm_owner
printf 'LISTEN 0 128 [::]:2222 [::]:* users:(("sshd",pid=1,fd=3))\n' > "$FIX/ss-listen"
printf '0 0 [2001:db8::14]:2222 [2001:db8::50]:51234\n' > "$FIX/ss6"
echo "2001:db8::50 from :: dev eno1 proto kernel src 2001:db8::14 metric 100 pref medium" > "$FIX/route6-get"
case "$(why)" in *"IPv6 SSH session is open"*) pass "an IPv6 SSH session on a custom sshd port gives a skip" ;; *) fail "ipv6 custom port not detected: [$(why)]" ;; esac
new_case; nm_owner
echo "2001:db8::50 from :: dev eno1 proto kernel src 2001:db8::14 metric 100 pref medium" > "$FIX/route6-get"
case "$(SSH_CONNECTION="2001:db8::50 51234 2001:db8::14 22" why)" in *"IPv6 SSH session is open"*) pass "the installing IPv6 session gives a skip" ;; *) fail "installing ipv6 session not detected" ;; esac
new_case; nm_owner
printf '0 0 [fe80::14%%eno1]:22 [fe80::50%%eno1]:51234\n' > "$FIX/ss6"
case "$(why)" in *"IPv6 SSH session is open"*) pass "a link-local IPv6 SSH session on the NIC gives a skip" ;; *) fail "link-local session not detected: [$(why)]" ;; esac
new_case; nm_owner
printf '0 0 [fe80::14%%eno2]:22 [fe80::50%%eno2]:51234\n' > "$FIX/ss6"
case "$(why)" in *"IPv6 SSH session is open"*) pass "an IPv6 SSH session on another NIC also gives a skip" ;; *) fail "other-link session not detected" ;; esac
new_case; nm_owner
case "$(SSH_CONNECTION="fe80::50 51234 fe80::14 22" why)" in *"IPv6 SSH session is open"*) pass "an unscoped link-local installing session gives a skip" ;; *) fail "unscoped link-local not detected" ;; esac
new_case; nm_owner
echo "2: eno1    inet6 2001:db8::14/64 scope global \\       valid_lft forever preferred_lft forever" > "$FIX/addr6-eno1"
case "$(why)" in *"static IPv6 address"*) pass "a static IPv6 address on the NIC gives a skip" ;; *) fail "static ipv6 not detected: [$(why)]" ;; esac
new_case; nm_owner
echo "2: eno1    inet6 2001:db8::99/64 scope global dynamic mngtmpaddr noprefixroute \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
[ -z "$(why)" ] && pass "a SLAAC IPv6 address is not a reason to skip" || fail "slaac skipped: [$(why)]"
new_case; echo true > "$FIX/netplan-eno1.dhcp6"; echo true > "$FIX/netplan-eno1.accept-ra"
got=$(lib wb_render_netplan eno1 aa:bb:cc:dd:ee:01 | tail -2)
[ "$got" = "$(printf '      dhcp6: true\n      accept-ra: true')" ] && pass "netplan: the bridge takes the NIC's dhcp6 and accept-ra" || fail "netplan ipv6 copy: [$got]"
new_case
printf 'auto lo\niface lo inet loopback\n\nallow-hotplug eno1\niface eno1 inet dhcp\niface eno1 inet6 auto\n' > "$ETC/network/interfaces"
case "$(why)" in *"inet6 config"*) pass "ifupdown: an inet6 stanza on the NIC gives a skip" ;; *) fail "ifupdown inet6 not detected: [$(why)]" ;; esac
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n2001:db8:1::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
echo ::aa > "$FIX/nmcon-ipv6.token"; echo eui64 > "$FIX/nmcon-ipv6.addr-gen-mode"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "an IPv6 prefix missing from br-wan restores the old config" ;; *) fail "ipv6 prefix loss not caught: [$out]" ;; esac
grep -q "ipv6.token ::aa" "$FIX/calls" && grep -q "ipv6.addr-gen-mode eui64" "$FIX/calls" && pass "NetworkManager: the bridge takes the IPv6 token and addr-gen-mode" || fail "nm ipv6 token not copied"
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::5e1f/64 scope global dynamic mngtmpaddr noprefixroute \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(lib wan_bridge_run)
case "$out" in *"OK"*"2001:db8::aa/64 is now 2001:db8::5e1f/64"*"DNS"*) pass "a new stable-privacy IPv6 address on the same prefix passes and names both addresses" ;; *) fail "same prefix, new address failed: [$out]" ;; esac
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a prefix route on br-wan with no stable IPv6 address restores the old config" ;; *) fail "no ipv6 address not caught: [$out]" ;; esac
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::5e1f/64 scope global tentative dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(WB_CHECK_SECS=2 lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a tentative IPv6 address on br-wan does not pass the check" ;; *) fail "tentative address passed: [$out]" ;; esac
new_case; nm_owner; good_after
printf '%s\n' "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" "2: eno1    inet6 2001:db8:1::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n2001:db8:1::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::5e1f/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n2001:db8:1::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(WB_CHECK_SECS=2 lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a prefix whose stable address did not come back on br-wan restores the old config" ;; *) fail "missing address on second prefix passed: [$out]" ;; esac
new_case; nm_owner; good_after
printf '%s\n' "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" "2: eno1    inet6 2001:db8:9::5/128 scope global dynamic noprefixroute \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::5e1f/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(WB_CHECK_SECS=2 lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a lost DHCPv6 address outside the SLAAC prefix restores the old config" ;; *) fail "lost dhcpv6 address masked by slaac: [$out]" ;; esac
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
printf '2001:db8::/64 proto ra metric 100 pref medium\ndefault via fe80::1 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "9: br-wan    inet6 2001:db8::5e1f/64 scope global dynamic mngtmpaddr \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-br-wan.after"
printf '2001:db8::/64 proto ra metric 100 pref medium\n' > "$FIX/routes6-br-wan.after"
out=$(WB_CHECK_SECS=2 lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a lost IPv6 default route on br-wan restores the old config" ;; *) fail "lost ipv6 default passed: [$out]" ;; esac
# root reads a mode-000 directory, so the failed-backup case runs as a user only.
[ "$(id -u)" -ne 0 ] && new_case && static_netplan && good_after && chmod 000 "$ETC/netplan" && {
out=$(lib wan_bridge_run 2>/dev/null); chmod 755 "$ETC/netplan"
case "$out" in *"cannot back up"*) [ -z "$(grep 'netplan set' "$FIX/calls" 2>/dev/null)" ] && pass "netplan: a failed backup stops the move before netplan is changed" || fail "netplan changed after failed backup" ;; *) fail "failed netplan backup not caught: [$out]" ;; esac
}
new_case; nm_owner; good_after
echo "2: eno1    inet6 2001:db8::aa/128 scope global dynamic noprefixroute \\       valid_lft 86000sec preferred_lft 14000sec" > "$FIX/addr6-eno1"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) pass "a DHCPv6 address with no prefix route that is missing from br-wan restores the old config" ;; *) fail "dhcpv6 address loss not caught: [$out]" ;; esac
new_case; nm_owner; good_after
printf 'fe80::/64 proto kernel metric 256 pref medium\n2001:db8:99::/48 via 2001:db8::1 proto static metric 100 pref medium\ndefault via fe80::1 proto ra metric 100 pref medium\n' > "$FIX/routes6-eno1"
echo "2001:db8:99::/48 via 2001:db8::1" > "$FIX/nmcon-ipv6.routes"
out=$(lib wan_bridge_run)
dir=$(ls -d "$FIX"/backup/*)
[ "$(cat "$dir/routes6")" = "2001:db8:99::/48 2001:db8::1" ] && pass "only the static IPv6 route of the NIC is recorded" || fail "routes6: [$(cat "$dir/routes6")]"
case "$out" in *"old config is back"*) pass "a static IPv6 route missing from br-wan restores the old config" ;; *) fail "ipv6 route loss not caught: [$out]" ;; esac
grep -q "ipv6.routes 2001:db8:99::/48 via 2001:db8::1" "$FIX/calls" && pass "NetworkManager: the bridge takes the IPv6 routes" || fail "nm ipv6 routes not copied"
new_case; nm_owner; good_after
echo "2001:db8:99::/48 via 2001:db8::1 proto static metric 100 pref medium" > "$FIX/routes6-eno1"
echo "2001:db8:99::/48 via 2001:db8::1 proto static metric 100 pref medium" > "$FIX/routes6-br-wan.after"
out=$(lib wan_bridge_run)
case "$out" in *"OK"*) pass "a static IPv6 route that comes back on br-wan passes" ;; *) fail "ipv6 route kept but failed: [$out]" ;; esac
new_case; nm_owner; good_after; echo internal > "$FIX/nmcon-connection.zone"
lib wan_bridge_run > /dev/null
grep "type bridge" "$FIX/calls" | grep -q "connection.zone internal" && pass "NetworkManager: the bridge takes the firewalld zone of the NIC" || fail "nm zone not copied"
new_case; nm_owner; echo '-A INPUT -i eno1 -p tcp --dport 8443 -j DROP' > "$FIX/iptables-legacy-save"
case "$(why)" in *"firewall rule names eno1"*) pass "a legacy iptables rule that names the NIC gives a skip" ;; *) fail "legacy iptables rule not detected: [$(why)]" ;; esac
new_case; nm_owner; echo peap > "$FIX/nmcon-802-1x.eap"
case "$(why)" in *"uses 802.1X"*) pass "an 802.1X NetworkManager profile gives a skip" ;; *) fail "802.1X not detected: [$(why)]" ;; esac
new_case
printf 'auto lo\niface lo inet loopback\n\nallow-hotplug eno1\niface eno1 inet dhcp\n    wpa-driver wired\n    wpa-conf /etc/wpa_supplicant/wired.conf\n' > "$ETC/network/interfaces"
case "$(why)" in *"802.1X"*) pass "ifupdown wpa- options give a skip" ;; *) fail "ifupdown 802.1X not detected: [$(why)]" ;; esac
new_case; nm_owner; echo "default via 10.9.0.1 proto static metric 50" > "$FIX/routes-eno0"
case "$(why)" in *"first default route does not use eno1"*) pass "a first default route on another NIC gives a skip" ;; *) fail "first default mismatch not detected: [$(why)]" ;; esac
new_case; nm_owner; mkdir -p "$ETC/netplan"; ln -s /nonexistent "$ETC/netplan/60-spinifex-br-wan.yaml"
case "$(why)" in *"exists already"*) pass "a dangling symlink at the netplan path gives a skip" ;; *) fail "dangling symlink not detected: [$(why)]" ;; esac
new_case; nm_owner; good_after; touch "$FIX/sticky"; rm -f "$FIX/route-get-1.1.1.1.after"; : > "$FIX/addr-eno1.after"
out=$(lib wan_bridge_run)
case "$out" in *"not confirmed back"*) ! grep -qx "systemctl stop spx-wan-bridge-revert.timer" "$FIX/calls" && pass "a restore that does not bring the old address back keeps the revert timer" || fail "timer stopped before the restore was confirmed" ;; *) fail "unconfirmed restore: [$out]" ;; esac
new_case
printf 'auto lo\niface lo inet loopback\n\nallow-hotplug eno1\niface eno1 inet dhcp\n' > "$ETC/network/interfaces"
mv "$STUB/brctl" "$STUB/brctl.off"
out=$(PATH="$STUB:/usr/bin:/bin" lib wan_bridge_run)
mv "$STUB/brctl.off" "$STUB/brctl"
case "$out" in *"needs bridge-utils"*) ! grep -q "apt-get" "$FIX/calls" 2>/dev/null && pass "ifupdown with no brctl skips and installs nothing" || fail "apt ran" ;; *) fail "missing brctl: [$out]" ;; esac
new_case; nm_owner; mkdir -p "$SYS/module/nf_tables"; mv "$STUB/nft" "$STUB/nft.off"
got=$(PATH="$STUB:/usr/bin:/bin" why); mv "$STUB/nft.off" "$STUB/nft"
case "$got" in *"nf_tables is loaded but nft is not installed"*) pass "a loaded nf_tables with no nft gives a skip" ;; *) fail "unverifiable nft not detected: [$got]" ;; esac
new_case; nm_owner; mkdir -p "$SYS/module/nf_tables"
[ -z "$(why)" ] && pass "a loaded nf_tables with nft that lists the rules is not a reason to skip" || fail "nft present skipped: [$(why)]"
new_case; nm_owner; good_after; touch "$FIX/reject-apply"
out=$(lib wan_bridge_run)
case "$out" in *"old config is back"*) fail "a rejected apply unit reported a restore" ;; *"not confirmed back"*"restore.sh"*) pass "a rejected apply unit reports the restore as pending" ;; *) fail "rejected apply: [$out]" ;; esac
new_case; nm_owner; good_after; rm -f "$FIX/online"
lib wan_bridge_run > /dev/null
dir=$(ls -d "$FIX"/backup/*)
grep -q "^exit 1$" "$dir/apply.sh" && ! grep -q "curl" "$dir/apply.sh" && pass "with no internet before the change, apply.sh is complete and has no probe" || fail "no-probe apply.sh incomplete"
new_case; nm_owner; touch "$ETC/NetworkManager/conf.d/90-spinifex-br-wan.conf"
case "$(why)" in *"90-spinifex-br-wan.conf exists already"*) pass "an existing drop-in at the stage's path gives a skip" ;; *) fail "existing drop-in not detected" ;; esac
new_case; nm_owner; echo br-wan > "$FIX/nm-names"
case "$(why)" in *"connection named br-wan exists"*) pass "an existing br-wan connection gives a skip" ;; *) fail "existing connection not detected" ;; esac

if [ "$fails" -gt 0 ]; then
    echo "wan-bridge_test.sh: $fails failure(s)"
    exit 1
fi
echo "wan-bridge_test.sh: ok"

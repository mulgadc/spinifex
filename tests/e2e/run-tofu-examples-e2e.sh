#!/bin/bash
# run-tofu-examples-e2e.sh — smoke-test the public terraform workbooks.
#
# Invoked by the nightly matrix (cell #17) after bootstrap-install.sh has
# brought up a single-node cluster. For each workbook, the driver does a
# clean tofu init/apply, runs one smoke assertion, then tofu destroy.
#
# All assertions are minimal by design (one check per workbook) so the
# maintenance cost of keeping them in sync with workbook edits stays low.
#
# Expects the workbooks to be available at $WORKBOOK_DIR (defaults to the
# tarball-included ./workbooks/ directory beside this script).

set -u
cd "$(dirname "$0")"
SCRIPT_DIR="$(pwd)"

export AWS_PROFILE=spinifex
WORKBOOK_DIR="${WORKBOOK_DIR:-${SCRIPT_DIR}/workbooks}"
OPENTOFU_VERSION="${OPENTOFU_VERSION:-1.11.5}"

# awsgw and predastore are bound to the WAN IP (bootstrap-install passes --bind
# ${PRIMARY_WAN}), not loopback. Workbooks need the WAN IP for both the tofu
# provider endpoints and any CLI assertions that talk to S3 (:8443).
WAN_IP=$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{print $7; exit}')
SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=5 -o LogLevel=ERROR)

# A guest's public address, reached from where a customer would reach it. Empty
# means this host is already outside the cluster's own network, which is true of
# every hypervisor runner. Set it to host:port for a SOCKS5 proxy whose egress is
# off-network when the host is not: a cloud may refuse a public address from inside
# its own network, or admit only listed sources, and either fails a healthy cluster
# from here however well the datapath works.
PUBLIC_PROXY="${E2E_PUBLIC_PROXY:-}"

CURRENT_WORKBOOK=""

log() { echo "[$(date +%H:%M:%S)] $*"; }

# curl, from outside the cluster's network when PUBLIC_PROXY says it has to be.
# socks5h, not socks5: the proxy resolves, so a name only the far side knows
# still works.
curl_public() {
    if [ -n "$PUBLIC_PROXY" ]; then
        curl --proxy "socks5h://${PUBLIC_PROXY}" "$@"
        return
    fi
    curl "$@"
}

# PUBLIC_PROXY is for public addresses only, so this is deliberately not in
# SSH_OPTS itself: a hop added to every ssh would also divert the bastion's
# inner ssh to a private address, which no proxy can reach.
ssh_public() {
    ssh_public_cmd
    "${SSH_PUBLIC_CMD[@]}" "$@"
}

# Sets SSH_PUBLIC_CMD to the ssh argv ssh_public runs, for callers that must
# put it under timeout(1), which cannot run a shell function.
ssh_public_cmd() {
    SSH_PUBLIC_CMD=(ssh)
    [ -n "$PUBLIC_PROXY" ] && SSH_PUBLIC_CMD+=(-o "ProxyCommand=nc -X 5 -x ${PUBLIC_PROXY} %h %p")
    return 0
}

# Fail here rather than letting every assertion time out in turn: a proxy that
# is named and does not work is indistinguishable, from the far end, from a
# cluster that is not serving.
check_public_proxy() {
    [ -n "$PUBLIC_PROXY" ] || return 0
    command -v nc >/dev/null 2>&1 || {
        sudo apt-get install -y -qq netcat-openbsd >/dev/null 2>&1 || {
            log "public-address probes need nc (netcat-openbsd) for ssh over SOCKS"
            return 1
        }
    }
    # Something off-network that is not ours, so the answer is about the proxy
    # and not about the cluster.
    if ! curl_public -sf -o /dev/null --max-time 20 https://api.github.com/; then
        log "public-address probes go through SOCKS ${PUBLIC_PROXY}, which cannot reach the internet"
        return 1
    fi
    log "public-address probes go through SOCKS ${PUBLIC_PROXY} (outside this host's network)"
}

install_tofu() {
    command -v tofu >/dev/null 2>&1 && return 0
    local arch
    case "$(uname -m)" in
        x86_64)  arch=amd64 ;;
        aarch64) arch=arm64 ;;
        *) log "unsupported arch: $(uname -m)"; return 1 ;;
    esac
    local url="https://github.com/opentofu/opentofu/releases/download/v${OPENTOFU_VERSION}/tofu_${OPENTOFU_VERSION}_linux_${arch}.tar.gz"
    log "Installing OpenTofu ${OPENTOFU_VERSION} (${arch})"
    local tmp
    tmp=$(mktemp -d)
    curl -fsSL "$url" | tar -xz -C "$tmp" tofu
    sudo install -m 0755 "$tmp/tofu" /usr/local/bin/tofu
    rm -rf "$tmp"
}

# dump_ovn_state captures OVN NB port_group/ACL state and the SB Address_Set
# rows ovn-northd derives from port-group membership. Called inside run_workbook
# on assertion failure (before destroy, while VMs still exist) and again from
# the EXIT trap (after destroy, mostly for parity).
#
# SG-to-SG ACL matches like `ip4.src == $sg_<id>_ip4` resolve against SB
# Address_Sets that ovn-northd auto-derives from port-group LSP addresses; if
# this dump shows port groups with members but no matching `<pg>_ip4` address
# set (or an empty one), that pinpoints the SG enforcement break.
dump_ovn_state() {
    local label="${1:-ovn-state}"
    log "--- ${label}: ovn-nbctl ls-list ---"
    sudo ovn-nbctl --no-leader-only ls-list 2>&1 | head -40 || true
    log "--- ${label}: ovn-nbctl lr-list ---"
    sudo ovn-nbctl --no-leader-only lr-list 2>&1 | head -40 || true
    log "--- ${label}: port groups (name, ports, ACL count) ---"
    sudo ovn-nbctl --no-leader-only --bare --columns=name,ports list port_group 2>&1 | head -200 || true
    log "--- ${label}: logical_switch_port name/addresses/port_security ---"
    sudo ovn-nbctl --no-leader-only --bare --columns=name,addresses,port_security \
        list logical_switch_port 2>&1 | head -200 || true
    log "--- ${label}: NB ACLs (priority, direction, match, action) ---"
    sudo ovn-nbctl --no-leader-only --bare \
        --columns=priority,direction,match,action,name list acl 2>&1 | head -200 || true
    log "--- ${label}: SB address_sets (auto-derived from port groups) ---"
    sudo ovn-sbctl --no-leader-only --bare --columns=name,addresses list address_set 2>&1 | head -200 || true
    log "--- ${label}: SB port bindings (logical_port, mac, chassis, up) ---"
    sudo ovn-sbctl --no-leader-only --bare \
        --columns=logical_port,mac,chassis,up list port_binding 2>&1 | head -80 || true
}

# dump_eks_dns_state shows how this host resolves each EKS endpoint: through the
# resolver, and asked directly of the server the Spinifex drop-in routes it to.
dump_eks_dns_state() {
    local label="${1:-eks-dns}" name host server ip
    # The mode is printed because systemd-resolved reads the drop-in unprivileged,
    # so a root-only file is silently ignored; sudo so it shows here regardless.
    log "--- ${label}: resolved drop-in ---"
    sudo stat -c '%A %U:%G %n' /etc/systemd/resolved.conf.d /etc/systemd/resolved.conf.d/spinifex-dns.conf 2>&1 || true
    sudo cat /etc/systemd/resolved.conf.d/spinifex-dns.conf 2>&1 || true
    log "--- ${label}: resolvectl status ---"
    resolvectl status 2>&1 | head -60 || true
    server=$(sudo sed -n 's/^DNS=//p' /etc/systemd/resolved.conf.d/spinifex-dns.conf 2>/dev/null | head -1)
    server=${server:-$WAN_IP}
    for name in $(aws eks list-clusters --query 'clusters[]' --output text 2>/dev/null); do
        host=$(aws eks describe-cluster --name "$name" --query 'cluster.endpoint' --output text 2>/dev/null)
        host=${host#https://}; host=${host%%:*}; host=${host%%/*}
        [ -n "$host" ] || continue
        log "--- ${label}: resolvectl query ${host} ---"
        resolvectl query "$host" 2>&1 || true
        if [ -n "$server" ] && command -v dig >/dev/null; then
            log "--- ${label}: ${host} asked of ${server} ---"
            dig +time=3 +tries=1 @"${server%%#*}" "$host" A 2>&1 | grep -E 'status:|^[^;].*\sIN\s' || true
            ip=$(dig +short +time=3 +tries=1 @"${server%%#*}" "$host" A 2>/dev/null | grep -m1 -E '^[0-9.]+$')
            if [ -n "$ip" ]; then
                log "--- ${label}: https://${ip}:443/livez from this host ---"
                curl -sk --max-time 5 -o /dev/null -w '%{http_code}\n' "https://${ip}:443/livez" 2>&1 || true
                # The worker's own state, past this host's resolver: dialled by IP
                # with the published name still verified against the cert.
                log "--- ${label}: kubectl get nodes via ${ip} ---"
                kubectl --server "https://${ip}:443" --tls-server-name "$host" --request-timeout=15s \
                    get nodes -o wide 2>&1 | head -20 || true
            fi
        fi
    done
}

# console_text prints an instance's console output; the CLI may or may not have
# decoded the base64 the API returns.
console_text() {
    aws ec2 get-console-output --instance-id "$1" --query Output --output text 2>/dev/null |
        python3 -c '
import base64, binascii, sys
raw = sys.stdin.read().strip()
try:
    sys.stdout.write(base64.b64decode(raw, validate=True).decode("utf-8", "replace"))
except (binascii.Error, ValueError):
    sys.stdout.write(raw)
' | tr -d '\r'
}

# dump_eks_worker_state shows each cluster's nodegroups and what every worker VM
# printed on its console: the agent join happens there, out of the API's sight.
dump_eks_worker_state() {
    local label="${1:-eks-workers}" name ng iid
    for name in $(aws eks list-clusters --query 'clusters[]' --output text 2>/dev/null); do
        log "--- ${label}: describe-cluster ${name} ---"
        aws eks describe-cluster --name "$name" --output json \
            --query 'cluster.{status:status,endpoint:endpoint,vpc:resourcesVpcConfig,health:health}' 2>&1 | head -60 || true
        for ng in $(aws eks list-nodegroups --cluster-name "$name" --query 'nodegroups[]' --output text 2>/dev/null); do
            log "--- ${label}: describe-nodegroup ${name}/${ng} ---"
            aws eks describe-nodegroup --cluster-name "$name" --nodegroup-name "$ng" --output json \
                --query 'nodegroup.{status:status,health:health,subnets:subnets,resources:resources}' 2>&1 | head -60 || true
        done
        log "--- ${label}: ${name} worker instances ---"
        aws ec2 describe-instances --filters "Name=tag:spinifex:eks-cluster,Values=${name}" --output table \
            --query 'Reservations[].Instances[].[InstanceId,State.Name,PrivateIpAddress,PublicIpAddress,SubnetId,Placement.AvailabilityZone]' \
            2>&1 | head -40 || true
        for iid in $(aws ec2 describe-instances --filters "Name=tag:spinifex:eks-cluster,Values=${name}" \
            --query 'Reservations[].Instances[].InstanceId' --output text 2>/dev/null); do
            log "--- ${label}: ${iid} console, k3s/cloud-init/network lines ---"
            console_text "$iid" | grep -aiE 'k3s|cloud-init|spinifex|eks|error|fail|refused|timeout|resolv|dial|x509|certificate' |
                tail -150 || true
            log "--- ${label}: ${iid} console, last 60 lines ---"
            console_text "$iid" | tail -60 || true
        done
    done
}

cleanup() {
    EXIT_CODE=$?
    if [ "$EXIT_CODE" -ne 0 ]; then
        log "=== FAIL (workbook=${CURRENT_WORKBOOK:-<none>}) — dumping diagnostics ==="
        log "--- spx get vms ---"
        sudo -u spinifex-daemon spx get vms 2>&1 | head -80 || \
            spx get vms 2>&1 | head -80 || true
        log "--- aws ec2 describe-instances ---"
        aws ec2 describe-instances \
            --query 'Reservations[].Instances[].[InstanceId,State.Name,StateReason.Message,PrivateIpAddress,PublicIpAddress,Tags[?Key==`Name`].Value|[0]]' \
            --output table 2>&1 | head -60 || true
        log "--- spinifex service errors (last 15 min) ---"
        for svc in spinifex-daemon spinifex-awsgw spinifex-vpcd spinifex-viperblock spinifex-predastore; do
            sudo journalctl -u "$svc" --since '15 min ago' --no-pager 2>/dev/null | \
                grep -iE 'panic|fatal|level=error|ERROR' | tail -30 | \
                sed "s|^|    [${svc}] |" || true
        done
        log "--- service journals (last 200 lines each) ---"
        for svc in spinifex-nats spinifex-predastore spinifex-viperblock \
                   spinifex-daemon spinifex-awsgw spinifex-vpcd; do
            echo "=== ${svc} ==="
            sudo journalctl -u "${svc}" --no-pager -n 200 2>/dev/null || true
        done
    fi
    exit "$EXIT_CODE"
}
trap cleanup EXIT

# --- Per-workbook assertions ---

# Wait up to 150s for instance SSH readiness.
wait_for_ssh() {
    local key="$1" host="$2"
    for _ in $(seq 1 30); do
        if ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${host}" true 2>/dev/null; then
            return 0
        fi
        sleep 5
    done
    return 1
}

# Wait up to $2 seconds (default 150) for a 200 response from $1.
wait_for_http_200() {
    local url="$1" budget="${2:-150}"
    local attempts=$((budget / 5))
    for _ in $(seq 1 "$attempts"); do
        local status
        status=$(curl_public -sk -o /dev/null -w '%{http_code}' --max-time 5 "$url" 2>/dev/null || echo "000")
        if [ "$status" = "200" ]; then
            return 0
        fi
        sleep 5
    done
    return 1
}

# Wait up to $2 seconds for the target group $1 to report at least one healthy target.
wait_for_alb_healthy() {
    local tg_arn="$1" budget="${2:-300}"
    local attempts=$((budget / 10))
    for _ in $(seq 1 "$attempts"); do
        local healthy
        healthy=$(aws elbv2 describe-target-health --target-group-arn "$tg_arn" \
            --query 'length(TargetHealthDescriptions[?TargetHealth.State==`healthy`])' \
            --output text 2>/dev/null || echo "0")
        if [ "$healthy" -gt 0 ] 2>/dev/null; then
            return 0
        fi
        sleep 10
    done
    return 1
}

assert_bastion_private_subnet() {
    local bastion private key
    bastion=$(tofu output -raw bastion_public_ip)
    private=$(tofu output -raw private_instance_ip)
    key="$(pwd)/bastion-demo.pem"
    chmod 600 "$key"

    wait_for_ssh "$key" "$bastion" || {
        log "  bastion SSH not ready"
        return 1
    }
    # sshd accepts before cloud-init finishes writing ~/.ssh/bastion-demo.pem.
    # Wait up to 180s for user_data to drop the key before hopping.
    if ! ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${bastion}" \
        'for _ in $(seq 1 36); do [ -s ~/.ssh/bastion-demo.pem ] && exit 0; sleep 5; done; exit 1'; then
        log "  bastion: ~/.ssh/bastion-demo.pem never appeared (cloud-init stalled?)"
        return 1
    fi
    local inner_ssh="ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=5 -o BatchMode=yes -i ~/.ssh/bastion-demo.pem ubuntu@${private}"

    local attempt
    for attempt in $(seq 1 30); do
        if ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${bastion}" "${inner_ssh} true" 2>/dev/null; then
            ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${bastion}" "${inner_ssh} id" | grep -q '^uid=' || return 1
            assert_bastion_s3_endpoint "$bastion" "$key" "$inner_ssh"
            return $?
        fi
        sleep 5
    done
    log "  bastion→private: SSH never reachable after 150s"
    return 1
}

# The private instance has no internet route, so an S3 answer can only come
# through the workbook's gateway endpoint. An unsigned GET / must give S3's
# AccessDenied; any other answer, or none, fails.
assert_bastion_s3_endpoint() {
    local bastion="$1" key="$2" inner_ssh="$3"
    local port addrs addr attempt out rc code body
    port=$(tofu output -raw s3_gate_port)
    addrs=$(tofu output -json s3_gateway_addresses | jq -r '.[]')
    if [ -z "$addrs" ]; then
        log "  s3-endpoint: s3_gateway_addresses is empty"
        return 1
    fi
    # Sent on stdin through both SSH hops, so no quoting crosses a shell.
    # Prints the body, then the HTTP status, then curl's exit code.
    local probe='out=$(curl -sk --connect-timeout 5 --max-time 15 -w "\n%{http_code}" "https://$1:$2/"); rc=$?; printf "%s\ncurl_exit=%s\n" "$out" "$rc"'
    # 60s of wall clock per address covers every SSH hop, curl and pause.
    local deadline left
    ssh_public_cmd
    for addr in $addrs; do
        local ok=0
        deadline=$((SECONDS + 60))
        attempt=0
        while left=$((deadline - SECONDS)); [ "$left" -gt 0 ]; do
            attempt=$((attempt + 1))
            out=$(timeout "$left" "${SSH_PUBLIC_CMD[@]}" "${SSH_OPTS[@]}" -i "$key" "ubuntu@${bastion}" \
                "${inner_ssh} bash -s -- ${addr} ${port}" <<<"$probe" 2>&1)
            rc=$?
            if [ "$rc" -eq 124 ]; then
                log "  s3-endpoint ${addr}:${port}: attempt ${attempt}: no answer before the 60s deadline"
            elif [ "$rc" -ne 0 ]; then
                log "  s3-endpoint ${addr}:${port}: attempt ${attempt}: ssh exit ${rc}: $(tail -c 200 <<<"$out")"
            elif [ "$(sed -n '$p' <<<"$out")" != "curl_exit=0" ]; then
                log "  s3-endpoint ${addr}:${port}: attempt ${attempt}: curl failed, $(sed -n '$p' <<<"$out")"
            else
                code=$(sed '$d' <<<"$out" | sed -n '$p')
                body=$(sed '$d' <<<"$out" | sed '$d')
                if [ "$code" = "403" ] && grep -q '<Code>AccessDenied</Code>' <<<"$body"; then
                    log "  s3-endpoint ${addr}:${port}: AccessDenied through the endpoint"
                    ok=1
                    break
                fi
                log "  s3-endpoint ${addr}:${port}: attempt ${attempt}: HTTP ${code}: $(head -c 200 <<<"$body")"
            fi
            [ $((deadline - SECONDS)) -gt 5 ] || break
            sleep 5
        done
        [ "$ok" -eq 1 ] || { log "  s3-endpoint ${addr}:${port}: no S3 AccessDenied within 60s (${attempt} attempts)"; return 1; }
    done
}

# The workbook's aws_vpc_endpoint needs the S3 service, which the cluster
# offers only while every node reports gateway endpoints ready.
require_s3_endpoint_service() {
    local deadline=$((SECONDS + ${SPINIFEX_VPCE_ACTIVATION_TIMEOUT_S:-120})) names left
    local want="com.amazonaws.${CLUSTER_REGION}.s3"
    if [ -z "$CLUSTER_REGION" ]; then
        log "  no region in the spinifex profile, so the S3 endpoint service name is unknown"
        return 1
    fi
    while left=$((deadline - SECONDS)); [ "$left" -gt 0 ]; do
        if names=$(timeout "$left" aws ec2 describe-vpc-endpoint-services --service-names "$want" \
            --query 'ServiceNames' --output text 2>&1) && tr '\t' '\n' <<<"$names" | grep -qxF "$want"; then
            return 0
        fi
        [ $((deadline - SECONDS)) -gt 5 ] || break
        sleep 5
    done
    log "  the cluster does not offer ${want} (last answer: ${names:-none}); check spx admin cluster status for a node whose gateway endpoints are not ready"
    return 1
}

assert_nginx_alb() {
    # ALB DNS (*.elb.spinifex.local) isn't resolvable from the host — README
    # documents fetching the public IP via elbv2 describe-load-balancers.
    local name ip tg_arn attempt
    name=$(tofu output -raw alb_name)

    # Retry describe-load-balancers: the gateway intermittently returns
    # InternalError during ALB provisioning while the lb-agent VM is booting.
    ip=""
    for attempt in 1 2 3 4 5 6; do
        ip=$(aws elbv2 describe-load-balancers --names "$name" \
            --query 'LoadBalancers[0].AvailabilityZones[].LoadBalancerAddresses[].IpAddress' \
            --output text 2>/dev/null | awk '{print $1}')
        if [ -n "$ip" ] && [ "$ip" != "None" ]; then
            break
        fi
        log "  nginx-alb: describe-load-balancers attempt ${attempt} returned no IP, retrying in 10s"
        sleep 10
    done
    if [ -z "$ip" ] || [ "$ip" = "None" ]; then
        log "  nginx-alb: no public IP for ${name} after retries"
        return 1
    fi
    log "  nginx-alb: ALB ${name} public IP ${ip}"

    tg_arn=$(aws elbv2 describe-target-groups --names nginx-alb-tg \
        --query 'TargetGroups[0].TargetGroupArn' --output text 2>/dev/null)
    if [ -z "$tg_arn" ] || [ "$tg_arn" = "None" ]; then
        log "  nginx-alb: could not resolve target group ARN"
        return 1
    fi

    wait_for_alb_healthy "$tg_arn" 300 || {
        log "  nginx-alb: no healthy targets after 300s"
        return 1
    }

    wait_for_http_200 "http://${ip}/" 300 || {
        log "  nginx-alb: targets healthy but no HTTP 200 after 300s"
        return 1
    }

    # Every server reads its key from Parameter Store with its instance role.
    wait_for_api_key "$ip" 1 || return 1

    # A replaced key reaches the running servers, which keep their instances.
    local before after
    before=$(tofu output -json instance_ids)
    if ! tofu apply -auto-approve "${apply_args[@]}" -replace=random_password.api_key >/dev/null; then
        log "  nginx-alb: could not replace the API key"
        return 1
    fi
    after=$(tofu output -json instance_ids)
    if [ "$before" != "$after" ]; then
        log "  nginx-alb: replacing the API key replaced instances: ${before} -> ${after}"
        return 1
    fi
    wait_for_api_key "$ip" 2
}

# wait_for_api_key waits until every web server answers /api/status through the
# load balancer with the given SecureString version accepted by the mock API.
wait_for_api_key() {
    local ip="$1" version="$2" want seen="" count=0 name deadline=$((SECONDS + 120))
    want=$(tofu output -json instance_ids | grep -o 'i-[0-9a-f]*' | wc -l)
    while [ "$SECONDS" -lt "$deadline" ]; do
        name=$(curl_public -s --max-time 5 "http://${ip}/api/status" |
            grep '"api_status": 200, .*"api_key_type": "SecureString", "api_key_version": '"${version}"',' |
            grep -o 'nginx-alb-[0-9]*')
        case " ${seen} " in
            *" ${name} "*) sleep 1 ;;
            *) seen="${seen} ${name}"; count=$((count + 1)) ;;
        esac
        if [ "$count" -eq "$want" ]; then
            log "  nginx-alb: all ${want} servers use version ${version} of the API key"
            return 0
        fi
    done
    log "  nginx-alb: ${count} of ${want} servers use version ${version} of the API key after 120s; last answer: $(curl_public -s --max-time 5 "http://${ip}/api/status")"
    return 1
}

# dump_guest_apt shows cloud-init's result, apt's error lines and the boot log tail.
# cloud-init keeps no output of a failed packages: install, so its packages ($4)
# are downloaded again to show apt's error. Best-effort; always returns 0.
dump_guest_apt() {
    local key="$1" host="$2" label="$3" packages="${4:-}"
    chmod 600 "$key" 2>/dev/null || true
    log "--- ${label} guest: cloud-init status, apt errors, boot log tail ---"
    ssh_public "${SSH_OPTS[@]}" -o ServerAliveInterval=5 -o ServerAliveCountMax=3 -i "$key" "ubuntu@${host}" '
        echo "== cloud-init status =="; timeout 20 cloud-init status --long 2>/dev/null || true
        echo "== apt errors =="
        sudo timeout 20 grep -aE "^(E|Err|W):|Failed to fetch|Unable to|Could not|Hash Sum|Temporary failure" \
            /var/log/cloud-init-output.log 2>/dev/null | tail -40 || true
        echo "== /var/log/cloud-init-output.log (tail 80) =="
        sudo timeout 20 tail -n 80 /var/log/cloud-init-output.log 2>/dev/null || true
        if [ -n "'"$packages"'" ]; then
            echo "== apt-get install --download-only '"$packages"' (now) =="
            sudo timeout 120 apt-get install --download-only -y -q '"$packages"' 2>&1 | tail -20 || true
        fi
    ' 2>&1 | sed "s|^|    |" || log "  ${label}: guest SSH unreachable for the cloud-init dump"
    return 0
}

assert_nginx_webserver() {
    local ip
    ip=$(tofu output -raw public_ip)
    wait_for_http_200 "http://${ip}/" && return 0
    log "  nginx-webserver: no HTTP 200 from http://${ip}/"
    dump_guest_apt "$(pwd)/nginx-demo.pem" "$ip" nginx-webserver
    return 1
}

# The DB endpoint is a private VPC address and there is no publicly_accessible
# mode, so nothing on the runner can reach it. The assertion therefore runs psql
# from the workbook's client VM over SSH — which is also what proves the
# security-group rule admitting :5432 from the client group is enforced.
assert_rds_quickstart() {
    local ip key endpoint query_output
    ip=$(tofu output -raw client_public_ip)
    endpoint=$(tofu output -raw db_address)
    key="$(pwd)/rds-quickstart-client.pem"
    chmod 600 "$key"

    log "  rds-quickstart: endpoint ${endpoint}, client ${ip}"

    wait_for_ssh "$key" "$ip" || {
        log "  rds-quickstart: client SSH not ready"
        return 1
    }

    # cloud-init installs psql and writes .pgpass after sshd starts. Bound the
    # wait so a stalled guest still produces diagnostics within the cell budget.
    if ! ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${ip}" \
        'timeout 300 cloud-init status --wait >/dev/null && command -v psql >/dev/null && test -s "$HOME/.pgpass"'; then
        log "  rds-quickstart: client bootstrap incomplete after 300s"
        dump_guest_apt "$key" "$ip" rds-quickstart postgresql-client
        return 1
    fi

    # A round-trip rather than a bare connect also proves the engine can write.
    # Use a login shell so /etc/profile.d supplies the PostgreSQL connection.
    if ! query_output=$(printf '%s\n' \
        "CREATE TABLE IF NOT EXISTS smoke (id int primary key, note text);" \
        "INSERT INTO smoke VALUES (1, 'nightly') ON CONFLICT (id) DO UPDATE SET note = 'nightly';" \
        "SELECT note FROM smoke WHERE id = 1;" |
        ssh_public "${SSH_OPTS[@]}" -i "$key" "ubuntu@${ip}" \
            'bash -lc "psql -v ON_ERROR_STOP=1 -tA"' 2>&1); then
        log "  rds-quickstart: SQL round-trip failed"
        printf '%s\n' "$query_output" | sed 's|^|    |'
        return 1
    fi

    if [ "$(printf '%s\n' "$query_output" | tail -1)" != "nightly" ]; then
        log "  rds-quickstart: SQL round-trip returned an unexpected result"
        printf '%s\n' "$query_output" | sed 's|^|    |'
        return 1
    fi
}

# dump_s3_webapp_guest SSHes into the webapp instance and tails cloud-init's
# output log plus the s3-webapp unit status, so a first-boot apt/pip/egress
# failure is distinguishable from a control-plane regression in the bundle.
# Best-effort: a missing key or unreachable SSH just logs and returns.
dump_s3_webapp_guest() {
    local host="$1" key="$(pwd)/s3-webapp-demo.pem"
    if [ ! -f "$key" ]; then
        log "  s3-webapp: ${key} missing, skipping guest cloud-init dump"
        return 0
    fi
    dump_guest_apt "$key" "$host" s3-webapp
    log "--- s3-webapp guest: unit status ---"
    ssh_public "${SSH_OPTS[@]}" -o ServerAliveInterval=5 -o ServerAliveCountMax=3 -i "$key" "ubuntu@${host}" \
        'timeout 20 systemctl status s3-webapp --no-pager 2>/dev/null | head -20 || true' 2>&1 |
        sed "s|^|    |" || log "  s3-webapp: guest SSH unreachable for the unit status"
}

hmac_sha256() {
    printf '%s' "$2" | openssl dgst -sha256 -mac HMAC -macopt "$1" | awk '{print $NF}'
}

# s3_presign_put prints a presigned PUT URL, as a page that uploads straight to
# a bucket is given one. The CLI presigns only GET, so this signs the query
# itself (SigV4, UNSIGNED-PAYLOAD).
s3_presign_put() {
    local host="$1" bucket="$2" key="$3" region="$4" ak="$5" sk="$6"
    local now day scope query creq sts kd part
    now=$(date -u +%Y%m%dT%H%M%SZ)
    day=${now%%T*}
    scope="${day}/${region}/s3/aws4_request"
    query="X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=${ak}%2F${scope//\//%2F}"
    query+="&X-Amz-Date=${now}&X-Amz-Expires=300&X-Amz-SignedHeaders=host"
    creq=$(printf 'PUT\n/%s/%s\n%s\nhost:%s\n\nhost\nUNSIGNED-PAYLOAD' "$bucket" "$key" "$query" "$host")
    sts=$(printf 'AWS4-HMAC-SHA256\n%s\n%s\n%s' "$now" "$scope" "$(printf '%s' "$creq" | sha256sum | cut -d' ' -f1)")
    kd=$(hmac_sha256 "key:AWS4${sk}" "$day")
    for part in "$region" s3 aws4_request; do
        kd=$(hmac_sha256 "hexkey:${kd}" "$part")
    done
    echo "https://${host}/${bucket}/${key}?${query}&X-Amz-Signature=$(hmac_sha256 "hexkey:${kd}" "$sts")"
}

# cors_response prints the status and headers of one request sent with the
# Origin header $1. Header names are lower-cased; values are kept as sent.
cors_response() {
    local origin="$1"
    shift
    curl -s -o /dev/null -D - --max-time 15 -H "Origin: ${origin}" "$@" | tr -d '\r' |
        awk 'BEGIN { FS = OFS = ": " } NR > 1 && NF > 1 { $1 = tolower($1) } { print }'
}

# expect_cors checks one response: its status, and that it carries the CORS
# headers for $origin allowing $method (default PUT), or none and no Vary.
expect_cors() {
    local step="$1" resp="$2" status="$3" origin="$4" method="${5:-PUT}"
    local got
    got=$(awk 'NR==1 {print $2}' <<<"$resp")
    if [ "$got" = "$status" ]; then
        if [ -z "$origin" ]; then
            ! grep -qE '^(access-control-|vary:)' <<<"$resp" && return 0
        elif grep -qx "access-control-allow-origin: ${origin}" <<<"$resp" &&
            grep -qE "^access-control-allow-methods: (.*[ ,])?${method}(,|$)" <<<"$resp" &&
            grep -qiE '^vary: (.*[ ,])?origin(,|$)' <<<"$resp"; then
            return 0
        fi
    fi
    log "  s3-webapp: ${step}: want ${status} with CORS headers for '${origin:-no origin}', got:"
    sed 's|^|    |' <<<"$resp"
    return 1
}

# assert_s3_cors_browser_flow makes the requests a page on an allowed origin
# makes: a preflight, a presigned PUT, a signed GET and a GET of an absent key.
# Each carries the CORS headers; an origin no rule allows gets none.
assert_s3_cors_browser_flow() {
    local bucket="$1" allowed="https://app.example.com" other="https://other.example.com"
    local host="${WAN_IP}:8443" region="${CLUSTER_REGION:-ap-southeast-2}" key
    local ak sk put_url origins resp header rc=0
    local signed_headers="authorization,x-amz-content-sha256,x-amz-date"
    key="cors-$(date +%s).txt"
    ak=$(aws configure get aws_access_key_id)
    sk=$(aws configure get aws_secret_access_key)
    local -a sigv4=(--aws-sigv4 "aws:amz:${region}:s3" --user "${ak}:${sk}")

    origins=$(aws s3api get-bucket-cors --bucket "$bucket" --endpoint-url "https://${host}" \
        --query 'CORSRules[0].AllowedOrigins' --output text 2>&1)
    if [ "$origins" != "$allowed" ]; then
        log "  s3-webapp: get-bucket-cors does not return the origin Terraform set: ${origins}"
        return 1
    fi

    put_url=$(s3_presign_put "$host" "$bucket" "$key" "$region" "$ak" "$sk")
    expect_cors preflight "$(cors_response "$allowed" -X OPTIONS \
        -H 'Access-Control-Request-Method: PUT' "https://${host}/${bucket}/${key}")" 200 "$allowed" || rc=1
    expect_cors "presigned PUT" "$(cors_response "$allowed" -X PUT --data-binary cors-e2e "$put_url")" 200 "$allowed" || rc=1
    # A browser asks first whether it may send the signed GET's SigV4 headers.
    resp=$(cors_response "$allowed" -X OPTIONS -H 'Access-Control-Request-Method: GET' \
        -H "Access-Control-Request-Headers: ${signed_headers}" "https://${host}/${bucket}/${key}")
    expect_cors "signed GET preflight" "$resp" 200 "$allowed" GET || rc=1
    for header in ${signed_headers//,/ }; do
        if ! grep -qiE "^access-control-allow-headers: (.*[ ,])?${header}(,|$)" <<<"$resp"; then
            log "  s3-webapp: signed GET preflight does not allow ${header}"
            rc=1
        fi
    done
    expect_cors "signed GET" "$(cors_response "$allowed" "${sigv4[@]}" "https://${host}/${bucket}/${key}")" 200 "$allowed" || rc=1
    expect_cors "GET of an absent key" "$(cors_response "$allowed" "${sigv4[@]}" \
        "https://${host}/${bucket}/${key}.absent")" 404 "$allowed" || rc=1

    expect_cors "preflight from another origin" "$(cors_response "$other" -X OPTIONS \
        -H 'Access-Control-Request-Method: PUT' "https://${host}/${bucket}/${key}")" 403 "" || rc=1
    expect_cors "presigned PUT from another origin" "$(cors_response "$other" -X PUT \
        --data-binary cors-e2e "$put_url")" 200 "" || rc=1
    expect_cors "signed GET from another origin" "$(cors_response "$other" "${sigv4[@]}" \
        "https://${host}/${bucket}/${key}")" 200 "" || rc=1
    expect_cors "GET of an absent key from another origin" "$(cors_response "$other" "${sigv4[@]}" \
        "https://${host}/${bucket}/${key}.absent")" 404 "" || rc=1
    return "$rc"
}

assert_s3_webapp() {
    # Prove the INSTANCE wrote to S3 with IMDS-sourced STS creds: upload a file
    # through the app (PutObject), then read it back from the listing (ListBucket
    # + GetObject link). This exercises the full IMDS -> STS -> IAM ->
    # predastore-authz path and fails closed if any link regresses — a
    # harness-side CLI upload would still pass with IMDS broken.
    local ip sentinel tmp
    ip=$(tofu output -raw public_ip)
    sentinel="spinifex-nightly-$(date +%s).txt"

    # 420s budget: this is the heaviest first-boot of any workbook — cloud-init
    # runs apt-get install python3-pip/venv + pip install flask boto3 before the
    # listener binds :80. The default 150s isn't enough on a slow runner / PyPI.
    wait_for_http_200 "http://${ip}/" 420 || {
        log "  s3-webapp: webapp not reachable on http://${ip}/ after 420s"
        dump_s3_webapp_guest "$ip"
        return 1
    }

    tmp=$(mktemp)
    echo "nightly-smoke" > "$tmp"
    if ! curl_public -sf -F "file=@${tmp};filename=${sentinel}" "http://${ip}/upload" >/dev/null; then
        rm -f "$tmp"
        log "  s3-webapp: upload via app failed (IMDS -> STS -> S3 PutObject?)"
        return 1
    fi
    rm -f "$tmp"

    curl_public -sf "http://${ip}/" | grep -q "$sentinel" || return 1

    # The bucket carries tags, and a clean plan over them is the gate: the AWS
    # provider reads them through S3 Control at https://{account}.{endpoint},
    # a name no IP endpoint can resolve, so this is what catches that regressing.
    local bucket tags
    bucket=$(tofu output -raw bucket_name)
    tags=$(aws s3api get-bucket-tagging --bucket "$bucket" \
        --endpoint-url "https://${WAN_IP}:8443" --output text 2>&1) || {
        log "  s3-webapp: get-bucket-tagging failed for ${bucket}: ${tags}"
        return 1
    }
    grep -q "s3-webapp" <<<"$tags" || {
        log "  s3-webapp: bucket ${bucket} did not carry the tags Terraform set: ${tags}"
        return 1
    }

    assert_s3_cors_browser_flow "$bucket"
}

# A container instance registers only after its agent has booted, read IMDS, and
# reached the gateway, so the service reaching its desired count proves the whole
# ECS path rather than just that CreateService was accepted. The ALB check is the
# same shape as nginx-alb's: .elb.spinifex.local does not resolve here, so the
# public address comes from describe-load-balancers.
assert_ecs_quickstart() {
    local cluster service name ip tg_arn
    cluster=$(tofu output -raw cluster_arn)
    cluster=${cluster##*/}
    service=$(tofu output -raw service_name)

    local budget=420 running desired
    while [ "$budget" -gt 0 ]; do
        read -r running desired <<<"$(aws ecs describe-services --cluster "$cluster" --services "$service" \
            --query 'services[0].[runningCount,desiredCount]' --output text 2>/dev/null)"
        if [ -n "${desired:-}" ] && [ "$desired" != "None" ] && [ "$running" = "$desired" ] && [ "$running" != "0" ]; then
            break
        fi
        sleep 10
        budget=$((budget - 10))
    done
    if [ "$budget" -le 0 ]; then
        log "  ecs-quickstart: service ${service} never reached its desired count (${running:-?}/${desired:-?})"
        aws ecs list-container-instances --cluster "$cluster" --output text 2>&1 | sed 's|^|    |' || true
        return 1
    fi
    log "  ecs-quickstart: service ${service} running ${running}/${desired}"

    name=$(tofu output -raw alb_name)
    ip=$(aws elbv2 describe-load-balancers --names "$name" \
        --query 'LoadBalancers[0].AvailabilityZones[].LoadBalancerAddresses[].IpAddress' \
        --output text 2>/dev/null | awk '{print $1}')
    if [ -z "$ip" ] || [ "$ip" = "None" ]; then
        log "  ecs-quickstart: no public IP for ${name}"
        return 1
    fi
    tg_arn=$(aws elbv2 describe-target-groups --names "${cluster}-tg" \
        --query 'TargetGroups[0].TargetGroupArn' --output text 2>/dev/null)
    if [ -n "$tg_arn" ] && [ "$tg_arn" != "None" ]; then
        wait_for_alb_healthy "$tg_arn" 300 || {
            log "  ecs-quickstart: no healthy targets after 300s"
            return 1
        }
    fi
    wait_for_http_200 "http://${ip}/" 300 || {
        log "  ecs-quickstart: ALB ${ip} never returned 200"
        return 1
    }
}

# The cluster module stops at a running control plane and worker node group; the
# demo app lives in the nested workloads/ module and needs an image pushed to ECR
# first, which is outside what this harness builds. So the assertion is that the
# cluster is ACTIVE, the node group is ACTIVE, and every worker registered with
# the API server as Ready — the part that proves EKS on this cluster works.
#
# Shared by every EKS workbook: they differ in what they layer on top, and all
# three stand or fall on the same three facts underneath.
assert_eks_cluster_ready() {
    local label="$1" name desired budget=900 status
    name=$(tofu output -raw cluster_name)
    desired=$(tofu output -raw node_desired_size)

    while [ "$budget" -gt 0 ]; do
        status=$(aws eks describe-cluster --name "$name" --query 'cluster.status' --output text 2>/dev/null)
        [ "$status" = "ACTIVE" ] && break
        [ "$status" = "FAILED" ] && { log "  ${label}: cluster ${name} FAILED"; return 1; }
        sleep 15
        budget=$((budget - 15))
    done
    if [ "$status" != "ACTIVE" ]; then
        log "  ${label}: cluster ${name} still ${status:-unknown} after 900s"
        return 1
    fi
    log "  ${label}: cluster ${name} ACTIVE"

    if ! command -v kubectl >/dev/null 2>&1; then
        local kver
        kver=$(curl -fsSL https://dl.k8s.io/release/stable.txt 2>/dev/null || echo v1.32.0)
        local karch
        case "$(uname -m)" in
            aarch64) karch=arm64 ;;
            *) karch=amd64 ;;
        esac
        curl -fsSL -o /tmp/kubectl "https://dl.k8s.io/release/${kver}/bin/linux/${karch}/kubectl" &&
            sudo install -m 0755 /tmp/kubectl /usr/local/bin/kubectl || {
            log "  ${label}: kubectl unavailable, cannot check node readiness"
            return 1
        }
    fi
    aws eks update-kubeconfig --name "$name" >/dev/null 2>&1 || {
        log "  ${label}: update-kubeconfig failed"
        return 1
    }

    # Count agents, not every node. The control plane is three K3s servers, so
    # an unfiltered count reaches a one-worker cluster's desired size before any
    # worker joins — the assertion passes on exactly the failure it exists to
    # catch. Node-group workers boot as k3s-agent and carry no control-plane
    # role label (scripts/images/eks-node/eks-node-role.sh).
    budget=600
    local ready
    while [ "$budget" -gt 0 ]; do
        ready=$(kubectl get nodes --no-headers -l '!node-role.kubernetes.io/control-plane' 2>/dev/null |
            awk '$2=="Ready"' | wc -l)
        [ "$ready" -ge "$desired" ] 2>/dev/null && break
        sleep 15
        budget=$((budget - 15))
    done
    if [ "${ready:-0}" -lt "$desired" ] 2>/dev/null; then
        log "  ${label}: ${ready:-0}/${desired} workers Ready after 600s"
        kubectl get nodes 2>&1 | sed 's|^|    |' || true
        return 1
    fi
    log "  ${label}: ${ready}/${desired} workers Ready"
}

assert_eks_quickstart() {
    assert_eks_cluster_ready eks-quickstart
}

# Same cluster assertion, over a harder network: these two put their workers in
# private subnets behind a NAT gateway, so a worker only registers if its egress
# to the cluster endpoint and to ECR survives the whole NAT path. A worker that
# never reaches Ready here, with eks-quickstart passing, is a NAT gateway fault
# and not an EKS one.
assert_eks_https_ingress() {
    assert_eks_cluster_ready eks-https-ingress
}

assert_eks_gitops_argocd() {
    assert_eks_cluster_ready eks-gitops-argocd
}

# Workbooks whose describe path has to round-trip every attribute their config
# sets. A second plan on these must be empty; a diff is a describe response that
# failed to echo back a field Terraform sent, which makes the provider unusable
# while every individual API call still looks correct.
#
# Opt-in rather than universal: most original workbooks were never written
# against this assertion, and a pre-existing diff in one of them would fail a
# suite that is otherwise reporting on something else.
CLEAN_PLAN_WORKBOOKS=" nginx-alb rds-quickstart bastion-private-subnet s3-webapp "

assert_clean_plan() {
    local example="$1"
    shift
    case "$CLEAN_PLAN_WORKBOOKS" in
        *" ${example} "*) ;;
        *) return 0 ;;
    esac

    local out rc
    out=$(tofu plan -detailed-exitcode -input=false -no-color "$@" 2>&1)
    rc=$?
    case "$rc" in
        0) log "  ${example}: second plan is clean" ; return 0 ;;
        2) log "  ${example}: second plan is not empty — a describe is not echoing back what apply sent" ;;
        *) log "  ${example}: second plan errored (exit ${rc})" ;;
    esac
    echo "$out" | tail -60 | sed "s|^|    |"
    return 1
}

# RDS resolves its database VM image from all three tags. Check this before
# applying any workbook so a missing operator prerequisite does not surface as
# provider retries during the final, most expensive example.
require_rds_image() {
    local image_ids
    if ! image_ids=$(aws ec2 describe-images \
        --filters \
            'Name=tag:spinifex:managed-by,Values=rds' \
            'Name=tag:engine,Values=postgres' \
            'Name=tag:engine-version,Values=18' \
        --query 'Images[].ImageId' --output text); then
        log "RDS AMI preflight: describe-images failed"
        return 1
    fi
    if [ -z "$image_ids" ] || [ "$image_ids" = "None" ]; then
        log "RDS AMI preflight: spinifex-rds-postgres is not registered"
        log "Run: spx admin images import --name spinifex-rds-postgres"
        return 1
    fi
    log "RDS AMI preflight: found ${image_ids}"
}

# Pick an instance type available on this cluster. Workbooks default to
# t3.small (Intel); on AMD-only hosts t3 isn't registered, so we query and
# fall back to the smallest type meeting the floor (matches the nginx-alb
# README's documented approach). Defaults to 2 vCPU / 1 GiB; callers that need
# more headroom, such as an EKS worker, pass their own.
# gb10.* types run as GPU system containers, not as VMs that boot the workbook
# images, so the driver never picks one.
detect_instance_type() {
    local vcpus="${1:-2}" mib="${2:-1024}"
    local endpoint="https://${WAN_IP}:9999"
    local picked
    picked=$(aws --endpoint-url "$endpoint" ec2 describe-instance-types \
        --query "sort_by(InstanceTypes[?VCpuInfo.DefaultVCpus>=\`${vcpus}\` && MemoryInfo.SizeInMiB>=\`${mib}\` && !starts_with(InstanceType, 'gb10.')], &MemoryInfo.SizeInMiB)[0].InstanceType" \
        --output text 2>/dev/null || true)
    if [ -z "$picked" ] || [ "$picked" = "None" ]; then
        picked=$(aws --endpoint-url "$endpoint" ec2 describe-instance-types \
            --query "InstanceTypes[?!starts_with(InstanceType, 'gb10.')] | [0].InstanceType" --output text 2>/dev/null || true)
    fi
    echo "$picked"
}

INSTANCE_TYPE=""
CLUSTER_REGION=$(aws configure get region --profile spinifex 2>/dev/null || true)

# --- Backup round trip ---
#
# BACKUP_ROUNDTRIP=1 dumps the s3-webapp bucket and root volume, lets the
# workbook teardown remove them, loads both and checks the restored state.

RT_ENABLED=0
[ "${BACKUP_ROUNDTRIP:-}" = "1" ] && RT_ENABLED=1
RT_WORKBOOK="s3-webapp"
RT_TNAME="TestTofuWorkbook_${RT_WORKBOOK//-/_}/backup_roundtrip"
RT_BUCKET=""
RT_DIR=""
RT_VOL=""
RT_SIZE=""
RT_SNAP=""
RT_RAN=0
RT_RC=0
RT_FAILED=0
RT_S3_OWNED=0
RT_LAST_OUT=""
RT_START=0

rt_active() { [ "$RT_ENABLED" = "1" ] && [ "$1" = "$RT_WORKBOOK" ]; }

rt_fail() {
    log "  backup round trip: FAIL: $*"
    RT_FAILED=1
    RT_RC=1
    return 1
}

rt_s3api() { aws s3api --endpoint-url "https://${WAN_IP}:8443" "$@"; }

rt_spx_s3() { spx admin s3 "$@" --endpoint-url "https://${WAN_IP}:8443" --profile spinifex; }

# Runs spx and logs its output, so the RCA bundle shows what each step did.
rt_spx() {
    local out rc
    out=$("$@" 2>&1)
    rc=$?
    sed 's|^|    |' <<<"$out"
    RT_LAST_OUT="$out"
    return "$rc"
}

# A bucket name per run, so the round trip never touches another client's bucket.
rt_prepare() {
    RT_BUCKET="bkrt-$(date +%s)-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
    RT_VOL="" RT_SIZE="" RT_SNAP="" RT_FAILED=0 RT_S3_OWNED=0
    RT_RAN=1
    RT_RC=1
    RT_START=$SECONDS
    echo "=== RUN   ${RT_TNAME}"
    RT_DIR=$(mktemp -d "${HOME}/backup-roundtrip.XXXXXX") && [ -d "$RT_DIR" ] ||
        { RT_DIR=""; rt_fail "cannot create a work directory under ${HOME}"; return 1; }
    log "  backup round trip: bucket ${RT_BUCKET}, work directory ${RT_DIR}"
}

# Writes <dir>/s3-copy/index.tsv: one "n<TAB>key" line per object, with the
# body in <n>.body and its content type and metadata in <n>.head.
rt_copy_bucket() {
    local dest="$1" keys n=0 key
    mkdir -p "$dest"
    : > "$dest/index.tsv"
    keys=$(rt_s3api list-objects-v2 --bucket "$RT_BUCKET" --query 'Contents[].Key' --output json) ||
        return 1
    while IFS= read -r key; do
        [ -n "$key" ] || continue
        n=$((n + 1))
        rt_s3api get-object --bucket "$RT_BUCKET" --key "$key" "$dest/$n.body" >/dev/null || return 1
        rt_s3api head-object --bucket "$RT_BUCKET" --key "$key" \
            --query '{ContentType: ContentType, Metadata: Metadata}' --output json > "$dest/$n.head" || return 1
        printf '%s\t%s\n' "$n" "$key" >> "$dest/index.tsv"
    done < <(jq -r '.[]? // empty' <<<"$keys")
    [ "$n" -gt 0 ] || { log "  backup round trip: bucket ${RT_BUCKET} holds no objects"; return 1; }
}

rt_capture() {
    local iid seed n vstate istate
    iid=$(tofu output -raw instance_id 2>/dev/null) && [ -n "$iid" ] ||
        { rt_fail "the workbook gives no instance_id output"; return 1; }

    log "  backup round trip: seed an object with a content type and metadata"
    seed="$RT_DIR/seed.bin"
    head -c 65536 /dev/urandom > "$seed"
    rt_s3api put-object --bucket "$RT_BUCKET" --key roundtrip/seed.bin --body "$seed" \
        --content-type application/x-roundtrip --metadata roundtrip=seed >/dev/null ||
        { rt_fail "put-object of the seed object"; return 1; }

    log "  backup round trip: copy the bucket before the dump"
    rt_copy_bucket "$RT_DIR/s3-copy" || { rt_fail "copy of bucket ${RT_BUCKET}"; return 1; }
    n=$(awk -F'\t' '$2 == "roundtrip/seed.bin" {print $1}' "$RT_DIR/s3-copy/index.tsv")
    [ -n "$n" ] && jq -e '.ContentType == "application/x-roundtrip" and .Metadata.roundtrip == "seed"' \
        "$RT_DIR/s3-copy/$n.head" >/dev/null ||
        { rt_fail "the seed object in the copy lacks its content type or metadata"; return 1; }

    log "  backup round trip: find the root volume of ${iid}"
    RT_VOL=$(aws ec2 describe-instances --instance-ids "$iid" \
        --query 'Reservations[0].Instances[0].[RootDeviceName, BlockDeviceMappings]' --output json |
        jq -r '.[0] as $root | .[1][] | select(.DeviceName == $root) | .Ebs.VolumeId')
    [ -n "$RT_VOL" ] || { rt_fail "cannot find the root volume of ${iid}"; return 1; }
    read -r RT_SIZE RT_SNAP vstate < <(aws ec2 describe-volumes --volume-ids "$RT_VOL" \
        --query 'Volumes[0].[Size, SnapshotId, State]' --output text)
    log "  backup round trip: root volume ${RT_VOL}, ${RT_SIZE} GiB, snapshot ${RT_SNAP}"
    istate=$(aws ec2 describe-instances --instance-ids "$iid" \
        --query 'Reservations[0].Instances[0].State.Name' --output text)
    [ "$istate" = running ] && [ "$vstate" = in-use ] ||
        { rt_fail "the dump needs ${iid} running and ${RT_VOL} in-use: got ${istate}, ${vstate}"; return 1; }

    log "  backup round trip: spx admin ebs dump while ${RT_VOL} is attached"
    rt_spx spx admin ebs dump "$RT_DIR/ebs" --exclude '*' --include "*/${RT_VOL}" ||
        { rt_fail "spx admin ebs dump"; return 1; }
    cp "$RT_DIR/ebs/manifest.json" "$RT_DIR/ebs-manifest.json"

    log "  backup round trip: stop ${iid} and detach its root volume"
    aws ec2 stop-instances --instance-ids "$iid" >/dev/null &&
        aws ec2 wait instance-stopped --instance-ids "$iid" ||
        { rt_fail "stop of ${iid}"; return 1; }
    aws ec2 detach-volume --volume-id "$RT_VOL" >/dev/null &&
        aws ec2 wait volume-available --volume-ids "$RT_VOL" ||
        { rt_fail "detach of root volume ${RT_VOL}"; return 1; }

    log "  backup round trip: spx admin s3 dump"
    rt_spx rt_spx_s3 dump "s3://${RT_BUCKET}" -o "$RT_DIR/s3.tar.zst" ||
        { rt_fail "spx admin s3 dump"; return 1; }
}

# Waits until the volume is gone: DeleteVolume returns while it is deleting.
rt_wait_volume_gone() {
    local deadline=$((SECONDS + 300)) out
    while [ "$SECONDS" -lt "$deadline" ]; do
        if out=$(aws ec2 describe-volumes --volume-ids "$1" --query 'Volumes[0].State' --output text 2>&1); then
            log "  backup round trip: ${1} is ${out}"
        elif grep -q 'InvalidVolume.NotFound' <<<"$out"; then
            return 0
        else
            log "  backup round trip: describe-volumes ${1}: ${out}"
            return 1
        fi
        sleep 5
    done
    log "  backup round trip: ${1} still exists after 300s"
    return 1
}

# The (key, sha256) set of the selected and dependency objects of a manifest.
rt_manifest_objects() {
    jq -r '.objects[] | select(.role != "record") | [.key, .sha256] | @tsv' "$1" | sort
}

rt_restore() {
    local out created state n key want got

    log "  backup round trip: delete the detached root volume ${RT_VOL}"
    aws ec2 delete-volume --volume-id "$RT_VOL" || { rt_fail "delete-volume ${RT_VOL}"; return 1; }
    rt_wait_volume_gone "$RT_VOL" || { rt_fail "root volume ${RT_VOL} is not gone"; return 1; }
    if out=$(rt_s3api head-bucket --bucket "$RT_BUCKET" 2>&1) || ! grep -qE '\(404\)|Not Found' <<<"$out"; then
        rt_fail "bucket ${RT_BUCKET} is not gone after the teardown: ${out:-head-bucket succeeded}"
        return 1
    fi

    log "  backup round trip: spx admin ebs load"
    rt_spx spx admin ebs load "$RT_DIR/ebs" --exclude '*' --include "*/${RT_VOL}" ||
        { rt_fail "spx admin ebs load"; return 1; }

    log "  backup round trip: spx admin s3 load"
    rt_spx rt_spx_s3 load "$RT_DIR/s3.tar.zst"
    created=$(grep -oE 'created [0-9]+ buckets|[0-9]+ buckets created' <<<"$RT_LAST_OUT" | grep -oE '[0-9]+')
    [ "$created" = "1" ] || { rt_fail "s3 load created ${created:-no} buckets, want 1 (${RT_BUCKET})"; return 1; }
    RT_S3_OWNED=1
    grep -q '^Loaded ' <<<"$RT_LAST_OUT" || { rt_fail "spx admin s3 load"; return 1; }

    log "  backup round trip: check 1, the restored volume record"
    state=$(aws ec2 describe-volumes --volume-ids "$RT_VOL" \
        --query 'Volumes[0].[State, Size, SnapshotId, length(Attachments)]' --output text 2>&1)
    [ "$state" = "$(printf 'available\t%s\t%s\t0' "$RT_SIZE" "$RT_SNAP")" ] ||
        { rt_fail "volume ${RT_VOL}: got '${state}', want available, ${RT_SIZE} GiB, ${RT_SNAP}, no attachment"; return 1; }

    log "  backup round trip: check 2, a second dump of the restored volume"
    rm -rf "$RT_DIR/ebs"
    rt_spx spx admin ebs dump "$RT_DIR/ebs-check" --exclude '*' --include "*/${RT_VOL}" ||
        { rt_fail "spx admin ebs dump of the restored volume"; return 1; }
    if ! out=$(diff <(rt_manifest_objects "$RT_DIR/ebs-manifest.json") \
        <(rt_manifest_objects "$RT_DIR/ebs-check/manifest.json")); then
        sed 's|^|    |' <<<"$out" | head -40
        rt_fail "the restored volume objects differ from the dump (key, sha256 above)"
        return 1
    fi
    rm -rf "$RT_DIR/ebs-check"

    log "  backup round trip: check 3, the restored objects"
    rt_copy_bucket "$RT_DIR/s3-restored" || { rt_fail "copy of the restored bucket"; return 1; }
    diff <(cut -f2 "$RT_DIR/s3-copy/index.tsv" | sort) <(cut -f2 "$RT_DIR/s3-restored/index.tsv" | sort) ||
        { rt_fail "the restored bucket keys differ from the copy"; return 1; }
    while IFS=$'\t' read -r n key; do
        got=$(awk -F'\t' -v k="$key" '$2 == k {print $1}' "$RT_DIR/s3-restored/index.tsv")
        want=$(sha256sum < "$RT_DIR/s3-copy/$n.body")
        [ "$want" = "$(sha256sum < "$RT_DIR/s3-restored/$got.body")" ] ||
            { rt_fail "object ${key}: the body differs"; return 1; }
        cmp -s <(jq -S . "$RT_DIR/s3-copy/$n.head") <(jq -S . "$RT_DIR/s3-restored/$got.head") ||
            { rt_fail "object ${key}: the content type or metadata differs"; return 1; }
    done < "$RT_DIR/s3-copy/index.tsv"
    log "  backup round trip: $(wc -l < "$RT_DIR/s3-copy/index.tsv") objects and volume ${RT_VOL} restored"
}

# Deletes only what this run made: the volume ID, and the restored keys before a
# DeleteBucket with no --force, which fails on any object the run did not write.
rt_cleanup() {
    local n key out
    if [ -n "$RT_VOL" ] && ! out=$(aws ec2 delete-volume --volume-id "$RT_VOL" 2>&1) &&
        ! grep -q 'InvalidVolume.NotFound' <<<"$out"; then
        rt_fail "cleanup cannot delete volume ${RT_VOL}: ${out}"
    fi
    # Only a bucket that this run's load created: otherwise no object is touched.
    if [ "$RT_S3_OWNED" -eq 1 ]; then
        while IFS=$'\t' read -r n key; do
            out=$(rt_s3api delete-object --bucket "$RT_BUCKET" --key "$key" 2>&1) ||
                rt_fail "cleanup cannot delete object ${key}: ${out}"
        done < "$RT_DIR/s3-copy/index.tsv"
        if ! out=$(rt_s3api delete-bucket --bucket "$RT_BUCKET" 2>&1); then
            if grep -q 'BucketNotEmpty' <<<"$out"; then
                log "  backup round trip: bucket ${RT_BUCKET} left in place: it holds objects this run did not restore"
            else
                rt_fail "cleanup cannot delete bucket ${RT_BUCKET}: ${out}"
            fi
        fi
    elif [ -n "$RT_BUCKET" ]; then
        log "  backup round trip: bucket ${RT_BUCKET} not cleaned up: this run's load did not create it"
    fi
    case "$RT_DIR" in
        "${HOME}"/backup-roundtrip.*) rm -rf "$RT_DIR" ;;
    esac
}

# --- Workbook driver ---

run_workbook() {
    local example="$1"
    local path="${WORKBOOK_DIR}/${example}"

    if [ ! -d "$path" ]; then
        log "SKIP ${example}: ${path} not found"
        return 1
    fi

    CURRENT_WORKBOOK="$example"
    log "=== ${example} ==="

    # Before the state cleanup below, so a cluster that cannot run the
    # workbook leaves the directory as it found it.
    if [ "$example" = "bastion-private-subnet" ] && ! require_s3_endpoint_service; then
        log "  FAIL ${example}: S3 gateway endpoint service not offered"
        return 1
    fi

    cd "$path"
    rm -rf .terraform terraform.tfstate* .terraform.lock.hcl
    if rt_active "$example" && ! rt_prepare; then
        cd "$SCRIPT_DIR" || return 1
        return 1
    fi

    # EKS workers run a kubelet, a container runtime and the demo pods, so the
    # smallest type the cluster offers is not enough; the workbook's own default
    # is t3.medium and 4 GiB is the floor that boots reliably.
    local instance_type="$INSTANCE_TYPE"
    case "$example" in
        eks-*) instance_type=$(detect_instance_type 2 4096) ;;
    esac

    # Workbooks name the worker size differently — the EKS ones that split
    # public and private subnets call it node_instance_type. Read the name from
    # the config rather than keeping a list here: tofu rejects a -var for an
    # undeclared variable outright, so a stale list fails the apply in seconds
    # and reads like a product defect.
    local size_var=instance_type
    grep -qE '^variable "node_instance_type"' main.tf 2>/dev/null && size_var=node_instance_type

    local apply_args=(
        -input=false -no-color
        "-var=spinifex_endpoint=https://${WAN_IP}:9999"
        "-var=${size_var}=${instance_type}"
    )

    # A host lists only the instance types of its own architecture, and the
    # EKS AMI type must match them, as on AWS.
    case "$example" in
        eks-*) [ "$(uname -m)" = "aarch64" ] && apply_args+=("-var=ami_type=AL2_ARM_64") ;;
    esac

    # The cluster's own region, which signs every request: a workbook's default
    # is only right on a cluster that happens to use it.
    [ -n "$CLUSTER_REGION" ] && apply_args+=("-var=region=${CLUSTER_REGION}")

    # ecs-quickstart's gateway_url is required and has no default: the container
    # instances read it from their own user-data, so it must be the address a
    # guest can reach, never 127.0.0.1.
    if [ "$example" = "ecs-quickstart" ]; then
        apply_args+=("-var=gateway_url=https://${WAN_IP}:9999")
    fi

    # s3-webapp has three required-no-default vars. The s3_access/secret keys are
    # the operator creds the provider uses to create the bucket + IAM role on
    # predastore; the instance authenticates to S3 via IMDS, not these keys.
    if [ "$example" = "s3-webapp" ]; then
        local access_key secret_key
        access_key=$(aws configure get aws_access_key_id --profile spinifex)
        secret_key=$(aws configure get aws_secret_access_key --profile spinifex)
        apply_args+=(
            "-var=predastore_endpoint=https://${WAN_IP}:8443"
            "-var=predastore_host=${WAN_IP}:8443"
            "-var=s3_access_key=${access_key}"
            "-var=s3_secret_key=${secret_key}"
        )
        [ -n "$RT_BUCKET" ] && apply_args+=("-var=bucket_name=${RT_BUCKET}")
    fi

    if ! tofu init -input=false -no-color; then
        log "  FAIL ${example}: tofu init"
        return 1
    fi

    if ! tofu apply -auto-approve "${apply_args[@]}"; then
        log "  FAIL ${example}: tofu apply"
        # Bounded like the teardown below: this one only tidies up after a
        # workbook that has already failed, so it must not hold the suite open.
        timeout "${DESTROY_TIMEOUT:-900}" tofu destroy -auto-approve "${apply_args[@]}" >/dev/null 2>&1 || true
        return 1
    fi

    local rc=0 destroy_log
    destroy_log=$(mktemp)
    if ! assert_"${example//-/_}" || ! assert_clean_plan "$example" "${apply_args[@]}"; then
        log "  FAIL ${example}: assertion"
        # Capture OVN state while VMs still exist — the EXIT trap fires after
        # destroy, by which point port groups, address sets, and ACLs are gone.
        dump_ovn_state "post-fail ${example} (pre-destroy)"
        case "$example" in
            eks-*)
                dump_eks_dns_state "post-fail ${example} (pre-destroy)"
                dump_eks_worker_state "post-fail ${example} (pre-destroy)"
                ;;
        esac
        rc=1
    fi

    local rt_captured=0
    if rt_active "$example"; then
        if [ "$rc" -ne 0 ]; then
            rt_fail "not started, because the workbook assertion failed"
        elif rt_capture; then
            rt_captured=1
        fi
    fi

    # The teardown is part of what the workbook proves: a customer who cannot
    # remove what they created is as stuck as one who could not create it. It
    # was a WARN, and a bucket that could never be emptied passed for weeks.
    #
    # Bounded because the failure mode is a wedge rather than an error — the
    # provider retries DeleteBucket against a bucket it cannot empty forever.
    if ! timeout "${DESTROY_TIMEOUT:-900}" tofu destroy -auto-approve "${apply_args[@]}" > "$destroy_log" 2>&1; then
        log "  FAIL ${example}: tofu destroy"
        sed 's|^|    |' "$destroy_log" | tail -40
        rc=1
    fi
    rm -f "$destroy_log"

    if [ "$rt_captured" -eq 1 ]; then
        if [ "$rc" -ne 0 ]; then
            rt_fail "not loaded, because the workbook teardown failed"
        elif rt_restore; then
            RT_RC=0
        fi
    fi

    # After the teardown, not before it. The verdict now depends on it, so a
    # workbook that printed PASS and then failed to delete what it built would
    # have reported both.
    if [ "$rc" -eq 0 ]; then
        log "  PASS ${example}"
    fi

    cd "$SCRIPT_DIR"
    return "$rc"
}

# --- Main ---

install_tofu || { log "tofu install failed"; exit 1; }
check_public_proxy || { log "the public-address vantage point is unusable" ; exit 1; }
SELECTED_WORKBOOKS="${WORKBOOKS:-nginx-alb bastion-private-subnet nginx-webserver s3-webapp rds-quickstart}"
case " ${SELECTED_WORKBOOKS} " in
    *" rds-quickstart "*) require_rds_image || { log "required RDS AMI is unavailable"; exit 1; } ;;
esac

INSTANCE_TYPE=$(detect_instance_type)
if [ -z "$INSTANCE_TYPE" ] || [ "$INSTANCE_TYPE" = "None" ]; then
    log "no instance type available from describe-instance-types"
    exit 1
fi
log "Using instance_type=${INSTANCE_TYPE}"

# Each workbook is emitted as a top-level `go test -v` testcase
# (=== RUN / --- PASS|FAIL / package trailer) so go-junit-report converts the
# tee'd log into junit-tofu.xml and the e2e-analyze action produces the same
# RCA bundle the Go suites do (nightly cell 17). The per-workbook log() output
# between RUN and the result line is captured as the failure diagnostics.
#
# rds-quickstart runs last because it is the most expensive: its apply carries a
# DB VM boot, initdb and the first healthy agent heartbeat before Terraform even
# launches the client, then the client's own boot and an apt-get. Budget it at
# ~15 minutes against the ~7 the other four share, and note that its assertion
# needs roughly 2 GiB of free guest memory for the two VMs.
#
# WORKBOOKS selects the list. A failure no longer aborts the rest: s3-webapp
# failing says nothing about whether RDS works, and four nights of rds-quickstart
# coverage were lost that way. STOP_ON_FAIL=1 restores the early abort for a
# cluster you already know is broken and do not want to spend an hour on.
SUITE_RC=0
for workbook in ${SELECTED_WORKBOOKS}; do
    tname="TestTofuWorkbook_${workbook//-/_}"
    wb_start=$SECONDS
    echo "=== RUN   ${tname}"
    RT_RAN=0
    run_workbook "$workbook"
    wb_rc=$?
    if [ "$RT_RAN" -eq 1 ]; then
        [ "$RT_RC" -eq 0 ] || [ "$RT_FAILED" -eq 1 ] ||
            log "  backup round trip: FAIL: not reached, because the workbook stopped first"
        rt_cleanup
        [ "$RT_RC" -eq 0 ] || wb_rc=1
    fi
    if [ "$wb_rc" -eq 0 ]; then
        printf -- '--- PASS: %s (%d.00s)\n' "$tname" "$((SECONDS - wb_start))"
    else
        printf -- '--- FAIL: %s (%d.00s)\n' "$tname" "$((SECONDS - wb_start))"
    fi
    # A subtest result follows its parent's, as go test -v prints it.
    if [ "$RT_RAN" -eq 1 ]; then
        [ "$RT_RC" -eq 0 ] && rt_verdict=PASS || rt_verdict=FAIL
        printf -- '    --- %s: %s (%d.00s)\n' "$rt_verdict" "$RT_TNAME" "$((SECONDS - RT_START))"
    fi
    if [ "$wb_rc" -ne 0 ]; then
        SUITE_RC=1
        if [ "${STOP_ON_FAIL:-0}" = "1" ]; then
            log "FAIL ${workbook} — aborting remaining workbooks (STOP_ON_FAIL=1)"
            break
        fi
        log "FAIL ${workbook} — continuing with the remaining workbooks"
    fi
done

CURRENT_WORKBOOK=""
if [ "$SUITE_RC" -eq 0 ]; then
    log "All workbooks passed"
    echo "PASS"
    printf 'ok  \ttofu-examples\t%d.000s\n' "$SECONDS"
else
    echo "FAIL"
    printf 'FAIL\ttofu-examples\t%d.000s\n' "$SECONDS"
fi
exit "$SUITE_RC"

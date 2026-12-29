#!/bin/bash
# Runs in the VM of the control plane: waits for the two nodes and looks at what the image promises.
set -uo pipefail
export KUBECONFIG=/etc/kubernetes/admin.conf
# opened once: what is written right after it was closed may get lost
exec 3>/dev/virtio-ports/ovks.result
say() { echo "== $(cut -d. -f1 /proc/uptime)s $*" | tee /dev/console >&3; }
fail() {
    say "FAILED: $*"
    { kubectl get nodes,pods -A -o wide; kubectl -n kube-system get events --sort-by=.lastTimestamp | tail -n 25
      journalctl --no-pager -o cat -n 30 -u ovks-node -u kubelet; } 2>&1 | cut -c 1-400 >&3
    poweroff
    exit 1
}
# within <seconds> <command>
within() {
    local end=$((SECONDS + $1)); shift
    until "$@" >/dev/null 2>&1; do [ $SECONDS -lt $end ] || return 1; sleep 3; done
}

within 1500 test -e "$KUBECONFIG" || fail "kubeadm init"
within 600 kubectl get --raw /readyz || fail "the API"
within 300 kubectl apply --server-side --force-conflicts -f /run/seed/cilium.yaml || fail "the manifests of Cilium"
say "the API answers"
within 1800 test ! -e /etc/ovirt-k8s-service/node.json || fail "ovks-node is not done"
nodes() { [ "$(kubectl get nodes --no-headers | grep -cw Ready)" = 2 ]; }
within 1800 nodes || fail "the nodes are not ready"
say "both nodes are ready, with $(kubectl get node worker -o jsonpath='{.status.nodeInfo.osImage}')"

# pause is in the image; there is no registry
pause=$(sed -n "s/^ *sandbox = '\(.*\)'/\1/p" /etc/containerd/config.toml)
sed "s|@PAUSE@|$pause|" /run/seed/pods.yaml | kubectl apply -f - >/dev/null || fail "the pods"
within 900 kubectl rollout status daemonset/probe --timeout=5s || fail "the pods do not run"
within 900 kubectl -n kube-system rollout status deployment/coredns --timeout=5s || fail "DNS does not run"
pulls=$(kubectl get events -A --no-headers | grep -i pulling | head -n 3)
[ -z "$pulls" ] || fail "an image is missing: $pulls"

here=$(hostname)
id=$(crictl pods --name probe --state ready -q)
pid=$(crictl inspectp "$id" | jq .info.pid)
address() { kubectl get pods -l app=probe -o json | jq -r --arg n "$here" '.items[] | select(.spec.nodeName != $n).status.podIP'; }
mine=$(kubectl get pods -l app=probe -o json | jq -r --arg n "$here" '.items[] | select(.spec.nodeName == $n).status.podIP')
other=$(address)
nic=$(cat "/sys/class/net/$(ip -j route show default | jq -r '.[0].dev')/mtu")
mtu=$(nsenter -t "$pid" -n ip -j route get "$other" | jq '.[0].metrics[0].mtu // empty')
[ -n "$mtu" ] || mtu=$(nsenter -t "$pid" -n cat /sys/class/net/eth0/mtu)
in_pod() { nsenter -t "$pid" -n "$@"; }
in_pod ping -c 3 -W 5 "$other" >/dev/null || fail "$mine does not reach $other"
[ "$mtu" -le $((nic - 50)) ] || fail "the MTU of the pods is $mtu, the one of the node $nic"
in_pod ping -c 3 -W 5 -M "do" -s $((mtu - 28)) "$other" >/dev/null || fail "no packets of $mtu bytes between the pods"
say "the pods exchange packets of $mtu bytes, the nodes have $nic"
dns=$(kubectl -n kube-system get service kube-dns -o jsonpath='{.spec.clusterIP}')
in_pod python3 - "$dns" <<'EOF' || fail "no DNS in the pods"
import socket, sys
name = b"".join(bytes([len(p)]) + p for p in b"kubernetes.default.svc.cluster.local".split(b".")) + b"\0"
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(5)
for _ in range(10):
    try:
        s.sendto(b"\x12\x34\x01\0\0\x01\0\0\0\0\0\0" + name + b"\0\x01\0\x01", (sys.argv[1], 53))
        answer = s.recv(512)
        sys.exit(0 if answer[3] & 15 == 0 and answer[7] > 0 else 1)
    except TimeoutError:
        pass
sys.exit(1)
EOF
say "DNS answers in the pods"

grep -q swap /proc/swaps && [ "$(wc -l < /proc/swaps)" -gt 1 ] && fail "there is swap"
for unit in kubelet containerd qemu-guest-agent; do systemctl is-enabled -q $unit || fail "$unit is not enabled"; done
systemctl is-enabled -q ovks-node && fail "ovks-node is still enabled"

# test.sh turns it off when it reads this, and on again
boot() { kubectl get node worker -o jsonpath='{.status.nodeInfo.bootID}'; }
before=$(boot)
say "the worker restarts"
restarted() { local now; now=$(boot) && [ -n "$now" ] && [ "$now" != "$before" ]; }
within 900 restarted || fail "the worker does not come back"
reached() { nodes && in_pod ping -c 1 -W 5 "$(address)"; }
within 900 reached || fail "the pods of the worker do not come back"
say "the worker is back"
say "complete"
poweroff

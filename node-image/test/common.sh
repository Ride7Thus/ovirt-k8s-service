# shellcheck shell=bash
# What the checks in the VMs have in common.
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
# what the service gives every cluster
manifests() {
    local name
    for name in system cilium; do kubectl apply --server-side --force-conflicts -f "/run/seed/$name.yaml" || return 1; done
}
# no_pulls: every image was there
no_pulls() {
    local pulls
    pulls=$(kubectl get events -A --no-headers | grep -iE 'pulling|ErrImageNeverPull' | head -n 3)
    [ -z "$pulls" ] || fail "an image is missing: $pulls"
}
# within <seconds> <command>
within() {
    local end=$((SECONDS + $1)); shift
    until "$@" >/dev/null 2>&1; do [ $SECONDS -lt $end ] || return 1; sleep 3; done
}

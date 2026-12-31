# shellcheck shell=bash
# What the checks before and after the upgrade have in common.
data=/var/lib/etcd
server() { kubectl version -o json | jq -r .serverVersion.gitVersion; }
uid() { kubectl get "$1" -o jsonpath='{.metadata.uid}'; }
pods_of_worker() { kubectl get pods -l app=kept -o json | jq -c '[.items[] | select(.spec.nodeName == "worker").metadata.uid] | sort'; }
state() { kubectl get configmap state -o jsonpath="{.data.$1}"; }
# same: the worker and its pods have outlived the control plane
same() {
    [ "$(uid node/worker)" = "$(state worker)" ] || fail "the worker is another object"
    [ "$(pods_of_worker)" = "$(state pods)" ] || fail "other pods: $(pods_of_worker), not $(state pods)"
}
# ready <node>...
ready() { [ "$(kubectl get node "$@" --no-headers | grep -cw Ready)" = $# ]; }
# there is no load balancer; whatever sets up the network may take the address away again
take_address() {
    local nic
    nic=$(ip -j link | jq -r '[.[] | select(.address == "52:54:00:00:00:01" or .address == "52:54:00:00:00:03")][0].ifname')
    while :; do ip address replace 10.0.0.9/32 dev "$nic"; sleep 2; done &
}

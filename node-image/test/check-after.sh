#!/bin/bash
# Runs in the control plane VM that goes on with the data, and once more when that has restarted.
. /run/seed/common.sh
. /run/seed/data.sh
restarted=/var/lib/test-restarted

take_address
same() {
    [ "$(uid node/worker)" = "$(state worker)" ] || fail "the worker is another object"
    [ "$(pods_of_worker)" = "$(state pods)" ] || fail "other pods: $(pods_of_worker), not $(state pods)"
}
if [ -e "$restarted" ]; then
    within 900 kubectl get --raw /readyz || fail "the API does not come back"
    findmnt "$data" >/dev/null || fail "the data is not on its disk"
    within 900 ready second worker || fail "the nodes are not ready"
    same
    say "the same after a restart"
    say "complete"
    poweroff
    exit
fi

within 1500 test -e "$KUBECONFIG" || fail "kubeadm init"
within 600 kubectl get --raw /readyz || fail "the API"
[ -n "$(state worker)" ] || fail "the data is not there"
say "the API answers with the data, $(server)"
within 900 test ! -e /etc/ovirt-k8s-service/node.json || fail "ovks-node is not done"
# the service does these two
manifests >/dev/null || fail "the manifests"
kubectl delete node first >/dev/null || fail "the node before"
within 1800 ready second worker || fail "the nodes are not ready"
same
say "the nodes are ready: $(kubectl get nodes -o json | jq -r '[.items[] | .metadata.name + " " + .status.nodeInfo.kubeletVersion] | join(", ")')"
within 900 kubectl -n kube-system rollout status daemonset/cilium --timeout=5s || fail "Cilium does not run"
# each node has them in its own version; nothing else has replaced them yet
kubectl -n kube-system rollout restart daemonset/kube-proxy deployment/coredns >/dev/null
within 900 kubectl -n kube-system rollout status daemonset/kube-proxy --timeout=5s || fail "kube-proxy does not run on every node"
within 900 kubectl -n kube-system rollout status deployment/coredns --timeout=5s || fail "DNS does not run"
no_pulls
say "kube-proxy and DNS run on both versions"
kubectl scale deployment kept --replicas=4 >/dev/null
within 900 kubectl rollout status deployment/kept --timeout=5s || fail "a new pod does not run"
kubectl scale deployment kept --replicas=2 >/dev/null
say "new pods run"

# what ovks-node does when kubeadm has failed: the data has to outlive it
kubeadm reset --force --cri-socket unix:///run/containerd/containerd.sock --skip-phases=remove-etcd-member >/run/reset.log 2>&1 ||
    fail "kubeadm reset: $(tail -n 5 /run/reset.log)"
[ -e "$data/member" ] || fail "kubeadm reset deletes the data"
jq -r '.files[] | @base64' /run/seed/bootstrap.json | while read -r file; do
    file=$(base64 -d <<<"$file")
    path=$(jq -r .path <<<"$file")
    install -D -m 0600 /dev/null "$path"
    jq -j .content <<<"$file" > "$path"
done
jq -r .kubeadm_config /run/seed/bootstrap.json > /run/again.yaml
kubeadm init --config /run/again.yaml --skip-token-print >/run/init.log 2>&1 || fail "kubeadm init, once more: $(tail -n 20 /run/init.log)"
within 600 kubectl get --raw /readyz || fail "the API after the second kubeadm init"
within 900 ready second worker || fail "the nodes are not ready after the second kubeadm init"
same
say "the same after kubeadm reset and init"
touch "$restarted"
sync
say "the control plane restarts"
systemctl reboot

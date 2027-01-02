#!/bin/bash
# Runs in the control plane VM that starts from a backup, and once more when that has restarted.
. /run/seed/common.sh
. /run/seed/data.sh
restarted=/var/lib/test-restarted
has() { kubectl get configmap "$1" >/dev/null 2>&1; }

take_address
if [ -e "$restarted" ]; then
    within 900 kubectl get --raw /readyz || fail "the API does not come back"
    within 900 ready second worker || fail "the nodes are not ready"
    has after-restore || fail "what was written after the restore is lost"
    same
    say "the same after a restart"
    say "complete"
    poweroff
    exit
fi

within 1800 test -e "$KUBECONFIG" || fail "kubeadm init"
within 600 kubectl get --raw /readyz || fail "the API"
[ -n "$(state worker)" ] || fail "the data is not there"
{ has deleted-later && ! has made-later; } || fail "this is not the data of the backup"
within 900 test ! -e /etc/ovirt-k8s-service/node.json || fail "ovks-node is not done"
{ [ -e "$data/ovks-restored" ] && [ ! -e "$data/ovks-snapshot.db" ] && [ ! -e "$data/ovks-restoring" ]; } || fail "the disk has $(ls "$data")"
# others could not join one that is at localhost
pki=/etc/kubernetes/pki/etcd
members() { kubectl -n kube-system exec etcd-second -- etcdctl --cacert $pki/ca.crt --cert $pki/server.crt --key $pki/server.key member list; }
within 300 members || fail "the members of etcd"
members >/run/members
grep -q ', second, https://10.0.0.3:2380, ' /run/members || fail "the members of etcd: $(cat /run/members)"
say "the API answers with the data of the backup, $(server)"
# the service does these two
manifests >/dev/null || fail "the manifests"
kubectl delete node first >/dev/null || fail "the node before"
within 1800 ready second worker || fail "the nodes are not ready"
same
say "the nodes are ready"

# the kubelet of the worker and the controllers have seen later revisions than the backup has
kubectl scale deployment kept --replicas=4 >/dev/null
within 900 kubectl rollout status deployment/kept --timeout=5s || fail "a new pod does not run"
[ "$(pods_of_worker | jq length)" -gt "$(state pods | jq length)" ] || fail "no new pod on the worker"
kubectl scale deployment kept --replicas=2 >/dev/null
within 300 kubectl wait --for=jsonpath='{.status.replicas}'=2 deployment/kept --timeout=5s || fail "the new pods stay"
kubectl -n kube-system rollout restart daemonset/kube-proxy deployment/coredns >/dev/null
within 900 kubectl -n kube-system rollout status daemonset/kube-proxy --timeout=5s || fail "kube-proxy does not run on every node"
within 900 kubectl -n kube-system rollout status deployment/coredns --timeout=5s || fail "DNS does not run"
no_pulls
say "new pods run, on the worker too"
kubectl create configmap after-restore >/dev/null || fail "the configmap"
# the pods that stay may be others now
kubectl create configmap state --from-literal=worker="$(uid node/worker)" --from-literal=pods="$(pods_of_worker)" --dry-run=client -o yaml |
    kubectl replace -f - >/dev/null || fail "the state"
touch "$restarted"
sync
say "the control plane restarts"
systemctl reboot

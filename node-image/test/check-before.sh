#!/bin/bash
# Runs in the control plane VM that dies: a cluster with something in it.
. /run/seed/common.sh
. /run/seed/data.sh

take_address
within 1500 test -e "$KUBECONFIG" || fail "kubeadm init"
within 600 kubectl get --raw /readyz || fail "the API"
within 300 manifests || fail "the manifests"
findmnt "$data" >/dev/null || fail "the data is not on its disk"
say "the API answers, $(server)"
within 1800 ready first worker || fail "the nodes are not ready"
say "both nodes are ready"

pause=$(sed -n "s/^ *sandbox = '\(.*\)'/\1/p" /etc/containerd/config.toml)
kubectl create deployment kept --image="$pause" --replicas=2 >/dev/null || fail "the deployment"
within 900 kubectl rollout status deployment/kept --timeout=5s || fail "the pods do not run"
within 900 kubectl -n kube-system rollout status deployment/coredns --timeout=5s || fail "DNS does not run"
# sorted by where they are: the ones of the worker have to outlive the control plane
kubectl create configmap state --from-literal=worker="$(uid node/worker)" --from-literal=pods="$(pods_of_worker)" >/dev/null || fail "the state"
if [ -e /run/seed/snapshot ]; then
    # as the service does it, over the API and the kubelet
    install -m 0755 /run/seed/snapshot /usr/local/bin/snapshot
    kubectl create configmap deleted-later >/dev/null || fail "the configmap"
    /usr/local/bin/snapshot https://10.0.0.1:6443 >/run/snapshot.db 2>/run/snapshot.log || fail "the snapshot: $(cat /run/snapshot.log)"
    # udev may have several names for it
    transfer=(/dev/disk/by-id/*transfer)
    tar -cf "${transfer[0]}" -C /run snapshot.db || fail "the snapshot does not get out"
    say "the cluster is backed up, $(cat /run/snapshot.log)"
    { kubectl delete configmap deleted-later && kubectl create configmap made-later; } >/dev/null || fail "the changes"
    sync
fi
say "the control plane dies"
sleep 2
echo b > /proc/sysrq-trigger

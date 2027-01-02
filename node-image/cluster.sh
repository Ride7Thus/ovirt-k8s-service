# shellcheck shell=bash
# What the tests of the image have in common: VMs with a made-up service (test/server.py), whose
# network has the MTU of an OVN one and leads nowhere. Needs $here, $work and qemu.sh.

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=localhost -addext subjectAltName=DNS:localhost \
    -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null

# the timeouts are for an emulated processor
timeouts='timeouts: {controlPlaneComponentHealthCheck: 15m, kubeletHealthCheck: 15m, kubernetesAPICall: 5m, discovery: 15m, tlsBootstrap: 15m}'
socket='criSocket: unix:///run/containerd/containerd.sock'

# init <name> <address> <version of Kubernetes> [a phase to skip]: what kubeadm gets for the first control plane node
init() {
    cat > "$work/$1.yaml" <<EOT
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint: {advertiseAddress: $2}
nodeRegistration: {name: $1, $socket, ignorePreflightErrors: [DirAvailable--var-lib-etcd]}
bootstrapTokens: [{token: abcdef.0123456789abcdef, ttl: 24h}]
skipPhases: [${4:-}]
$timeouts
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v$3
controlPlaneEndpoint: api.ovks.internal:6443
apiServer: {certSANs: [10.0.0.9]}
networking: {podSubnet: 10.244.0.0/16, serviceSubnet: 10.96.0.0/12}
EOT
}

# join <name>: the same for a worker
join() {
    cat > "$work/$1.yaml" <<EOT
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
nodeRegistration: {name: $1, $socket}
discovery:
  bootstrapToken: {token: abcdef.0123456789abcdef, apiServerEndpoint: "api.ovks.internal:6443", unsafeSkipCAVerification: true}
$timeouts
EOT
}

# authorities: the ones the service keeps, the same for every VM. $files is what the nodes get of them, JSON
authorities() {
    local name
    mkdir -p "$work/pki/etcd"
    for name in ca etcd/ca front-proxy-ca; do
        openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=${name%/*}" -addext keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign \
            -keyout "$work/pki/$name.key" -out "$work/pki/$name.crt" 2>/dev/null
    done
    openssl genrsa -out "$work/pki/sa.key" 2048 2>/dev/null
    openssl rsa -in "$work/pki/sa.key" -pubout -out "$work/pki/sa.pub" 2>/dev/null
    files='[]'
    for name in ca.crt ca.key etcd/ca.crt etcd/ca.key front-proxy-ca.crt front-proxy-ca.key sa.key sa.pub; do
        files=$(jq --arg path "/etc/kubernetes/pki/$name" --rawfile content "$work/pki/$name" '. + [{path: $path, mode: "0600", content: $content}]' <<<"$files")
    done
}

# seed <name> <action> <address> <MAC> <image> <address of the API> <script of test/, or ""> [more of the answer, JSON]
seed() {
    local dir=$work/$1 more=${8:-'{}'}
    mkdir "$dir"
    cp $here/test/* internal/addons/{cilium,system}.yaml "$work"/tls.* "$dir"
    [ ! -d "$work/extra" ] || cp "$work"/extra/* "$dir"
    [ -z "${AGENT:-}" ] || cp "$AGENT" "$dir/ovks-node"
    jq -n --arg action "$2" --arg name "$1" --rawfile config "$work/$1.yaml" --arg api "$6" --argjson more "$more" '{action: $action, node_name: $name,
        provider_id: "ovirt://test", files: [], kubeadm_config: $config, hosts: [{ip: $api, names: ["api.ovks.internal"]}],
        hosts_after: []} + $more' > "$dir/bootstrap.json"
    printf 'instance-id: %s\nlocal-hostname: %s\n' "$1" "$1" > "$dir/meta-data"
    cat > "$dir/network-config" <<EOT
version: 2
ethernets: {eth0: {match: {macaddress: "$4"}, addresses: [$3/24], gateway4: 10.0.0.254,
    nameservers: {addresses: [10.0.0.254]}, mtu: 1442}}
EOT
    # as the service writes it for the VMs; the check starts at every boot
    jq -n --rawfile ca "$work/tls.crt" --arg name "$1" --arg check "$7" '{
        bootcmd: (["mkdir -p /run/seed", "mount -o ro /dev/disk/by-label/cidata /run/seed",
            "[ ! -e /run/seed/ovks-node ] || install -m 0755 /run/seed/ovks-node /usr/bin/ovks-node",
            "systemd-run --no-block --unit test-server python3 /run/seed/server.py /run/seed/bootstrap.json"] +
            if $check == "" then [] else ["systemd-run --no-block --unit test-check bash /run/seed/\($check)"] end),
        write_files: [
            {path: "/etc/ovirt-k8s-service/node.json", permissions: "0600", content: ({server: "https://localhost:8443",
                vm_id: "11111111-1111-1111-1111-111111111111", vm_name: $name, instance_token: "made-up"} | tostring)},
            {path: "/etc/pki/ovirt-k8s-service/ca.pem", permissions: "0644", content: $ca}],
        runcmd: [["systemctl", "enable", "--now", "ovks-node.service"]]}' > "$dir/body"
    { echo '#cloud-config'; cat "$dir/body"; } > "$dir/user-data"
    xorriso -as mkisofs -quiet -V cidata -J -R -o "$dir.iso" "$dir" 2>/dev/null
    # as large as the disk of a real node
    qemu-img create -q -f qcow2 -F qcow2 -b "$5" "$work/$1.qcow2" 30G
}

# checked <image>: is it the one that was built?
checked() { echo "$(jq -r .sha256 "${1%.qcow2}.json")  $1" | sha256sum -c - >/dev/null; }

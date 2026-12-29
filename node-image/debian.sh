# shellcheck shell=bash
# The steps of provision.sh that differ, for Debian and Ubuntu.
export DEBIAN_FRONTEND=noninteractive
apt() { apt-get -qq -y -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confold -o DPkg::Lock::Timeout=300 "$@" >/dev/null; }

update_system() {
    systemctl disable --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service 2>/dev/null || :
    again apt update
    # multipathd takes the disks of the volumes; snapd and lxd are in the images of Ubuntu
    local unwanted
    mapfile -t unwanted < <(dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' unattended-upgrades multipath-tools snapd \
        lxd-agent-loader lxd-installer 2>/dev/null | sed -n 's/^ii  *//p')
    [ ${#unwanted[@]} = 0 ] || apt purge "${unwanted[@]}"
    again apt --no-install-recommends dist-upgrade
    # shellcheck disable=SC2012 # names of kernels
    kernel=$(ls /lib/modules | sort -V | tail -n 1)
    if [ "$kernel" != "$(uname -r)" ]; then
        echo "linux-base linux-base/removing-running-kernel boolean false" | debconf-set-selections
        apt purge "linux-image-$(uname -r)"
    fi
}

install_packages() {
    sed -i "s/@MINOR@/$minor/; s/@CODENAME@/$codename/; s/@DISTRIBUTION@/$distribution/" /etc/apt/sources.list.d/ovirt-k8s-service.sources
    again curl -fsSL -o /etc/apt/keyrings/kubernetes.asc "https://pkgs.k8s.io/core:/stable:/v$minor/deb/Release.key"
    again curl -fsSL -o /etc/apt/keyrings/docker.asc "https://download.docker.com/linux/$distribution/gpg"
    again apt update
    local names=("kubelet=$kubernetes-*" "kubeadm=$kubernetes-*" "kubectl=$kubernetes-*" cri-tools kubernetes-cni "containerd.io=$containerd-*")
    again apt --no-install-recommends install "${names[@]}" \
        apparmor conntrack ethtool jq iptables iproute2 socat qemu-guest-agent cloud-init cloud-guest-utils
    dpkg -i "$seed"/ovks-node.deb >/dev/null
    apt-mark -qq hold "${names[@]%%=*}" >/dev/null
    sed -i 's/^Enabled: yes/Enabled: no/' /etc/apt/sources.list.d/ovirt-k8s-service.sources
}

# shellcheck disable=SC2016 # the fields of dpkg-query
list_packages() { dpkg-query -W -f '${Package}_${Version}_${Architecture}\n'; }

clean_system() {
    apt --purge autoremove
    apt clean
    rm -rf /var/lib/snapd /var/cache/snapd /var/lib/apt/lists/* /var/log/apt /var/log/dpkg.log /var/log/unattended-upgrades
}

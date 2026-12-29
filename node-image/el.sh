# shellcheck shell=bash
# The steps of provision.sh that differ, for Rocky Linux.

update_system() {
    setenforce 0
    sed -i 's/^SELINUX=.*/SELINUX=permissive/' /etc/selinux/config # as kubeadm asks for
    systemctl disable --now kdump.service dnf-makecache.timer 2>/dev/null || :
    # both consoles, and no memory put aside for the dumps of kdump
    sed -i 's/ *crashkernel=[^ "]*//; s/console=ttyS0/console=tty0 console=ttyS0/' /etc/default/grub
    grubby --update-kernel=ALL --remove-args=crashkernel --args="console=tty0 console=ttyS0,115200n8"
    # a rescue image would be made for the kernel, for nobody
    dnf -q -y remove dracut-config-rescue
    again dnf -q -y --setopt=install_weak_deps=0 update
    kernel=$(rpm -q --last kernel-core | head -n 1 | sed 's/^kernel-core-//; s/ .*//')
    if [ "$kernel" != "$(uname -r)" ]; then
        rpm -qa "kernel*" | grep -F -- "-$(uname -r)" | xargs rpm -e
    fi
    # entries of the boot menu have the machine-id in their names: the ones of the base stay behind
    rm -f /boot/*-rescue-*
    for entry in /boot/loader/entries/*.conf; do
        [ -e "/boot$(sed -n 's/^linux //p' "$entry" | sed 's|^/boot||')" ] || rm -f "$entry"
    done
}

install_packages() {
    sed -i "s/@MINOR@/$minor/" /etc/yum.repos.d/ovirt-k8s-service.repo
    again dnf -q -y --setopt=install_weak_deps=0 --enablerepo=ovks-kubernetes,ovks-containerd install \
        "kubelet-$kubernetes" "kubeadm-$kubernetes" "kubectl-$kubernetes" cri-tools kubernetes-cni "containerd.io-$containerd" \
        conntrack-tools ethtool jq iptables-nft iproute-tc socat qemu-guest-agent cloud-init cloud-utils-growpart
    dnf -q -y install "$seed"/ovks-node.rpm
}

list_packages() { rpm -qa --qf '%{NAME}-%{VERSION}-%{RELEASE}.%{ARCH}\n'; }

clean_system() {
    dnf -q clean all
    rm -rf /var/cache/dnf /var/log/dnf*
    # of the network of the build; NetworkManager writes it on the first boot
    rm -f /etc/resolv.conf /var/lib/NetworkManager/*.lease
    restorecon -R /etc /usr/bin /opt /var/lib/containerd /var/log 2>/dev/null || :
}

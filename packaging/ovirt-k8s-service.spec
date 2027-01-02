# ovirt-k8s-service: Kubernetes clusters in oVirt.
#
#   ovirt-k8s-service         the service on the host of the engine
#   ovirt-k8s-service-common  what every way to run it shares: the user, the configuration,
#                             ovirt-k8s-service-setup, the Apache proxy /ovirt-k8s-service-api/
#   ovirt-k8s-service-node    ovks-node, for the image of the cluster VMs
#
# ovirt-k8s-service-container.spec makes -podman and -docker, which run the image of the service
# instead. The three conflict with each other; `dnf swap` goes from one to another.
#
# The static binaries come from `make build`; packaging/rpmbuild.sh puts them in Source0.

%{!?ks_version: %global ks_version 0.0.0}
%{!?ks_release: %global ks_release 1}
# the image ovirt-k8s-service-setup runs with -podman and -docker
%{!?ks_image: %global ks_image localhost/ovirt-k8s-service:%{ks_version}}
%global api_port 8096
# the binaries are built and stripped before
%global debug_package %{nil}
%global __os_install_post %{nil}

Name:           ovirt-k8s-service
Version:        %{ks_version}
Release:        %{ks_release}%{?dist}
Summary:        Kubernetes clusters in oVirt
# cluster-autoscaler is under ASL 2.0
License:        GPLv2+ and ASL 2.0
URL:            https://github.com/Ride7Thus/ovirt-k8s-service
Source0:        %{name}-%{version}.tar.gz
ExclusiveArch:  x86_64 aarch64

BuildRequires:  systemd-rpm-macros
Requires:       %{name}-common = %{version}-%{release}
Provides:       %{name}-runtime = %{version}-%{release}
Provides:       bundled(cluster-autoscaler) = 1.37.0
Conflicts:      %{name}-podman
Conflicts:      %{name}-docker

%global text \
ovirt-k8s-service creates Kubernetes clusters in oVirt and operates them: the\
VMs come from ovirt-autoscaling groups, the load balancer from\
ovirt-provider-ovn.

%description
%{text}

%package common
Summary:        Configuration and setup of ovirt-k8s-service
BuildArch:      noarch
Requires:       %{name}-runtime = %{version}-%{release}
Requires:       httpd
Requires:       mod_ssl
Requires(pre):  shadow-utils
Requires(post): policycoreutils-python-utils
Requires(postun): policycoreutils-python-utils

%description common
%{text}

This package has what every way to run the service needs: its user, its
configuration, ovirt-k8s-service-setup and the configuration of the Apache of
the engine.

%package node
Summary:        Node agent of ovirt-k8s-service, for the image of the cluster VMs
%{?systemd_requires}

%description node
ovks-node gets the configuration of its node from ovirt-k8s-service and joins
the VM to its Kubernetes cluster. It belongs in the image of the cluster VMs,
not on the engine host or the hypervisors.

%prep
%setup -q

%build

%install
install -D -m 0755 dist/ovks-server %{buildroot}%{_bindir}/ovks-server
install -D -m 0755 dist/cluster-autoscaler %{buildroot}%{_libexecdir}/%{name}/cluster-autoscaler
cp internal/autoscaler/protos/LICENSE LICENSE.cluster-autoscaler
install -D -m 0644 packaging/systemd/%{name}.service %{buildroot}%{_unitdir}/%{name}.service

sed -i 's|@IMAGE@|%{ks_image}|' packaging/%{name}-setup
install -D -m 0755 packaging/%{name}-setup %{buildroot}%{_bindir}/%{name}-setup
install -D -m 0755 packaging/libexec/prepare %{buildroot}%{_libexecdir}/%{name}/prepare
install -D -m 0644 packaging/systemd/%{name}-prepare.service %{buildroot}%{_unitdir}/%{name}-prepare.service
install -d -m 0750 %{buildroot}%{_sysconfdir}/%{name}/conf.d
install -d -m 0750 %{buildroot}%{_sysconfdir}/pki/%{name}/keys
install -d -m 0700 %{buildroot}%{_sharedstatedir}/%{name}
install -m 0640 packaging/%{name}.conf %{buildroot}%{_sysconfdir}/%{name}/%{name}.conf
install -m 0644 packaging/container.env %{buildroot}%{_sysconfdir}/%{name}/container.env
install -D -m 0644 packaging/httpd/z-ovirt-k8s-service-api.conf \
    %{buildroot}%{_sysconfdir}/httpd/conf.d/z-ovirt-k8s-service-api.conf

install -D -m 0755 dist/ovks-node %{buildroot}%{_bindir}/ovks-node
install -D -m 0644 packaging/systemd/ovks-node.service %{buildroot}%{_unitdir}/ovks-node.service
install -D -m 0644 packaging/systemd/ovks-link.service %{buildroot}%{_unitdir}/ovks-link.service

%pre common
getent group %{name} >/dev/null || groupadd -r %{name}
getent passwd %{name} >/dev/null || \
    useradd -r -g %{name} -d / -s /sbin/nologin -c "oVirt Kubernetes Service" %{name}
:

%post common
# the engine's Apache may connect to the API port
semanage port -a -t http_port_t -p tcp %{api_port} 2>/dev/null || \
    semanage port -m -t http_port_t -p tcp %{api_port} 2>/dev/null || :
systemctl daemon-reload >/dev/null 2>&1 || :
systemctl try-reload-or-restart httpd.service >/dev/null 2>&1 || :
if [ $1 -eq 1 ]; then
    echo "ovirt-k8s-service: run ovirt-k8s-service-setup, then systemctl start ovirt-k8s-service"
fi

%postun common
systemctl daemon-reload >/dev/null 2>&1 || :
if [ $1 -eq 0 ]; then
    rm -rf /run/%{name}
    semanage port -d -t http_port_t -p tcp %{api_port} 2>/dev/null || :
    systemctl try-reload-or-restart httpd.service >/dev/null 2>&1 || :
fi

# `dnf swap` installs the new package before it removes the old one, and both have a unit of the
# same name: the old one notes that the service ran, %%posttrans of the new one starts it.
%post
if [ $1 -eq 1 ]; then
    mkdir -p /run/%{name} && touch /run/%{name}/.enable
fi

%preun
if [ $1 -eq 0 ]; then
    if systemctl is-active -q %{name}.service; then
        mkdir -p /run/%{name} && touch /run/%{name}/.start-after-swap
    fi
    systemctl stop %{name}.service >/dev/null 2>&1 || :
fi

%postun
systemctl daemon-reload >/dev/null 2>&1 || :
if [ $1 -eq 0 ] && [ ! -e %{_unitdir}/%{name}.service ]; then
    rm -f %{_sysconfdir}/systemd/system/multi-user.target.wants/%{name}.service
fi

%posttrans
systemctl daemon-reload >/dev/null 2>&1 || :
if [ -e /run/%{name}/.enable ]; then
    rm -f /run/%{name}/.enable
    systemctl enable %{name}.service >/dev/null 2>&1 || :
fi
if [ -e /run/%{name}/.start-after-swap ]; then
    rm -f /run/%{name}/.start-after-swap
    systemctl start %{name}.service >/dev/null 2>&1 || :
else
    systemctl try-restart %{name}.service >/dev/null 2>&1 || :
fi

%post node
%systemd_post ovks-node.service ovks-link.service

%preun node
%systemd_preun ovks-node.service ovks-link.service

# not restarted by an update: it may be at work
%postun node
%systemd_postun ovks-node.service
%systemd_postun_with_restart ovks-link.service

%files
%license LICENSE LICENSE.cluster-autoscaler
%{_bindir}/ovks-server
%{_libexecdir}/%{name}/cluster-autoscaler
%{_unitdir}/%{name}.service

%files common
%license LICENSE
%doc README.md AUTHORS
%{_bindir}/%{name}-setup
%dir %{_libexecdir}/%{name}
%{_libexecdir}/%{name}/prepare
%{_unitdir}/%{name}-prepare.service
%dir %attr(0750,root,%{name}) %{_sysconfdir}/%{name}
%dir %attr(0750,root,%{name}) %{_sysconfdir}/%{name}/conf.d
%dir %attr(0755,root,root) %{_sysconfdir}/pki/%{name}
%dir %attr(0750,root,%{name}) %{_sysconfdir}/pki/%{name}/keys
%dir %attr(0700,%{name},%{name}) %{_sharedstatedir}/%{name}
%config(noreplace) %attr(0640,root,%{name}) %{_sysconfdir}/%{name}/%{name}.conf
%config(noreplace) %{_sysconfdir}/%{name}/container.env
%config(noreplace) %{_sysconfdir}/httpd/conf.d/z-ovirt-k8s-service-api.conf

%files node
%license LICENSE
%{_bindir}/ovks-node
%{_unitdir}/ovks-node.service
%{_unitdir}/ovks-link.service
%dir %attr(0755,root,root) %{_sysconfdir}/pki/%{name}

%changelog
* Sun Dec 27 2026 Ride7Thus - 0.1.0-0.1.dev0
- First packages of the service and of the node agent

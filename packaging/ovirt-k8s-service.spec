# ovirt-k8s-service: Kubernetes clusters in oVirt.
#
#   ovirt-k8s-service       the service on the engine host, with its configuration, unit and the
#                           Apache proxy /ovirt-k8s-service-api/
#   ovirt-k8s-service-node  ovks-node, for the image of the cluster VMs
#
# The static binaries come from `make build`; packaging/rpmbuild.sh puts them in Source0.

%{!?ks_version: %global ks_version 0.0.0}
%{!?ks_release: %global ks_release 1}
%global api_port 8096
# the binaries are built and stripped before
%global debug_package %{nil}
%global __os_install_post %{nil}

Name:           ovirt-k8s-service
Version:        %{ks_version}
Release:        %{ks_release}%{?dist}
Summary:        Kubernetes clusters in oVirt
License:        GPLv2+
URL:            https://github.com/Ride7Thus/ovirt-k8s-service
Source0:        %{name}-%{version}.tar.gz
ExclusiveArch:  x86_64 aarch64

BuildRequires:  systemd-rpm-macros
Requires:       httpd
Requires:       mod_ssl
Requires(pre):  shadow-utils
Requires(post): policycoreutils-python-utils
Requires(postun): policycoreutils-python-utils
%{?systemd_requires}

%description
ovirt-k8s-service creates Kubernetes clusters in oVirt and operates them: the
VMs come from ovirt-autoscaling groups, the load balancer from
ovirt-provider-ovn.

%package node
Summary:        Node agent of ovirt-k8s-service, for the image of the cluster VMs

%description node
ovks-node gets the configuration of its node from ovirt-k8s-service and joins
the VM to its Kubernetes cluster. It belongs in the image of the cluster VMs,
not on the engine host or the hypervisors.

%prep
%setup -q

%build

%install
install -D -m 0755 dist/ovks-server %{buildroot}%{_bindir}/ovks-server
install -D -m 0755 dist/ovks-node %{buildroot}%{_bindir}/ovks-node
install -D -m 0644 packaging/systemd/%{name}.service %{buildroot}%{_unitdir}/%{name}.service
install -d -m 0750 %{buildroot}%{_sysconfdir}/%{name}/conf.d
install -m 0640 packaging/%{name}.conf %{buildroot}%{_sysconfdir}/%{name}/%{name}.conf
install -D -m 0644 packaging/httpd/z-ovirt-k8s-service-api.conf \
    %{buildroot}%{_sysconfdir}/httpd/conf.d/z-ovirt-k8s-service-api.conf

%pre
getent group %{name} >/dev/null || groupadd -r %{name}
getent passwd %{name} >/dev/null || \
    useradd -r -g %{name} -d / -s /sbin/nologin -c "oVirt Kubernetes Service" %{name}
:

%post
# the engine's Apache may connect to the API port
semanage port -a -t http_port_t -p tcp %{api_port} 2>/dev/null || \
    semanage port -m -t http_port_t -p tcp %{api_port} 2>/dev/null || :
%systemd_post %{name}.service
systemctl try-reload-or-restart httpd.service >/dev/null 2>&1 || :

%preun
%systemd_preun %{name}.service

%postun
%systemd_postun_with_restart %{name}.service
if [ $1 -eq 0 ]; then
    semanage port -d -t http_port_t -p tcp %{api_port} 2>/dev/null || :
    systemctl try-reload-or-restart httpd.service >/dev/null 2>&1 || :
fi

%files
%license LICENSE
%doc README.md AUTHORS
%{_bindir}/ovks-server
%{_unitdir}/%{name}.service
%dir %attr(0750,root,%{name}) %{_sysconfdir}/%{name}
%dir %attr(0750,root,%{name}) %{_sysconfdir}/%{name}/conf.d
%config(noreplace) %attr(0640,root,%{name}) %{_sysconfdir}/%{name}/%{name}.conf
%config(noreplace) %{_sysconfdir}/httpd/conf.d/z-ovirt-k8s-service-api.conf

%files node
%license LICENSE
%{_bindir}/ovks-node

%changelog
* Sun Dec 27 2026 Ride7Thus <dred924@gmail.com> - 0.1.0-0.1.dev0
- Skeleton of the service and of the node agent

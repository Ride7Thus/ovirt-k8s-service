# ovirt-k8s-service run from its image on the host of the engine, one package for each engine:
#
#   ovirt-k8s-service-podman  a quadlet unit
#   ovirt-k8s-service-docker  a systemd unit that runs docker
#   ovirt-k8s-service-image   the image, for hosts without access to a registry; made when
#                             packaging/rpmbuild.sh finds the one of `make image-tar`
#
# The unit is ovirt-k8s-service.service in both, as in the package ovirt-k8s-service, see
# ovirt-k8s-service.spec. It never pulls the image.

%{!?ks_version: %global ks_version 0.0.0}
%{!?ks_release: %global ks_release 1}
%{!?ks_image: %global ks_image localhost/ovirt-k8s-service:%{ks_version}}
%bcond_with image
%global service ovirt-k8s-service
%global debug_package %{nil}
%global __os_install_post %{nil}

Name:           ovirt-k8s-service-container
Version:        %{ks_version}
Release:        %{ks_release}%{?dist}
Summary:        ovirt-k8s-service run from its image
License:        GPLv2+
URL:            https://github.com/Ride7Thus/ovirt-k8s-service
Source0:        %{service}-%{version}.tar.gz
%if %{with image}
Source1:        image.tar
%endif
ExclusiveArch:  x86_64 aarch64

BuildRequires:  systemd-rpm-macros

%global text \
ovirt-k8s-service creates Kubernetes clusters in oVirt and operates them. This\
package is for running it from the image\
%{ks_image}.

%description
%{text}

%package -n %{service}-podman
Summary:        ovirt-k8s-service run with podman
BuildArch:      noarch
Requires:       %{service}-common = %{version}-%{release}
Requires:       podman >= 4.4
Provides:       %{service}-runtime = %{version}-%{release}
Conflicts:      %{service}
Conflicts:      %{service}-docker

%description -n %{service}-podman
%{text}

%package -n %{service}-docker
Summary:        ovirt-k8s-service run with docker
BuildArch:      noarch
Requires:       %{service}-common = %{version}-%{release}
Requires:       /usr/bin/docker
Provides:       %{service}-runtime = %{version}-%{release}
Conflicts:      %{service}
Conflicts:      %{service}-podman

%description -n %{service}-docker
%{text}

%if %{with image}
%package -n %{service}-image
Summary:        Image of ovirt-k8s-service, for hosts without access to a registry
Requires:       (%{service}-podman = %{version}-%{release} or %{service}-docker = %{version}-%{release})

%description -n %{service}-image
%{text}

It has the image and loads it into podman or docker.
%endif

%prep
%setup -q -n %{service}-%{version}

%build

%install
sed -i 's|@IMAGE@|%{ks_image}|' packaging/systemd/*
install -D -m 0644 packaging/systemd/%{service}.container \
    %{buildroot}%{_sysconfdir}/containers/systemd/%{service}.container
install -d %{buildroot}%{_sysconfdir}/containers/systemd/%{service}.container.d
install -D -m 0644 packaging/systemd/%{service}-docker.service %{buildroot}%{_unitdir}/%{service}.service
%if %{with image}
install -D -m 0644 %{SOURCE1} %{buildroot}%{_datadir}/%{service}/image.tar
%endif

%global stop_service \
if [ $1 -eq 0 ]; then \
    if systemctl is-active -q %{service}.service; then \
        mkdir -p /run/%{service} && touch /run/%{service}/.start-after-swap \
    fi \
    systemctl stop %{service}.service >/dev/null 2>&1 || : \
fi

%global start_service \
if [ -e /run/%{service}/.start-after-swap ]; then \
    rm -f /run/%{service}/.start-after-swap \
    systemctl start %{service}.service >/dev/null 2>&1 || : \
else \
    systemctl try-restart %{service}.service >/dev/null 2>&1 || : \
fi

# ---- podman: the generator of the unit enables it

%preun -n %{service}-podman
%{stop_service}

%postun -n %{service}-podman
systemctl daemon-reload >/dev/null 2>&1 || :

%posttrans -n %{service}-podman
systemctl daemon-reload >/dev/null 2>&1 || :
%{start_service}

# ---- docker

%post -n %{service}-docker
if [ $1 -eq 1 ]; then
    mkdir -p /run/%{service} && touch /run/%{service}/.enable
fi

%preun -n %{service}-docker
%{stop_service}

%postun -n %{service}-docker
systemctl daemon-reload >/dev/null 2>&1 || :
if [ $1 -eq 0 ] && [ ! -e %{_unitdir}/%{service}.service ]; then
    rm -f %{_sysconfdir}/systemd/system/multi-user.target.wants/%{service}.service
fi

%posttrans -n %{service}-docker
systemctl daemon-reload >/dev/null 2>&1 || :
if [ -e /run/%{service}/.enable ]; then
    rm -f /run/%{service}/.enable
    systemctl enable %{service}.service >/dev/null 2>&1 || :
fi
%{start_service}

# ---- image

%if %{with image}
# after the units are in place: a transaction may swap docker for podman
%posttrans -n %{service}-image
if [ -e %{_sysconfdir}/containers/systemd/%{service}.container ]; then
    podman load -q -i %{_datadir}/%{service}/image.tar >/dev/null || :
else
    docker load -q -i %{_datadir}/%{service}/image.tar >/dev/null || :
fi
systemctl try-restart %{service}.service >/dev/null 2>&1 || :

%postun -n %{service}-image
if [ $1 -eq 0 ]; then
    for engine in podman docker; do
        if command -v $engine >/dev/null 2>&1; then $engine rmi %{ks_image} >/dev/null 2>&1 || :; fi
    done
fi
%endif

%files -n %{service}-podman
%license LICENSE
%{_sysconfdir}/containers/systemd/%{service}.container
%dir %{_sysconfdir}/containers/systemd/%{service}.container.d

%files -n %{service}-docker
%license LICENSE
%{_unitdir}/%{service}.service

%if %{with image}
%files -n %{service}-image
%license LICENSE
%dir %{_datadir}/%{service}
%{_datadir}/%{service}/image.tar
%endif

%changelog
* Mon Dec 28 2026 Ride7Thus - 0.1.0-0.1.dev0
- ovirt-k8s-service-podman, -docker and -image

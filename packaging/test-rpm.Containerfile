# What packaging/test-rpm.sh needs of the distribution, so that a second run does not get it again.
FROM quay.io/centos/centos:stream9
RUN dnf -q -y install httpd mod_ssl postgresql-server podman podman-docker openssl policycoreutils-python-utils \
      createrepo_c >/dev/null \
 && touch /etc/containers/nodocker \
 # the container of the test has no such cgroup controller to give
 && printf '[containers]\npids_limit = 0\n' > /etc/containers/containers.conf

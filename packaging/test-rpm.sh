#!/bin/bash
# `make test-rpm`: the packages on a made-up engine host, and on a host of their own, in a container that runs systemd. It has a
# PostgreSQL as engine-setup leaves it and the files of the engine the service reads; there is no
# engine that answers.
#   packaging/test-rpm.sh <version>
set -euo pipefail
version=${1:?version}
name=ovirt-k8s-service
rpms=$(mktemp -d)
cp "/work/dist/rpmbuild/RPMS/$(uname -m)"/*.rpm /work/dist/rpmbuild/RPMS/noarch/*.rpm "$rpms"
api=https://engine.test/ovirt-k8s-service-api
ca=/etc/pki/ovirt-engine/apache-ca.pem

step() { echo "== $*"; }
fail() {
    echo "FAILED: $*" >&2
    systemctl --no-pager -l status $name >&2 || :
    journalctl --no-pager -o cat -n 30 -u $name -u $name-prepare | cut -c 1-300 >&2 || :
    exit 1
}
status() { curl -s -o /dev/null -w '%{http_code}' --cacert $ca "$@" || :; }
# the program is there, of this architecture: without a cluster it only complains
autoscaler() {
    local run= said
    [ "$1" = package ] || run="podman exec $name"
    said=$($run /usr/libexec/$name/cluster-autoscaler 2>&1 || :)
    [[ $said = *'in-cluster config'* ]] || fail "$1: cluster-autoscaler: $said"
}
# makes a file as the service, in the file systems the service sees: its image has no programs for that
touches() {
    local pid
    if [ "$1" = package ]; then
        pid=$(systemctl show -P MainPID $name)
    else
        pid=$(podman inspect --format '{{.State.Pid}}' $name)
    fi
    setpriv --reuid "$(id -u $name)" --regid "$(id -g $name)" --clear-groups touch "/proc/$pid/root$2" || fail "$1: $2 cannot be written"
}
# there is a place for temporary files; the service can write its backups where they stay on the host, and
# nobody else can read them
writes() {
    local directory=/var/lib/$name
    touches "$1" "/tmp/$1"
    touches "$1" "$directory/$1"
    [ "$(stat -c '%a %U' $directory)" = "700 $name" ] && [ "$(stat -c %U "$directory/$1")" = $name ] ||
        fail "$1: $(ls -la $directory)"
}
# the service answers through the Apache, and lets nobody in without a token
serves() {
    for _ in $(seq 60); do
        if [ "$(status $api/healthz)" = 200 ]; then
            [ "$(status $api/v1/clusters)" = 401 ] || fail "$1: open without a token"
            [ "$(status -H 'X-Auth-Token: x' $api/v1/clusters)" = 502 ] || fail "$1: no engine, and no 502"
            systemctl is-enabled -q $name || [ "$1" = podman ] || fail "$1: not enabled"
            autoscaler "$1"
            writes "$1"
            echo "$1: serves"
            return
        fi
        sleep 0.5
    done
    fail "$1: does not answer"
}
# the packages in use, and no others
packages() {
    local found
    found=$(rpm -qa --qf '%{NAME}\n' "$name*" | sort | xargs)
    [ "$found" = "$*" ] || fail "the packages are: $found"
}

step "a host of the engine"
for _ in $(seq 60); do
    case $(systemctl is-system-running 2>/dev/null || :) in *running*|*degraded*) break ;; esac
    sleep 0.5
done
createrepo_c -q "$rpms"
printf '[ovks]\nname=ovks\nbaseurl=file://%s\ngpgcheck=0\nmodule_hotfixes=1\n' "$rpms" > /etc/yum.repos.d/ovks.repo
echo '127.0.0.1 engine.test' >> /etc/hosts
mkdir -p /etc/ovirt-engine/engine.conf.d /etc/pki/ovirt-engine
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=engine.test -addext subjectAltName=DNS:engine.test \
    -keyout /etc/pki/tls/private/localhost.key -out /etc/pki/tls/certs/localhost.crt 2>/dev/null
cp /etc/pki/tls/certs/localhost.crt /etc/pki/ovirt-engine/ca.pem
cp /etc/pki/tls/certs/localhost.crt /etc/pki/ovirt-engine/apache-ca.pem
cat > /etc/ovirt-engine/engine.conf.d/10-setup-protocols.conf <<'EOF'
ENGINE_FQDN=engine.test
ENGINE_PROXY_ENABLED=true
ENGINE_PROXY_HTTP_PORT=80
ENGINE_PROXY_HTTPS_PORT=443
EOF
cat > /etc/ovirt-engine/engine.conf.d/10-setup-database.conf <<'EOF'
ENGINE_DB_HOST="localhost"
ENGINE_DB_PORT="5432"
ENGINE_DB_USER="engine"
ENGINE_DB_PASSWORD="engine"
ENGINE_DB_DATABASE="engine"
ENGINE_DB_SECURED="False"
EOF
postgresql-setup --initdb >/dev/null
hba=/var/lib/pgsql/data/pg_hba.conf
sed -i '0,/^host/s/^host/host    engine          engine          0.0.0.0\/0               md5\nhost    engine          engine          ::0\/0                   md5\nhost/' $hba
systemctl start postgresql httpd
runuser -u postgres -- psql -q -c "CREATE ROLE engine LOGIN PASSWORD 'engine'" -c "CREATE DATABASE engine OWNER engine"

step "installation"
dnf -q -y install $name
packages $name $name-common
[ "$(systemctl is-active $name)" != active ] || fail "started before the setup"
if $name-setup engine-user </dev/null; then fail "a user without ovirt-aaa-jdbc-tool"; fi
$name-setup db --engine
key=/etc/pki/$name/keys/secret.key
[ "$(stat -c '%a %U' $key)" = "600 $name" ] || fail "$(stat -c '%a %U' $key) $key"
[ "$(stat -c '%a %U %G' /etc/$name/conf.d/10-database.conf)" = "640 root $name" ] || fail "10-database.conf"
[ "$(stat -c '%a %U %G' $hba)" = "600 postgres postgres" ] || fail "$(stat -c '%a %U %G' $hba) $hba"
PGPASSWORD=engine psql -h localhost -U engine -d engine -tAc 'SELECT count(*) FROM ovirt_k8s_service.cluster' >/dev/null ||
    fail "engine-backup could not read the tables"
grep -q 'url = https://engine.test/ovirt-engine$' /run/$name/auto.conf || fail "$(cat /run/$name/auto.conf)"
before=$(sha256sum $key /etc/$name/conf.d/10-database.conf)
systemctl start $name
serves package

step "podman"
dnf -q -y swap $name $name-podman
packages $name-common $name-podman
# the image comes in a package of its own, and the unit waits for it
dnf -q -y install $name-image
serves podman
podman ps --format '{{.Names}} {{.Image}}' | grep -q "^$name localhost/$name:$version$" || fail "$(podman ps)"
[ "$(podman inspect --format '{{.Config.User}}' $name)" = "$(id -u $name):$(id -g $name)" ] || fail "the user of the container"
$name-setup db --engine
systemctl restart $name
serves podman

step "docker"
# podman plays docker, with the package podman-docker; the unit needs the one of docker too
printf '[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/usr/bin/true\n' > /etc/systemd/system/docker.service
# docker has no images of podman: the unit loads the one of the package
systemctl stop $name
podman rmi -f localhost/$name:$version >/dev/null
dnf -q -y swap $name-podman $name-docker
systemctl start $name
packages $name-common $name-docker $name-image
serves docker
$name-setup db --engine

step "back, and an update"
dnf -q -y --allowerasing install $name
packages $name $name-common
serves package
dnf -q -y reinstall $name $name-common
serves package
[ "$before" = "$(sha256sum $key /etc/$name/conf.d/10-database.conf)" ] || fail "the key or the configuration has changed"

step "removal"
dnf -q -y remove $name $name-common
packages
[ "$(systemctl is-active $name)" != active ] || fail "still runs"
[ -e $key ] || fail "the key is gone"
[ -e /var/lib/$name/docker ] || fail "the backups are gone"
[ ! -e /etc/systemd/system/multi-user.target.wants/$name.service ] || fail "still enabled"
systemctl is-active -q httpd || fail "httpd does not run"
[ "$(status $api/healthz)" = 404 ] || fail "Apache still has the proxy"

step "a host of its own"
# this container plays both hosts; the files of the engine are not here any more
ca=/root/engine-ca.pem
cp /etc/pki/ovirt-engine/ca.pem $ca
mv /etc/ovirt-engine /root/engine-etc
mv /etc/pki/ovirt-engine /root/engine-pki
printf '<Location /ovirt-engine/api>\nRequire all denied\n</Location>\n' > /etc/httpd/conf.d/engine.conf
systemctl reload httpd
sed -i '0,/^host/s/^host/host    ovks            ovks            127.0.0.1\/32            md5\nhost/' $hba
systemctl reload postgresql
runuser -u postgres -- psql -q -c "CREATE ROLE ovks LOGIN PASSWORD 'ovks'" -c "CREATE DATABASE ovks OWNER ovks"
separate() {
    $name-setup host --engine-url https://engine.test/ovirt-engine --engine-ca-file $ca --public-host engine.test | tee /root/said
    if grep WARNING /root/said; then fail "its own Apache is not trusted"; fi
    echo ovks | $name-setup db --url postgresql://ovks@127.0.0.1/ovks
}
dnf -q -y install $name
separate
grep -q "public-ca-file = /etc/pki/$name/engine-ca.pem" /etc/$name/conf.d/30-host.conf || fail "$(cat /etc/$name/conf.d/30-host.conf)"
systemctl start $name
serves package
if journalctl --no-pager -o cat -u $name-prepare -n 5 | grep "not the host of the engine"; then fail "it is told already"; fi
dnf -q -y swap $name $name-podman
dnf -q -y install $name-image
separate
systemctl restart $name
serves podman

echo "all right"

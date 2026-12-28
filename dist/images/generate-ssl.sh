#!/usr/bin/env bash
set -euo pipefail

ovs-pki init -l /dev/stdout --force
cp /var/lib/openvswitch/pki/switchca/private/cakey.pem /etc/ovn/
cp /var/lib/openvswitch/pki/switchca/cacert.pem /etc/ovn/
cd /etc/ovn
# Keep the OVN role identity exact instead of ovs-pki's default suffixed name.
ovs-pki req ovn --unique -l /dev/stdout --force
services=(ovn-central ovn-nb ovn-sb ovn-northd kube-ovn-controller kube-ovn-monitor kube-ovn-cni kube-ovn-pinger)
san=DNS:ovn
for service in "${services[@]}"; do
  san+=",DNS:$service,DNS:$service.kube-system,DNS:$service.kube-system.svc,DNS:$service.kube-system.svc.cluster.local"
done
openssl x509 -req -in ovn-req.pem -CA cacert.pem -CAkey cakey.pem \
  -set_serial "0x$(openssl rand -hex 16)" -days 3650 -out ovn-cert.pem \
  -extfile <(printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=%s\n' "$san")
chmod 666 cakey.pem cacert.pem ovn-req.pem ovn-cert.pem ovn-privkey.pem

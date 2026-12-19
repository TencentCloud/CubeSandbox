#!/usr/bin/env bash
# Run only via `make -C CubeEgress test-tproxy`. This container has no host
# networking, host bpffs or cluster credentials. veth replaces the VM boundary.
set -euo pipefail
[[ -f /.dockerenv && -x /test/runtime.test && ! -e /sys/class/net/eth0 ]] ||
    { echo 'Requires a disposable --network none test container' >&2; exit 1; }
mount -t bpf bpf /sys/fs/bpf

export CUBE_SANDBOX_NETWORK_CIDR=10.30.0.0/24
ip link add cube-dev type dummy
ip link set cube-dev address 20:90:6f:cf:cf:cf up
ip addr add 10.30.0.1/24 dev cube-dev
ip neigh add 10.30.0.7 lladdr 20:90:6f:fc:fc:fc nud permanent dev cube-dev

ip netns add guest
ip link add tap-l7 type veth peer name eth0 netns guest
ip link set tap-l7 address 20:90:6f:cf:cf:cf up
ip -n guest link set eth0 address 20:90:6f:fc:fc:fc up
ip -n guest addr add 169.254.68.6/30 dev eth0
ip -n guest route add default via 169.254.68.5
ip -n guest neigh add 169.254.68.5 lladdr 20:90:6f:cf:cf:cf nud permanent dev eth0

ip netns add origin
ip link add uplink type veth peer name eth0 netns origin
ip link set uplink up
ip addr add 198.51.100.1/24 dev uplink
ip -n origin link set eth0 address 02:00:00:00:00:02 up
ip -n origin addr add 198.51.100.2/24 dev eth0
# Outside the guest's direct 198.51.100.0/25 grant, reachable only via L7.
ip -n origin addr add 198.51.100.130/24 dev eth0
ip -n origin link set lo up

# Distinct trust roots make unexpected interception a handshake failure.
ca=/etc/cube/ca
openssl req -x509 -newkey rsa:2048 -nodes -days 40 -subj /CN=Inspection \
    -keyout "$ca/cube-root-ca.key" -out "$ca/cube-root-ca.crt" 2>/dev/null
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=Origin \
    -addext 'subjectAltName=DNS:*.example.test,IP:198.51.100.2' \
    -keyout "$ca/placeholder.key" -out "$ca/placeholder.crt" 2>/dev/null
cp "$ca/placeholder.crt" /usr/local/share/ca-certificates/origin.crt
update-ca-certificates >/dev/null
ip netns exec origin python3 /test/tproxy_fixture.py origin &
bash /test/cube-egress-iptables-init.sh up
# The Go test owns both proxy processes so it can stop the first master
# and wait for its workers to exit without touching the TAP or pinned maps.
diagnose() {
    iptables -t mangle -nvL TRANSPROXY
    tc -s filter show dev tap-l7 ingress
    for ns in guest origin; do
        ip netns exec "$ns" nstat -az | grep -E 'ListenDrops|ListenOverflows|TCPTimeouts|TCPBacklogDrop|InCsumErrors|InHdrErrors|TcpInErrs'
    done
    grep -E '\[(warn|error|crit|alert|emerg)\]' /tmp/proxy.log || true
}
trap 'if (( $? )); then diagnose; fi' EXIT
curl -fs -o /dev/null --retry 5 --retry-all-errors --max-time 3 http://198.51.100.2:18080/
export CUBE_TEST_TPROXY=1
/test/runtime.test -test.v -test.run '^TestEgressTPROXY$' -test.timeout 90s | tee /tmp/runtime.log
grep -q '^--- PASS: TestEgressTPROXY ' /tmp/runtime.log

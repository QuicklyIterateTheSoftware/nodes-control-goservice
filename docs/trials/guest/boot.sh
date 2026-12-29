#!/bin/bash
# At each start of the virtual machine of update-trial.sh, before the agent: the way to the control service, and a place for the other node, which is a
# second agent with a network namespace of its own.
ip route del default 2>/dev/null
grep -q nodes.example.org /etc/hosts || echo "10.0.2.2 nodes.example.org" >> /etc/hosts
grep -qxF "$(sed -n 2p /seed/ca.pem)" /etc/ssl/certs/ca-certificates.crt || cat /seed/ca.pem >> /etc/ssl/certs/ca-certificates.crt
to=10.0.2.2:$(cat /seed/port)
ip netns add peer
ip link add peer0 type veth peer name eth0 netns peer
ip addr add 192.168.78.1/24 dev peer0 && ip link set peer0 up
ip -n peer addr add 192.168.78.2/24 dev eth0 && ip -n peer link set eth0 up && ip -n peer link set lo up && ip -n peer route add default via 192.168.78.1
sysctl -qw net.ipv4.ip_forward=1
iptables -t nat -A OUTPUT -d 10.0.2.2 -p tcp --dport 443 -j DNAT --to-destination "$to"
iptables -t nat -A PREROUTING -d 10.0.2.2 -p tcp --dport 443 -j DNAT --to-destination "$to"
iptables -t nat -A POSTROUTING -s 192.168.78.0/24 ! -o peer0 -j MASQUERADE
iptables -P FORWARD ACCEPT
mkdir -p /etc/docker /run/trial
exit 0

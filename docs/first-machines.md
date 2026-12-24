# The first four machines

How to put the agent on the first machines, how to see that nothing else was disturbed, and the way back. The old
tunnel (interface `qits0`, service `qits-node-tunnel`, UDP 47812, 100.96.0.0/24 and its DNS) stays as it is.

| Order | Machine | Its way to the others |
|---|---|---|
| 1 | `qits-laptop` | none yet: it is the first |
| 2 | `workstation` (WSL2) | direct: it calls `qits-laptop`. Behind the NAT of WSL nobody can call it |
| 3 | `ws-proof` | direct, with each of the two |
| 4 | the platform host | it becomes the gateway for all |

`<domain>` is the platform's domain, `<name>` the machine's name in `qits targets list`. `qits nodes` with a change is for
an admin.

## Two rules

1. **The first machine is one that you reach without the mesh:** you sit at it, or you come over the LAN or a public
   address. The same is wise for each later one.
2. **Never join again, update or uninstall over a connection that runs through the mesh** (an address in 100.97.0.0/24).
   The agent stops meanwhile. If it does not come back, you are locked out. Use the LAN, the old tunnel or the console.

## 1. Before

```sh
snap() {
  ip -br addr; ip rule; ip route show table all; resolvectl dns; resolvectl domain
  sudo nft -s list ruleset; sudo iptables-save | grep -v '^[#:]'
  systemctl show qits-node-tunnel -p MainPID,ActiveEnterTimestamp,NRestarts
}
snap > ~/nodes-before.txt
ip route show table all | grep -E '100\.9[78]\.'
ip route show table all | grep -E '100\.64\.0\.0/10'
systemctl is-system-running
curl -fsS https://nodes.<domain>/nodes/q/health/ready
```

- **Stop** when the first `grep` finds anything (the network is in use), or when the last line fails: the control service
  is reached through the old tunnel until qits-5016.
- When the second one finds something, another VPN has that range. Its firewall rules may drop 100.97.0.0/24.
- On `workstation`, `is-system-running` must not say `offline`. Else the install script says how to switch systemd on.

Write these down. They change nothing, but explain a surprise:

```sh
sysctl -a 2>/dev/null | grep '\.rp_filter'
nmcli device 2>/dev/null
ip -4 addr | grep secondary
sudo ufw status 2>/dev/null
```

- `rp_filter` 1 lets the kernel drop most packets with a forged source; with 0 or 2 the agent alone does it.
- NetworkManager must leave `nodes0` alone, see step 3.
- On a machine with secondary addresses, others may call any of them. The agent answers from the one that was called.
- A firewall such as ufw has to let in the agent's UDP port on a machine that others call.

Leave this running in a second terminal. It uses the old tunnel and its DNS, and prints a time for each failure only:

```sh
while sleep 1; do curl -fsS -m 3 -o /dev/null https://nodes.<domain>/nodes/q/health/ready || date; done
```

## 2. Join

An admin makes the token. It is shown once and is for this machine only:

```sh
qits nodes invite --node <name>
```

On the machine:

```sh
curl -fsSL https://nodes.<domain>/join/sh | sudo sh
```

It asks for the token and ends with one of these:

| It says | Then |
|---|---|
| `THIS NODE WORKS` | go on with step 3 |
| `… REACHES NO OTHER NODE` | expected on machines 2 and 3 until their direct connection is defined, and on machine 4 until its public address is recorded. Do that now, see below |
| `… HAS NOT REACHED THE CONTROL SERVICE`, `THE AGENT DOES NOT RUN` | `sudo journalctl -u nodes-agent -n 50`, then the way back |
| `goes on as it was` or `everything was taken off again` | it failed, and changed nothing for good. The reason is above it |

**Direct connections, for machines 2 and 3.** `--node` is the one that calls. `workstation` always calls, and never is
called:

```sh
qits nodes direct set --node workstation --to qits-laptop --address <LAN address of qits-laptop>
qits nodes direct set --node workstation --to ws-proof --address <LAN address of ws-proof>
qits nodes direct set --node qits-laptop --to ws-proof --address <LAN address of ws-proof>
```

`qits nodes show --node <name> -o json` has the addresses and the UDP port that the called machine reports. The agents
hear of the connection within a minute or so.

**The gateway, for machine 4.** UDP 27812 has to be open at the provider and in the host's firewall:

```sh
echo '{"addresses":[{"address":"<public address>","port":27812}]}' | qits nodes address --node <name>
```

## 3. Look

```sh
sudo nodes-agent status
systemctl status nodes-agent
sudo journalctl -u nodes-agent -n 50
ping -c 5 100.97.0.<another node>
snap > ~/nodes-after.txt; diff ~/nodes-before.txt ~/nodes-after.txt
nmcli device 2>/dev/null | grep nodes0
```

The old tunnel was not disturbed when all of these hold:

- `diff` shows only lines with `nodes0` or `100.97.0.`. Docker or a DHCP lease may add lines of their own: look at them.
- `qits-node-tunnel` has the same `MainPID` and `ActiveEnterTimestamp`.
- The loop in the second terminal printed nothing.

NetworkManager may show `nodes0` as `unmanaged` or `connected (externally)`. With anything else it can take the address
away: go the way back and report it.

On machine 4, also check from every other machine that `sudo nodes-agent status` has a way to it, and that two of them
still reach each other after `qits nodes direct delete` of their connection: that is the way through the gateway. Define
the connection again afterwards.

**Restart the machine** and repeat this step; now `MainPID` and the time differ. `workstation` restarts with
`wsl --shutdown` in Windows, which ends everything that runs in WSL. Restart the platform host only in an agreed
maintenance window: the platform is down meanwhile.

Leave a machine for a day before the next one. Its memory: `systemctl show nodes-agent -p MemoryPeak,MemoryMax`.

## 4. The way back

Not over the mesh, see above.

```sh
sudo nodes-agent uninstall
snap | diff ~/nodes-before.txt -
```

```sh
qits nodes remove --node <name>
```

- `diff` shows nothing of `nodes0` or `100.97.0.`.
- When the program itself is broken:

  ```sh
  sudo systemctl disable --now nodes-agent
  sudo rm -rf /etc/systemd/system/nodes-agent.service /usr/local/bin/nodes-agent /var/lib/nodes-agent /var/lib/private/nodes-agent
  sudo systemctl daemon-reload
  ```
- To only pause it: `sudo systemctl stop nodes-agent`. `nodes0` goes with it, and `start` brings it back.
- The platform host stays a node but is no gateway any more after
  `echo '{"addresses":[]}' | qits nodes address --node <name>`. Nodes without a direct connection then lose each other.

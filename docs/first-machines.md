# The first four machines

Each machine has its own section, with a block to copy for each phase. The old tunnel (interface `qits0`, service
`qits-node-tunnel`, UDP 47812, 100.96.0.0/24 and its DNS) stays as it is.

| Order | Machine (`hostname`) | Its way to the others |
|---|---|---|
| 1 | `qits-laptop` | none yet: it is the first |
| 2 | `workstation` (`DESKTOP-3630IEI`, a WSL2) | direct: it calls. Behind the NAT of WSL nobody can call it |
| 3 | `ws-proof` (`qits-ci`) | direct, with each of the two |
| 4 | `ubuntu-16gb-fsn1-1`, the platform host | it becomes the gateway for all |

## Who does what

- **Owner, at the machine:** every block marked so. They use `sudo`.
- **Owner, signed in with `qits`, anywhere:** `qits nodes invite`. It shows the token once, so an agent does not run it.
  **`qits update` before the first one:** an older CLI does not have the command.
- **Desk:** the maintenance window, the direct connections, the public address. The owner can do these too.

**Not before** a release of `qits` has `qits nodes` (qits-5015), and the desk has said go for this machine. Leave a machine
for a day before the next one.

## Rules

1. **Reach the machine without the mesh:** sit at it, or come over the LAN or a public address.
2. **Never join again, update or uninstall over a connection that runs through the mesh** (100.97.0.0/24). The agent stops
   meanwhile. If it does not come back, you are locked out.
3. **Drain before each restart.** In maintenance a machine gets no new release and no new workspace; what runs there
   finishes. Wait until `qits targets usage` shows **0 leases running** for it, and `qits release-request preparers` shows
   no command and no memory held. `--until 4h` ends the window by itself: start it again when you need longer.
4. **Join at the private address**, as these blocks do. At the public one a hijacked ingress could keep the token
   and use it for a machine of its own. The public address is for machines that have no other way
   and hold nothing that matters. Afterwards every agent may use it: it believes only what the control service has signed.
   What a hijacked ingress still can do is keep changes from it, and read its peer list.
   Never put an agent from before qits-5016 back on a machine that joined at the public address: it is refused there, the
   tunnels stay, and changes stop until the newer one runs again.
5. **Copy the whole token**, with the dot and what is behind it.
6. Copy a block as a whole, with its brackets. It stops by itself where it has to.

## What the join block says

It takes a snapshot, watches the old tunnel, joins, and compares.

| It says | Then |
|---|---|
| `THIS NODE WORKS` | go on |
| `... REACHES NO OTHER NODE` | expected on machines 2 to 4 until the next block of their section |
| `... HAS NOT REACHED THE CONTROL SERVICE`, `THE AGENT DOES NOT RUN` | `sudo journalctl -u nodes-agent -n 50`, then the way back |
| `goes on as it was`, `everything was taken off again` | it failed, and changed nothing for good. The reason is above it |
| `STOP` | nothing was changed. Without the control service: these blocks reach it through the old tunnel. **A machine without that tunnel** can join at the public address (rule 4), with the public script of qits-artifacts |
| `Changed on this machine besides nodes0: NOTHING` | the old tunnel was not touched. Docker or a DHCP lease may show lines of their own; a line with `qits0`, `MainPID` or `100.96.` means: the way back |
| `OLD TUNNEL FAILED` more than once | the way back |
| `nodes0:unmanaged`, `nodes0:connected (externally)`, or no such line | good. Anything else: NetworkManager can take the address away. The way back |
| `Status: active` | ufw runs. Others can call this machine only after `sudo ufw allow 27812/udp` (the port is in `qits nodes show`) |

## 1. `qits-laptop`

It runs releases, no workspaces.

The join needs no maintenance window: it touches nothing that runs. Only the restart after it does.

**Owner, signed in with `qits`:** the token.

```sh
qits update
qits nodes invite --node qits-laptop
```

**Owner, at the machine:** join. It asks for your password, then for the token.

```sh
(
W=https://nodes.wohlben.eu
[ "$(hostname)" = qits-laptop ] || { echo "STOP: this is $(hostname), not qits-laptop"; exit 1; }
curl -fsS -m 10 -o /dev/null $W/nodes/q/health/ready || { echo "STOP: no control service. Nothing was changed"; exit 1; }
sudo -v || exit 1
snap() {
  { ip -br addr; ip rule; ip route show table all; resolvectl dns; resolvectl domain; sudo nft -s list ruleset
    sudo iptables-save | grep -v '^[#:]'; systemctl show qits-node-tunnel -p MainPID,ActiveEnterTimestamp
  } 2>&1 | sed 's/ expires [0-9]*sec//' | grep -v veth
}
snap > ~/nodes-before.txt
while sleep 1; do curl -fs -m 3 -o /dev/null $W/nodes/q/health/ready || echo "OLD TUNNEL FAILED $(date +%T)"; done &
trap "kill $!" EXIT
curl --proto '=https' -fsSL $W/join/sh | sudo sh
echo; echo "Changed on this machine besides nodes0:"
snap | diff ~/nodes-before.txt - | grep '^[<>]' | grep -vE 'nodes0|100\.97\.0\.' || echo "NOTHING"
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
sudo ufw status 2>/dev/null | grep '^Status'
)
```

**Desk:** before the restart, drain, and wait as in rule 3.

```sh
qits targets maintenance start --target qits-laptop --until 4h --reason 'a restart after it joined the nodes network (qits-5019)'
qits targets usage
qits release-request preparers
```

**Owner, at the machine:** `sudo reboot`, wait two minutes, and look:

```sh
(
systemctl is-active qits-node-tunnel nodes-agent
curl -fsS -m 10 -o /dev/null https://nodes.wohlben.eu/nodes/q/health/ready && echo "OLD TUNNEL WORKS"
sudo nodes-agent status
ip -br addr show nodes0
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
systemctl show nodes-agent -p MemoryPeak,MemoryMax
)
```

Good is: `active` twice, `OLD TUNNEL WORKS`, `control service: ok`, and an address 100.97.0.x at `nodes0`.

**Desk:** when the laptop is `CONNECTED` again, end the window.

```sh
qits targets list
qits targets maintenance end --target qits-laptop
```

## 2. `workstation`

It runs releases. **`wsl --shutdown` also ends the container of the ad-hoc agents there**, and everything else in WSL.
`qits targets usage` does not count that container, so 0 leases does not mean that nobody works there.

- **Who carries on:** the desk, whose container is on the platform host. It keeps the window and answers for the agents.
  The agents on `ws-proof` go on. The ad-hoc agents of `workstation` pause; urgent work of theirs is handed to the desk
  before, on its work item.
- **What stays:** their files and conversations. Running commands, tests and sub-agents are lost.

**Owner, to each ad-hoc agent there:** "Commit and push everything, and write on your item what is not done and what you
wait for." Note the names, which `qits agents list` shows.

**Desk:** drain, and wait as in rule 3.

```sh
qits targets maintenance start --target workstation --until 4h --reason 'joins the nodes network, with a restart (qits-5019)'
qits targets usage
qits release-request preparers
```

**Owner, signed in with `qits`:** the token.

```sh
qits nodes invite --node workstation
```

**Owner, in WSL on the machine:** join.

```sh
(
W=https://nodes.wohlben.eu
[ "$(hostname)" = DESKTOP-3630IEI ] || { echo "STOP: this is $(hostname), not DESKTOP-3630IEI"; exit 1; }
curl -fsS -m 10 -o /dev/null $W/nodes/q/health/ready || { echo "STOP: no control service. Nothing was changed"; exit 1; }
sudo -v || exit 1
snap() {
  { ip -br addr; ip rule; ip route show table all; resolvectl dns; resolvectl domain; sudo nft -s list ruleset
    sudo iptables-save | grep -v '^[#:]'; systemctl show qits-node-tunnel -p MainPID,ActiveEnterTimestamp
  } 2>&1 | sed 's/ expires [0-9]*sec//' | grep -v veth
}
snap > ~/nodes-before.txt
while sleep 1; do curl -fs -m 3 -o /dev/null $W/nodes/q/health/ready || echo "OLD TUNNEL FAILED $(date +%T)"; done &
trap "kill $!" EXIT
curl --proto '=https' -fsSL $W/join/sh | sudo sh
echo; echo "Changed on this machine besides nodes0:"
snap | diff ~/nodes-before.txt - | grep '^[<>]' | grep -vE 'nodes0|100\.97\.0\.' || echo "NOTHING"
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
sudo ufw status 2>/dev/null | grep '^Status'
)
```

**Desk or owner:** the direct connection. It shows the addresses of `qits-laptop` and asks which one. Take the one in the
home network. The agents hear of it within a minute or so.

```sh
(
direct() {
  qits nodes show --node "$2" -o json | grep -B 2 '"kind" *: *"lan"'
  printf 'Which address of %s: ' "$2"; read -r a
  qits nodes direct set --node "$1" --to "$2" --address "$a"
}
direct workstation qits-laptop
)
```

**Owner:** when every agent has pushed, stop each of them in WSL, then restart it from Windows (PowerShell):

```sh
qits agents adhoc stop <name>
```

```powershell
wsl --shutdown
```

Open WSL again, wait two minutes, and look:

```sh
(
systemctl is-active qits-node-tunnel nodes-agent
curl -fsS -m 10 -o /dev/null https://nodes.wohlben.eu/nodes/q/health/ready && echo "OLD TUNNEL WORKS"
sudo nodes-agent status
ip -br addr show nodes0
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
printf 'Address of another node, from "qits nodes list": '; read -r a; ping -c 5 "$a"
systemctl show nodes-agent -p MemoryPeak,MemoryMax
)
```

Now `qits-laptop` has a line with `direct`, and answers the ping.

**Owner:** bring the agents back, each in a terminal of its own. Without a name it shows a list to pick from.

```sh
qits agents adhoc restore <name>
```

**Desk:** when `workstation` is `CONNECTED` again, end the window.

```sh
qits targets list
qits targets maintenance end --target workstation
```

## 3. `ws-proof`

It runs releases and workspaces. A workspace does not end by itself, so the desk stops each one.

**Desk:** drain. The last line lists the workspaces; the number is under `OWNER REF`. Tell their agents to push. When they
have, stop each one, then wait as in rule 3.

```sh
qits targets maintenance start --target ws-proof --until 4h --reason 'joins the nodes network, with a restart (qits-5019)'
qits targets usage
qits release-request preparers
qits targets leases --target ws-proof --type WORKSPACE --state RUNNING
```

```sh
qits workspaces stop <number>
```

**Owner, signed in with `qits`:** the token.

```sh
qits nodes invite --node ws-proof
```

**Owner, at the machine:** join.

```sh
(
W=https://nodes.wohlben.eu
[ "$(hostname)" = qits-ci ] || { echo "STOP: this is $(hostname), not qits-ci"; exit 1; }
curl -fsS -m 10 -o /dev/null $W/nodes/q/health/ready || { echo "STOP: no control service. Nothing was changed"; exit 1; }
sudo -v || exit 1
snap() {
  { ip -br addr; ip rule; ip route show table all; resolvectl dns; resolvectl domain; sudo nft -s list ruleset
    sudo iptables-save | grep -v '^[#:]'; systemctl show qits-node-tunnel -p MainPID,ActiveEnterTimestamp
  } 2>&1 | sed 's/ expires [0-9]*sec//' | grep -v veth
}
snap > ~/nodes-before.txt
while sleep 1; do curl -fs -m 3 -o /dev/null $W/nodes/q/health/ready || echo "OLD TUNNEL FAILED $(date +%T)"; done &
trap "kill $!" EXIT
curl --proto '=https' -fsSL $W/join/sh | sudo sh
echo; echo "Changed on this machine besides nodes0:"
snap | diff ~/nodes-before.txt - | grep '^[<>]' | grep -vE 'nodes0|100\.97\.0\.' || echo "NOTHING"
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
sudo ufw status 2>/dev/null | grep '^Status'
)
```

**Desk or owner:** the direct connections. Take the address in the home network.

```sh
(
direct() {
  qits nodes show --node "$2" -o json | grep -B 2 '"kind" *: *"lan"'
  printf 'Which address of %s: ' "$2"; read -r a
  qits nodes direct set --node "$1" --to "$2" --address "$a"
}
direct workstation ws-proof
direct qits-laptop ws-proof
)
```

**Owner, at the machine:** `sudo reboot`, wait two minutes, and look:

```sh
(
systemctl is-active qits-node-tunnel nodes-agent
curl -fsS -m 10 -o /dev/null https://nodes.wohlben.eu/nodes/q/health/ready && echo "OLD TUNNEL WORKS"
sudo nodes-agent status
ip -br addr show nodes0
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
printf 'Address of another node, from "qits nodes list": '; read -r a; ping -c 5 "$a"
systemctl show nodes-agent -p MemoryPeak,MemoryMax
)
```

**Desk:** when `ws-proof` is `CONNECTED` again, end the window and start each workspace that was stopped. An agent that is
not `RUNNING` in `qits agents list` after that: `qits agents restart --work <its item or id>`.

```sh
qits targets list
qits targets maintenance end --target ws-proof
```

```sh
qits workspaces start <number>
```

## 4. `ubuntu-16gb-fsn1-1`, the platform host

**This step opens UDP 27812 of the platform host to the whole internet; the owner opens it at the provider.** Only
WireGuard answers there, and only to nodes that have joined.

**Owner, signed in with `qits`:** the token.

```sh
qits nodes invite --node ubuntu-16gb-fsn1-1
```

**Owner, at the machine:** join. Come over the public address or the provider's console.

```sh
(
W=https://nodes.wohlben.eu
[ "$(hostname)" = ubuntu-16gb-fsn1-1 ] || { echo "STOP: this is $(hostname), not ubuntu-16gb-fsn1-1"; exit 1; }
curl -fsS -m 10 -o /dev/null $W/nodes/q/health/ready || { echo "STOP: no control service. Nothing was changed"; exit 1; }
sudo -v || exit 1
snap() {
  { ip -br addr; ip rule; ip route show table all; resolvectl dns; resolvectl domain; sudo nft -s list ruleset
    sudo iptables-save | grep -v '^[#:]'; systemctl show qits-node-tunnel -p MainPID,ActiveEnterTimestamp
  } 2>&1 | sed 's/ expires [0-9]*sec//' | grep -v veth
}
snap > ~/nodes-before.txt
while sleep 1; do curl -fs -m 3 -o /dev/null $W/nodes/q/health/ready || echo "OLD TUNNEL FAILED $(date +%T)"; done &
trap "kill $!" EXIT
curl --proto '=https' -fsSL $W/join/sh | sudo sh
echo; echo "Changed on this machine besides nodes0:"
snap | diff ~/nodes-before.txt - | grep '^[<>]' | grep -vE 'nodes0|100\.97\.0\.' || echo "NOTHING"
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
sudo ufw status 2>/dev/null | grep '^Status'
)
```

**Owner:** open UDP 27812 in the provider's firewall, and in ufw if it runs. Then, **desk or owner**, make it the gateway.
It shows the public addresses of the host and asks which one:

```sh
(
qits nodes show --node ubuntu-16gb-fsn1-1 -o json | grep -B 2 '"kind" *: *"public"'
printf 'Which address: '; read -r a
echo "{\"addresses\":[{\"address\":\"$a\",\"port\":27812}]}" | qits nodes address --node ubuntu-16gb-fsn1-1
)
```

**Owner, at each of the other three:** `sudo nodes-agent status` has a line for `ubuntu-16gb-fsn1-1`. To see that the way
through the gateway works, take one direct connection away, ping between the two, and define it again as above:

```sh
qits nodes direct delete --node qits-laptop --to ws-proof
```

**The restart** needs a window of its own, agreed with the owner: the platform and the desk are down meanwhile. Rule 3 holds
here too: `qits targets maintenance start --target ubuntu-16gb-fsn1-1 ...` before. The desk's own workspace still counts as a
lease then, so wait for 1 and not for 0. Afterwards the owner looks:

```sh
(
systemctl is-active qits-node-tunnel nodes-agent
curl -fsS -m 10 -o /dev/null https://nodes.wohlben.eu/nodes/q/health/ready && echo "OLD TUNNEL WORKS"
sudo nodes-agent status
ip -br addr show nodes0
nmcli -g DEVICE,STATE device 2>/dev/null | grep nodes0
printf 'Address of another node, from "qits nodes list": '; read -r a; ping -c 5 "$a"
systemctl show nodes-agent -p MemoryPeak,MemoryMax
)
```

```sh
qits targets list
qits targets maintenance end --target ubuntu-16gb-fsn1-1
```

## The way back

**Owner, at the machine**, not over the mesh. It needs no restart, so no draining:

```sh
sudo nodes-agent uninstall
ip -br addr show nodes0
```

The second line has to say that `nodes0` does not exist. Then, **owner or desk**, with the machine's name:

```sh
qits nodes remove --node <name>
```

- When the program itself is broken:

  ```sh
  sudo systemctl disable --now nodes-agent
  sudo rm -rf /etc/systemd/system/nodes-agent.service /usr/local/bin/nodes-agent /var/lib/nodes-agent /var/lib/private/nodes-agent
  sudo systemctl daemon-reload
  ```
- To only pause it: `sudo systemctl stop nodes-agent`. `nodes0` goes with it, and `start` brings it back.
- The platform host stays a node but is no gateway any more after
  `echo '{"addresses":[]}' | qits nodes address --node ubuntu-16gb-fsn1-1`. Nodes without a direct connection then lose
  each other. The owner closes UDP 27812 at the provider.

## Good to know

- `ip route show table all | grep 100.64.0.0/10` finds another VPN in that range. Its firewall may drop 100.97.0.0/24.
- `rp_filter` 1 lets the kernel drop most packets with a forged source; with 0 or 2 the agent alone does it.
- On a machine with secondary addresses, others may call any of them. The agent answers from the one that was called.

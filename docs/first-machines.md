# The first four machines

Every machine joins the same way. The old tunnel (interface `qits0`, service `qits-node-tunnel`, UDP 47812) stays as it is.

| Order | Machine | Its hostname | Its way to the others |
|---|---|---|---|
| 1 | `qits-laptop` | `qits-laptop` | none yet: it is the first |
| 2 | `workstation` | `DESKTOP-3630IEI`, a WSL2 | direct: it calls. Behind the NAT of WSL nobody can call it |
| 3 | `ws-proof` | `qits-ci` | direct, with each of the two |
| 4 | `ubuntu-16gb-fsn1-1`, the platform host | the same | it becomes the gateway for all |

Leave a machine for a day before the next one. The owner works at the machines and makes the lines. The desk does the
maintenance windows, direct connections and public address; the owner can do these too.

## For each machine

**1. The line.** Owner, signed in with `qits` anywhere. An agent does not run it: the line has a secret in it. **`qits update`
before the first one:** an older CLI does not have the command.

```sh
qits nodes invite --node <machine>
```

**2. Join.** Owner: paste the line on that machine. Sit at it, or come over the LAN or a public address, **never through
the mesh** (100.97.0.0/24). It touches nothing that runs, so it needs no maintenance window. At the end it says:

| It says | Then |
|---|---|
| `THIS NODE WORKS`, `Nothing else on this machine changed.` | done |
| `... REACHES NO OTHER NODE YET` | expected on machines 2 to 4, until the connection of their section is there |
| `SOMETHING ELSE ... CHANGED` | it shows what. Docker or a DHCP lease can do that. A route, DNS, the firewall or the old tunnel: undo it |
| `... WAS INTERRUPTED` | the old tunnel did not answer for a while: undo it |
| `IS THIS THE RIGHT MACHINE?` | read the two names. Wrong: undo it |
| `ufw is on ...`, `NETWORKMANAGER CAN ...` | it says the command |
| `Nothing was changed`, `goes on as it was`, `everything was taken off again` | it failed. The reason is above |

**3. Its connections**, if its section has any.

**4. Restart.** Desk: drain first. Wait until `usage` shows **0 leases running** for the machine, and `preparers` no command
and no memory held.

```sh
qits targets maintenance start --target <machine> --until 4h --reason 'a restart after it joined the nodes network (qits-5019)'
qits targets usage
qits release-request preparers
```

Owner: restart the machine, wait two minutes, and look. It says in words what is wrong, if anything is.

```sh
sudo nodes-agent status
```

Desk: when `qits targets list` shows the machine as `CONNECTED` again, end the window.

```sh
qits targets maintenance end --target <machine>
```

**To undo it.** Owner at the machine, not through the mesh: `sudo nodes-agent uninstall`. It needs no restart. Then, owner or
desk: `qits nodes remove --node <machine>`.

## A direct connection

Desk or owner. The first command shows the addresses of the machine that is called; take the one in the home network. The
agents hear of it within a minute or so.

```sh
qits nodes show --node <called>
qits nodes direct set --node <caller> --to <called> --address <address>
```

## What only one machine needs

**`workstation`.** Connection: `workstation` calls `qits-laptop`.

- The restart is `wsl --shutdown` in PowerShell, and then opening WSL again. It ends everything in WSL, **also the container of
  the ad-hoc agents, which `qits targets usage` does not count**. Their files and conversations stay; running commands are lost.
- Before it, the owner tells each ad-hoc agent: "Commit and push everything, and write on your item what is not done and what
  you wait for", notes the names from `qits agents list`, and stops each with `qits agents adhoc stop <name>`. Afterwards
  `qits agents adhoc restore <name>`, each in a terminal of its own. Urgent work goes to the desk meanwhile.

**`ws-proof`.** Connections: `workstation` calls `ws-proof`, and `qits-laptop` calls `ws-proof`.

- It runs workspaces, which do not end by themselves. In the window, the desk lists them, tells their agents to push, and stops
  each. The number is under `OWNER REF`.

  ```sh
  qits targets leases --target ws-proof --type WORKSPACE --state RUNNING
  qits workspaces stop <number>
  ```

  Afterwards `qits workspaces start <number>`. An agent that is then not `RUNNING` in `qits agents list`:
  `qits agents restart --work <its item or id>`.

**`ubuntu-16gb-fsn1-1`.** It becomes the gateway, and **that opens its UDP port 27812 to the whole internet**. Only WireGuard
answers there, and only to nodes that have joined.

- After the join the owner opens UDP 27812 in the provider's firewall, and in ufw if it runs. Then, with its public address
  from `qits nodes show --node ubuntu-16gb-fsn1-1`:

  ```sh
  echo '{"addresses":[{"address":"<address>","port":27812}]}' | qits nodes address --node ubuntu-16gb-fsn1-1
  ```

- `sudo nodes-agent status` on each of the other three now has a line for it. To try the gateway, take one connection away,
  ping between the two, and define it again: `qits nodes direct delete --node qits-laptop --to ws-proof`.
- **Its restart takes the platform and the desk down**, so agree on its window with the owner. The desk's own workspace counts as a
  lease: wait for 1, not 0.
- To stop the others from using it as a gateway, the owner closes the port at the provider. Taking the recorded address away
  (`echo '{"addresses":[]}' | qits nodes address --node ubuntu-16gb-fsn1-1`) is not enough when its agent reports a public IPv4 address: that alone makes a
  gateway too ([contract](contract.md), section 6). Nodes without a direct connection then lose each other.

## Good to know

- **The line joins at the private address.** At the public one a hijacked ingress could keep the token and use it for a machine
  of its own. That one is for machines that have no other way (`qits nodes invite --outside`).
- **A machine without the old tunnel** hears of changes through one that has it (README, "Without the old tunnel"). Keep the
  old tunnel on these four until qits-4988. On `ubuntu-16gb-fsn1-1`, if ufw runs there:
  `sudo ufw allow in on nodes0 to any port 27813 proto tcp`. `sudo nodes-agent status` says whether others can go through
  a machine.
- To only pause a node: `sudo systemctl stop nodes-agent`. `nodes0` goes with it, and `start` brings it back.
- When the program itself is broken, so that it cannot uninstall:

  ```sh
  sudo systemctl disable --now nodes-agent
  sudo rm -rf /etc/systemd/system/nodes-agent.service /usr/local/bin/nodes-agent /var/lib/nodes-agent /var/lib/private/nodes-agent
  sudo systemctl daemon-reload
  ```
- `ip route show table all | grep 100.64.0.0/10` finds another VPN in that range. Its firewall may drop 100.97.0.0/24.
- `rp_filter` 1 lets the kernel drop most packets with a forged source; with 0 or 2 the agent alone does it.
- On a machine with secondary addresses, others may call any of them. The agent answers from the one that was called.

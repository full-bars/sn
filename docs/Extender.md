# Let the network reach your provider on port 443

An extender is a provider that also listens on a port the internet can reach, so the network can publish your address and clients can connect through it. The network accepts each address family on its own, IPv4 and IPv6, and each one has its own `activate v4` or `activate v6` log line. This page walks you through publishing TCP 443 from a Docker provider, then reading the log to see whether the role started and whether the network accepted it. You need it only if the host has a public IPv4 address and you can open inbound TCP 443. A host behind NAT can take the role only when its router forwards the ports (see Router port mapping below).

## See how much traffic the extender relays

`urnet-tools extender status` prints a `Traffic relayed` table, one row per carrier, in human units (B, KiB, MiB, GiB, TiB):

```text
  Traffic relayed (since the provider started):
    carrier           in         out      rate in     rate out  connections
    tcp-443:    1.2 GiB    4.0 GiB    45.0 KiB/s   310.0 KiB/s  3 now, 1280 total
    udp-443:   12.0 MiB     3.0 MiB     0.0 B/s      0.0 B/s     0 now, 40 total
```

`in` is the bytes from clients and `out` is the bytes to them. The rates are measured between two samples of the counters. `top` shows the same totals in its Extender box, one row per carrier that has carried traffic, with an `ipv4` and an `ipv6` row under each carrier. `urnet-tools extender status` prints the same split. `/metrics` exports `urnet_extender_carrier_bytes_total{carrier,direction,family}` and `urnet_extender_carrier_connections{carrier,family}`, with `family` `v4` or `v6`.

These are the bytes this extender relayed. What the network credits depends on the contracts it counts, so these figures measure relayed traffic and are not a statement of earnings. The table above counts since the provider started.

The provider also saves what each carrier relayed over its lifetime, in `extender_bytes_tally.json` in its state directory. The file holds in and out bytes per carrier, with an IPv4 and an IPv6 split, and the count continues across restarts and updates. It also holds the lifetime bytes of each extender service. The Bytes page of `urnet-tools top` shows the lifetime totals, one row per port. Press `e` on that page to switch between the lifetime count and the count since the provider started. A counter that restarts counts on its own, so it does not hide the growth of the others. If the file cannot be read as JSON, the provider moves it aside to `extender_bytes_tally.json.corrupt` and starts a new tally.

### Everything the extender moves

The `Traffic relayed` table leaves out the extender's own work, such as gossip and the directory feed. A second table counts all of it:

```text
  All extender traffic (client side plus the connections the extender opens):
                            received       sent
    relayed:                 3.0 MiB    3.0 MiB
    extender services:      12.0 MiB    4.0 MiB
      gossip:               11.0 MiB    4.0 MiB
      handshakes, other:     1.0 MiB        0 B
    total:                  15.0 MiB    7.0 MiB
    lifetime total:          3.0 GiB    5.0 GiB
    The lifetime total counts since 2026-09-21.
```

- `relayed` is client traffic. It counts both sides, from the client and to the platform, so it is about twice the `Traffic relayed` table.
- `extender services` is everything else: gossip, feed, probes, the site served to visitors, name lookups, handshakes and refused connections. These bytes belong to no contract. The gossip node's own outbound dials, to the operator and to other extenders, are in `gossip` under carrier `outbound`.
- `total` is the sum of the two. It leaves out TCP, UDP and IP headers and the encryption layer under WebRTC, so an interface counter shows more.

`top` shows `relayed`, `services` and `total` in its Extender box and on the Bytes page. `/metrics` exports `urnet_extender_service_bytes_total{service,carrier,direction}` and `urnet_extender_all_bytes_total{direction}` (see [Monitoring](Monitoring)), with `direction="in"` and `"out"` as on the relayed carrier series.

## Before you start

- The extender role needs inbound TCP 443. That port needs privilege on Linux, FreeBSD, and macOS, and an inbound firewall rule on Windows.
- A normal install stays unprivileged at user level. On supported hosts, run `urnet-tools extender setup` to inspect binding privilege and firewall access; it can safely be re-run after an update or binary swap to repair dropped capabilities. On FreeBSD, extender setup is untested this release and prints manual commands only; it does not elevate or change the host. Regular providing is unaffected. Run `urnet-tools extender about` for a short description of the role and its ports. On Linux, a non-root provider gets TCP 443 through a sysctl drop-in or a file capability on the binary. On a systemd host with sudo, the interactive installer also offers a system service that grants `cap_net_bind_service` at every start, so an update keeps it. Setup asks which one to use; see [Choose a route for TCP 443](#choose-a-route-for-tcp-443-on-linux).
- A host with a public IPv4 address where you control inbound TCP 443, both in the host firewall and in any router or cloud security group in front of it.
- A free TCP 443 on that host. If another process holds it, the role stays off while the provider keeps providing without listening.
- A provider with direct operation enabled. Only the direct slot can hold the extender role. It can run alongside proxy slots.
- A first-run auth code from [ur.io](https://ur.io), or a volume that already holds a signed-in provider.
- Docker containers are not automated by `extender setup`. For bridge networking, publish `-p 443:443 -p 443:443/udp -p 4053:4053/udp` and allow the ports in the host firewall. A non-root process may need `--cap-add=NET_BIND_SERVICE` to bind TCP 443. UDP 53 is optional and user-managed; setup does not open it. If you want to expose it and the host port is free, publish `-p 53:53/udp` and manage its firewall rule yourself. The DNS ports answer public DNS queries, so expose them deliberately.
- For Compose IPv6, enable IPv6 on the Compose network and configure routing and port publishing. Changing only Docker's default bridge does not configure a Compose-created network. Check reachability from outside.

On Linux, `urnet-tools extender setup --route=sysctl --udp53` offers the lower bind threshold for UDP 53. The plan shows the current value, persistent drop-in and recovery commands. Confirm by typing `yes` or use `--yes` for non-interactive setup. Any local user can bind ports 53 to 1023. Use `--dry-run` to inspect the plan. Manage the UDP 53 firewall rule separately. FreeBSD and other platforms do not support this flag.

## Prepare the host with `urnet-tools extender setup`

```sh
urnet-tools extender setup
urnet-tools extender setup --dry-run
urnet-tools extender setup --yes
urnet-tools extender setup --route=sysctl
```

`urnet-tools extender setup` inspects the host and proposes only the missing privilege and firewall steps:

1. **Port 443 occupancy.** On hosts where setup runs checks, it checks whether another process already holds TCP 443 and stops if one does. macOS `lsof` inspection matches the exact local port. The FreeBSD port checker uses `sockstat`, but print-only FreeBSD setup returns before running it.
2. **Low-port bind privilege.** On Linux, setup picks the route first, then checks whether that route is already in place. A root provider needs no route. For the capability route, it checks the installed provider binary's capabilities and the process capability bounding set (`/proc/self/status` `CapBnd`). When needed, it plans a `setcap` command that preserves existing file capabilities. It refuses an unsafe or unreadable capability set and does not set capabilities on a symlink or non-regular file. For the sysctl route, it plans a drop-in file and `sysctl --system`.
3. **Host firewall rules.** Inspects the active local firewall for inbound TCP 443 (required TLS carrier), UDP 443 (optional QUIC carrier) and UDP 4053 (optional DNS carrier). When `ufw` is active and ports are not reported open, setup plans all three allow commands (`ufw allow 443/tcp`, `ufw allow 443/udp`, and `ufw allow 4053/udp`); only `firewalld` filters per rule, planning only the missing runtime and permanent rules. For `iptables`/`ip6tables` and `nftables`, setup only checks whether the service is active; setup neither inspects nor applies anything for them, printing suggested rules for manual configuration. Windows Firewall rules are added if missing, and FreeBSD setup prints manual instructions only. UDP 53 is optional. Setup does not add a firewall rule for it.
4. **Confirmation gate.** Prints the platform and firewall commands under `Commands to run:`, then asks `Execute these commands? [y/N]: ` before changing anything. Use `-y`/`--yes` or `-f`/`--force` to approve non-interactively; elevation alone is not approval. With `--udp53`, only `-y`/`--yes` bypasses the confirmation prompt. `-n`/`--dry-run` prints the plan without applying it. You can also select a target provider. If setup needs root, it re-runs itself under `sudo` bound to the one provider it inspected (the unique `--unit` or `--state-dir`). The root run refuses to continue when it resolves a different provider, and the sudo command that setup prints carries the same identity. When setup cannot name one provider uniquely, it stops and prints the `providers --all` command to run before you choose an explicit target. Setup recomputes the plan after confirmation and refuses it if it changed. An unverified firewalld plan is rejected before changes. Firewalld rules are added separately to runtime and permanent configuration, without a reload.
5. **Bind verification.** On Linux, after capability checks, runs `<provider-binary> --extender-bind-probe` as the provider's user (`sudo -n -u <user>`) when TCP 443 is free to confirm a live low-port bind. When the running provider already holds TCP 443 or the probe cannot run without a password prompt, `setup` states plainly that the live TCP 443 bind was not tested.

Docker containers are not modified by `extender setup`; publish the ports on `docker run` or use `--network host` as shown below, and allow the ports in the host firewall.

### Choose a route for TCP 443 on Linux

A non-root provider cannot bind TCP 443 by default. Setup offers two routes and a skip. An interactive terminal gets a menu. Without a terminal, even with `--yes`, setup stops unless you pass `--route=sysctl`, `--route=capability` or `--route=skip`. A host with only root providers needs none of this.

- **sysctl** sets `net.ipv4.ip_unprivileged_port_start=443` in `/etc/sysctl.d/99-urnetwork-extender.conf` and applies it with `sysctl --system`. It survives binary updates and keeps the provider's process image readable, so the updater can verify it. The setting covers the whole host: any local user can then bind ports 443 and above. Other process restrictions can still make an image unreadable. Use it on single-purpose hosts.
- **capability** runs `setcap cap_net_bind_service=+ep` on the provider binary. It is limited to that binary. A binary swap drops it unless it is restored, and it makes the running process non-dumpable, so an unprivileged updater cannot read its image.
- **skip** changes nothing about port binding. Setup still handles the firewall.

For the sysctl route, setup prints a notice and a recovery command before it changes anything:

- If `/etc/sysctl.d/99-urnetwork-extender.conf` already exists, setup copies it with its mode to `/etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork`. The name has no `.conf` ending on purpose, so sysctl never loads it. If the copy fails, setup stops before it writes anything. If the backup name already exists, setup stops and asks you to look at it.
- Recovery restores that backup with `sudo mv`, or removes the drop-in when setup created it. It then sets the live value back with `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=<prior value>`. When the prior value is unknown, it prints `sysctl net.ipv4.ip_unprivileged_port_start` and asks you to set your distribution's value, usually 1024. It never guesses.
- A live value of 443 or lower counts as configured only when a sysctl file keeps it after a reboot. Setup reads the files as systemd does: `/etc/sysctl.d`, `/run/sysctl.d`, `/usr/local/lib/sysctl.d`, `/usr/lib/sysctl.d` and `/lib/sysctl.d`, where a file name in an earlier directory hides the same name in a later one. It merges them in name order, then reads `/etc/sysctl.conf`. The last assignment wins and must be 443 or lower. A file setup cannot read, or a value it cannot parse, counts as not persisted.
- When the live value and the persisted value already match, setup leaves both alone. If the value is live but not persisted, setup offers to write the drop-in.
- If the provider binary still has a file capability, setup warns that a provider started with it stays non-dumpable and may be unreadable to the updater. It prints `sudo setcap -r <binary>`. That command removes every file capability, so setup offers the removal itself only to root on a terminal, with a separate yes, and only when the bind capability is the only one. Restart or hand off the provider afterwards; a running process does not change.

`urnet-tools extender status` prints a `Port route:` line: the sysctl route, a capability on the binary, or neither. With the sysctl route active it also repeats the warning above when the binary still has a file capability. `urnet-tools update` and its rollback skip the capability check and print no capability warning while the sysctl route is active. When the extender has published a reading on the control socket, `urnet-tools extender status` and `urnet-tools status` also print a `Carriers:` block with the cumulative served and refused request counts for each carrier (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`) and the refusal reasons, and `/metrics` exports `urnet_extender_carrier_requests_total{carrier=...,outcome=...}` and `urnet_extender_carrier_refused_total{carrier=...,stage=...}`.

## Steps

**1. Make sure the direct slot is enabled.**

If you configured proxies, keep the direct slot enabled so it can request the role. Start with direct operation enabled if the provider started with proxies and direct operation off.

The container starts the direct slot on the host connection and starts any configured proxy slots.

**2. Open TCP 443 on the host.**

Allow inbound TCP 443 in the host firewall, and forward it on the router or security group in front of the host. Optionally allow UDP 443, UDP 4053 and UDP 53 as well. The network uses them when offered, and none is required. To offer UDP 53 with Docker, also add `-p 53:53/udp` to the command in step 3.

Cloud providers block inbound ports by default. Add an inbound rule for these ports in the Oracle security list, the GCP VPC firewall rules, the AWS security group or the Azure network security group.

Expected result: the rules are saved. You test them from outside in step 4, once the provider is listening.

**3. Publish the carrier ports when you start the container.**

```sh
docker run -d \
  --name=urnetwork \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -p 443:443 \
  -p 443:443/udp \
  -p 4053:4053/udp \
  -e URNETWORK_AUTH_CODE=YOUR_AUTH_CODE_HERE \
  -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/sn:latest
```

The auth code is single-use and is only consumed on first run, when the volume is empty. The registration setting in this example authorizes a new identity. Keep the volume: it holds the provider identity as well as the sign-in. If an existing identity is missing, restore its volume instead of authorizing a replacement (see [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment)).

Expected result: `docker ps` shows the container running with `443/tcp` and `4053/udp` published.

**4. Find the listen lines in the log.**

```sh
docker logs urnetwork 2>&1 | grep '\[extender\]'
```

Expected result: one line per carrier that bound, for example (the log may prefix each with a timestamp):

```text
[extender] bound transport=tcp port=443 carrier=tcp
[extender] bound transport=udp port=443 carrier=quic
[extender] bound transport=udp port=4053 carrier=dns
```

The miner also tries UDP 53 for the DNS carrier. A `port=53` line appears when that port binds.

`urnet-tools extender status` and `urnet-tools top` always show a `dns 53` line, so you can tell why UDP 53 is not serving:

| Shown | Meaning |
|---|---|
| `bound` | UDP 53 is open. |
| `not bound (address already in use)` | Another service holds UDP 53. |
| `not bound (permission denied)` | The provider may not bind a port below 1024. |
| `not bound (bind failed, cause unknown)` | The bind failed for another reason. The provider log has the error. |
| `not requested` | `URNETWORK_EXTENDER_DNS53=off` or `URNETWORK_EXTENDER_UDP53=off` turned UDP 53 off. A saved `extender-udp53 on` beats both. |
| `disabled by setting` | `extender-udp53 off` turned it off. |

Providers that predate this show `not reported` in `top` when UDP 53 is not bound.

A carrier that failed to bind logs `[extender] bind failed transport=<tcp or udp> port=<port> carrier=<carrier> error=<reason>` instead. A failed UDP carrier leaves only that carrier down. If the TCP carrier fails, the role stays off while the provider keeps providing.

Then, from a machine on a different network, check that the port answers:

```sh
nc -vz YOUR_PUBLIC_IP 443
```

Expected result: `succeeded` or `open`. A timeout means the firewall or router rule from step 2 is not in place.

**5. Read the activation result.**

Run the same grep a few minutes later. The network dials your public address on the TCP carrier, checks the challenge signature, and performs a `GET /hello` through it. A refusal is logged with the network's own reason:

```text
[extender] activate v4 refused carriers=tcp api=... error=<the network's reason>
🌉⛔ [extender] IPv4 activation try 3 failed after 12.4s: <the network's reason>
[extender] activation refused; next attempt in 10m
```

A post that never got an answer is logged as `[extender] activate v4 failed carriers=tcp api=... error=...`. The error lists the cause of each attempt, for example a dial or DNS error.

When the network accepts an address family, the log shows it once:

```text
🌉✅ [extender] IPv4 is now activated on try 1. The platform can reach this host over IPv4.
```

Expected result: the latest IPv4 activation result is `is now activated`, or `urnet-tools extender status` shows IPv4 activated. An earlier `refused` line can remain in the log after a successful retry. If the latest result is a refusal, the reason names the test that failed; the usual cause is that the network could not reach TCP 443 on your public address, so recheck step 2 from outside your network. A failure that never reached the network reads differently: `[extender] activation failed without a refusal ...` costs no hold and usually means the path to the network is flaky, not that the port is closed. Every extender line and what it means is listed in the [log message reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference).

**6. If the log says the launch was held, wait it out.**

```text
[extender] activation held: 5 of 5 posts in the last hour, next in 12m
```

The provider limits how often it asks the network to activate: five activation posts per hour per account, and after a refusal it waits 10 minutes, doubling on each further refusal up to one hour. During a hold the provider keeps providing; it just does not listen or activate.

Expected result: the role comes back on its own when the time shown has passed, without a restart.

## Docker

The run examples in [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment) publish no ports, so the extender is unreachable from outside until you publish TCP 443 or use host networking. A `[extender] bound ...` line proves only that the process bound the port inside the container. The `is now activated` line proves the network can reach it.

### Check the host first

Before you configure Docker for IPv6, verify that the host itself has working IPv6:

```sh
ip -6 addr show scope global
ip -6 route show default
curl -6 -fsS https://api.bringyour.com/hello
```

- `ip -6 addr show scope global` must show at least one global `inet6` address, not only `fe80::` link-local.
- `ip -6 route show default` must print a default route.
- `curl -6 -fsS https://api.bringyour.com/hello` must answer.

If any of these fail, fix the host's IPv6 networking first. Docker cannot route IPv6 out when the host has no IPv6 route.

### Three ways to run the container

**1. Host networking (simplest, IPv4 and IPv6).** The container uses the host's addresses and ports directly, with no Docker NAT or port mapping.

```sh
docker run -d --name=urnetwork --pull=always --restart=unless-stopped \
  --network host --cap-add=NET_ADMIN --cap-add=NET_RAW \
  -e AUTH=authcode -e URNETWORK_AUTH_CODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/sn:latest
```

Compose form:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/sn:latest
    restart: unless-stopped
    network_mode: host
    cap_add: [NET_ADMIN, NET_RAW]
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
volumes:
  urnetwork_data:
```

**2. Published ports on the default bridge.** Without IPv6 enabled in the daemon config, the default Docker bridge has no IPv6 and only IPv4 activates. To enable IPv6 on the default bridge, edit `/etc/docker/daemon.json` and restart Docker:

```json
{
  "ipv6": true,
  "fixed-cidr-v6": "fd00:d0c:1::/64"
}
```

`fd00:d0c:1::/64` is an example of a private (ULA) subnet. A routed prefix of your own also works. In current Docker Engine (27 and later), `ip6tables` is enabled by default and `"experimental": true` is no longer needed. Restart Docker after saving:

```sh
sudo systemctl restart docker
```

Then run the container with published ports:

```sh
docker run -d --name=urnetwork --pull=always --restart=unless-stopped \
  --cap-add=NET_ADMIN --cap-add=NET_RAW --sysctl net.ipv4.ip_forward=1 \
  -p 443:443 -p 443:443/udp -p 4053:4053/udp \
  -e AUTH=authcode -e URNETWORK_AUTH_CODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/sn:latest
```

Compose form. Compose normally creates its own network, which the daemon setting above does not change, so this example sets `network_mode: bridge` to use the default bridge. It gets IPv4 and IPv6, or IPv4 only if daemon IPv6 is off:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/sn:latest
    restart: unless-stopped
    network_mode: bridge
    cap_add: [NET_ADMIN, NET_RAW]
    sysctls:
      net.ipv4.ip_forward: "1"
    ports:
      - "443:443"
      - "443:443/udp"
      - "4053:4053/udp"
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
volumes:
  urnetwork_data:
```

**3. User-defined IPv6 network.** You can enable IPv6 on a custom bridge network without changing `/etc/docker/daemon.json`. Create the network with `--ipv6`. Docker then picks a private `/64` subnet, or you can pass your own with `--subnet`:

```sh
docker network create --ipv6 urnet-v6
docker run -d --name=urnetwork --pull=always --restart=unless-stopped \
  --network urnet-v6 --cap-add=NET_ADMIN --cap-add=NET_RAW --sysctl net.ipv4.ip_forward=1 \
  -p 443:443 -p 443:443/udp -p 4053:4053/udp \
  -e AUTH=authcode -e URNETWORK_AUTH_CODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/sn:latest
```

Compose form with `enable_ipv6: true`:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/sn:latest
    restart: unless-stopped
    networks:
      - urnet-v6
    cap_add: [NET_ADMIN, NET_RAW]
    sysctls:
      net.ipv4.ip_forward: "1"
    ports:
      - "443:443"
      - "443:443/udp"
      - "4053:4053/udp"
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
networks:
  urnet-v6:
    enable_ipv6: true
volumes:
  urnetwork_data:
```

### Check IPv6 inside the container and in the logs

The image includes `ip` and `curl`. Check that the container has a non-link-local IPv6 address, a default IPv6 route, and can reach the platform over IPv6:

```sh
docker exec urnetwork ip -6 addr show
docker exec urnetwork ip -6 route show default
docker exec urnetwork curl -6 -fsS https://api.bringyour.com/hello
```

Then check the extender lines with `docker logs urnetwork | grep 🌉`. With `URNETWORK_RAMLOGS=1` the long-running provider writes to `/dev/shm/urnetwork.log` inside the container instead, so read that file with `docker exec`. Look for these lines from the [log message reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference):

- Carrier bound:
  `🌉 [extender] bound transport=tcp port=443 carrier=tcp`
- IPv6 activation succeeded:
  `🌉✅ [extender] IPv6 is now activated on try 1. The platform can reach this host over IPv6.`
- IPv6 activation failed:
  `🌉❌ [extender] IPv6 activation try 1 failed after 1.1s: <reason>`
  `🌉❌ [extender] IPv6 failed for the first time. Check that inbound TCP 443 reaches this host and that it has a public IPv6 address.`
- While a family is not activated, a summary repeats about every five minutes:
  `🌉 [extender] IPv4 ✅ IPv6 ❌  IPv6 not activated: 3 tries, 0 worked, 3 failed; next try in 10m at 17:23 UTC; last failure 2m ago: <reason>`

### Firewall and common failure causes

- **Host firewall and cloud security groups.** Docker's `ip6tables` rules handle container NAT and port forwarding, not your cloud security group or host firewall input policy. Allow inbound TCP 443 (and optionally UDP 443 and UDP 4053) from `::/0` on the host firewall and in any cloud firewall panel.
- **No IPv6 on the container interface.** `ip -6 addr show` inside the container shows only `::1` and `fe80::`. Check that `--network host`, the `daemon.json` IPv6 settings (after restarting Docker), or `--network urnet-v6` (`enable_ipv6: true` in Compose) is active.
- **No default IPv6 route or host IPv6 broken.** `curl -6 -fsS https://api.bringyour.com/hello` fails inside the container. Test the same command on the host first.
- **`ip6tables` disabled or module missing.** If `ip6tables: false` is set in `/etc/docker/daemon.json`, Docker does not add IPv6 port-mapping or NAT rules. On hosts using legacy `iptables`, ensure the `ip6_tables` kernel module is loaded.

In every case:

- The auth code is single-use. Keep `/root/.urnetwork` on a persistent volume: after the first start the saved login is used (`-e AUTH=authcode` with no code works), and the volume also keeps the extender identity and listing.
- The extender role is on by default and needs no environment variable. Turn it off or on with `docker exec urnetwork urnet-tools extender off` or `... on`, and read it with `... extender status`. `urnet-tools extender setup` configures a host install, not a container.
- The port also has to be open on the host's firewall and forwarded by whatever sits in front of the host.

## Router port mapping

The miner asks the router to forward the extender's ports to this device. It uses UPnP, NAT-PMP or PCP and asks for TCP 443, UDP 443 and UDP 4053, so a miner behind a home router can take the role when the router agrees. This is on by default. A device with a public IPv4 address maps nothing.

`provider status` and `provider doctor` show a `Port mapping` row. These are the states it reports:

| Row says | Meaning |
| :--- | :--- |
| `on, waiting for the extender` | The mapping is on and the extender has not reported yet. |
| `not needed: this device has a public IPv4 address` | There is nothing to map. |
| `asking the router` | The request is under way. |
| `the router forwards TCP 443, UDP 443, UDP 4053 (<method>)` | The router opened the ports. A port the router gave under another external number reads `TCP <external> to <internal>`. |
| `the router didn't open the extender's ports: <reason>` | The router refused or did not answer. This is a warning, and the miner keeps providing. |
| `off (URNETWORK_PORT_MAPPING=0 or --no-port-mapping)` | The mapping is off. |

Set `URNETWORK_PORT_MAPPING=0` (`false`, `off` and `no` also work) to turn it off for a run and for the service the miner installs. Pass `provide --no-port-mapping` to turn it off for one run. The flag also reaches the operator children of `provide --all-operators`.

## Where the extender will not forward

A client names the destination, and the name resolves on this host. Before any forward socket connects, the role judges the resolved address. A destination that is not public unicast, or that is one of this host's own addresses as the rule defines them, is refused with `refused by the provider security policy: <reason>`. The same rule covers the stream forward and the datagram relay. This stops a client from using the extender to reach the provider's own services or non-public addresses, and it needs no setting.

The reasons are `not-public` and `provider-local`. Before the first interface read succeeds, a public destination that is not anycast and not published is allowed, because the host's own addresses are not known yet. A `provider-local` refusal drops the dial and is not reported as abuse. See [Egress Security Policy](https://github.com/full-bars/sn/wiki/Egress-Security-Policy).

## If the role does not come up after a restart

TCP 443 is the one port the role cannot do without. While it cannot bind, the role is fully off: no UDP carrier, no node, no activation.

After a restart another process may still hold that port for a moment. The miner retries quickly at first, seconds apart, and then every three minutes, so the role comes back on its own once the port is free. A hot-swap can race the old process releasing the port, so recovery may wait for a retry. Restarting again before it settles only adds another wait: restart once and leave it.

If Docker RAM logs are enabled, the log follower may replay retained lines after a trim. Treat repeated lines as possible replays, not necessarily new events.

## Does it earn?

A contract that comes through an extender counts the extender as one of its hops, and each hop is credited 1/n of the contract's usage, so the bytes an extender relays can earn it a share. The network operator announced an extender pool for SN25 that starts with epoch 9, around 2026-12-04 (earlier notices said epoch 8), and an extender in that pool can earn alpha. Read the [extender pool notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-12-extender-pool.md), the [December 1 correction](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md) and the summary in [Bittensor Operations](https://github.com/full-bars/sn/wiki/Bittensor-Operations) before you rely on it, because the operator sets the rules and can change them. This release adds no support for the pool.

## What this does not tell you

- `[extender] bound transport=tcp port=443` means the process bound the port inside the container. It does not mean the internet can reach it. Only the network's answer tells you that: the `is now activated` line. A refused probe is retried only after the hold in step 6.
- The `is now activated` line appears once, when the network accepts an address family. Renewals do not print it again, so a quiet log after that line is normal.
- An accepted activation does not mean clients will use you. The network publishes your address and clients choose among the addresses it lists.
- UDP 443, UDP 4053 and UDP 53 do not gate activation. A host with TCP 443 and no UDP is accepted; a host with both UDP ports and no TCP 443 is accepted over the webrtc carrier when it is available.
- A host without inbound TCP 443 can still run the role behind NAT over the peer-to-peer webrtc carrier, which is on by default (`URNETWORK_EXTENDER_WEBRTC=off` turns it off). Behind a router, the miner also asks the router to forward the port (see Router port mapping).

## Carrier switches and private extenders

Each extender carrier can be turned off on its own with `urnet-tools set extender-tcp443 off` or `extender-udp443`, `extender-udp4053` and `extender-udp53`. The startup defaults come from `URNETWORK_EXTENDER_TCP443`, `URNETWORK_EXTENDER_UDP443`, `URNETWORK_EXTENDER_UDP4053` and `URNETWORK_EXTENDER_UDP53`; a saved control setting overrides its environment variable. Clearing a setting returns the carrier to its environment default. With every socket carrier off the role still waits for the peer-to-peer webrtc carrier, which binds no port and is on by default; `URNETWORK_EXTENDER_WEBRTC=off` turns it off. `urnet-tools extender status` shows `tcp 443 disabled by setting` and `webrtc active` when it offers the host.

An operator can make the extender private: `urnet-tools extender secrets set` reads one secret per line from stdin or `--from-file` and saves them in the provider state directory. A private extender refuses every request without a matching shared-secret signature. It also skips public activation, public discovery and gossip, the feed service and the WebRTC answerer, so nothing public is posted and the host is not listed in the public directory. `urnet-tools extender private set <address>` points the provider's direct slot at a private extender and reads the shared secret from stdin. The address is an IP address, not a host name. Restart the provider after `secrets set`, `secrets clear`, `private set` or `private clear`: the running extender and direct slot keep their old settings until the provider restarts. `clear` returns to an open extender or normal discovery. Secret values never appear in logs, argv, status or metrics.

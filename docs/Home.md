# Welcome to the SN Provider Documentation

This documentation covers the provider and its tools in the [full-bars/sn](https://github.com/full-bars/sn) repository, a fork of `urfoundation/sn` (the UR Subnet, Bittensor SN25).

The provider serves dual-stack IPv4 and IPv6 traffic, uses HTTP/3 (QUIC) for its client connections, and is built for high-volume professional operation. You can run it as a native binary or in Docker, on Linux, macOS, or Windows.

## Documentation Index

### Getting Started
- [Installation](https://github.com/full-bars/sn/wiki/Installation) — native install on Linux, macOS, and Windows, plus the one-line installer
- [Configuration](https://github.com/full-bars/sn/wiki/Configuration) — environment variables and runtime flags
- [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment) — production Docker guide: images, env vars, upgrades
- [Advanced Deployment](https://github.com/full-bars/sn/wiki/Advanced-Deployment) — security hardening and system-level networking
- [Multi-Container Scaling](https://github.com/full-bars/sn/wiki/Multi-Container-Scaling) — multiple provider containers per host
- [urnet-docker](https://github.com/full-bars/sn/wiki/urnet-docker) — the host-side tool for managing provider containers

### Proxies
- [Adding Proxies](https://github.com/full-bars/sn/wiki/Adding-Proxies) — first proxy list, quick start
- [Proxy Management](https://github.com/full-bars/sn/wiki/Proxy-Management) — file lists, add, remove, health, traffic views
- [Proxy URL Sources](https://github.com/full-bars/sn/wiki/Proxy-URL-Sources) — live proxy-list URLs with scheduled fetches
- [Proxy Hot-Reload](https://github.com/full-bars/sn/wiki/Proxy-Hot-Reload) — add and remove proxies without a restart
- [Proxy Admission Pipeline](https://github.com/full-bars/sn/wiki/Proxy-Admission-Pipeline) — probing, verification, and grading before admission

### Operating
- [urnet-tools-go](https://github.com/full-bars/sn/wiki/urnet-tools-go) — the provider-aware fleet ops tool
- [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring) — Prometheus metrics and the Grafana stack
- [Node Identity](https://github.com/full-bars/sn/wiki/Node-Identity) — why node labels are not implemented in this line
- [Egress Security Policy](https://github.com/full-bars/sn/wiki/Egress-Security-Policy) — packet inspection: CFAA reputation, DMCA BitTorrent, web standards
- [Bittensor Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start): do I need to do anything? (start here)
- [Bittensor Operations](https://github.com/full-bars/sn/wiki/Bittensor-Operations): Subnet overview and FAQ
- [Bittensor Head Tier](https://github.com/full-bars/sn/wiki/Bittensor-Head-Tier): optional and advanced
- [Bittensor Glossary](https://github.com/full-bars/sn/wiki/Bittensor-Glossary): plain meanings of the words

### Reference
- [Project Structure](https://github.com/full-bars/sn/wiki/Project-Structure) — what lives where in the repository
- [Log Message Reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference) — what provider log lines mean
- [Troubleshooting](https://github.com/full-bars/sn/wiki/Troubleshooting) — common errors and their fixes
- [CI and Release Process](https://github.com/full-bars/sn/wiki/CI-and-Release-Process) — workflows, tags, and cutting a release

## Quickstart

Minimal Docker run:

```bash
docker run -d \
  --name=urnetwork \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/your/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/sn:latest YOUR_AUTH_CODE_HERE
```

This line does not read `URNETWORK_NODE_NAME`, so the example leaves it out and no label reaches the dashboard. See [Node-Identity.md](https://github.com/full-bars/sn/wiki/Node-Identity).

The Docker image is multi-arch (linux/amd64 and linux/arm64) and is published to GitHub Container Registry as `ghcr.io/full-bars/sn`, and to Docker Hub as `3cape/sn`.

### Resource Usage Tips
- **Log management**: use `--log-driver=json-file` with `--log-opt max-size=100m` and `--log-opt max-file=3` to keep logs from filling the disk. This is recommended for long-running containers.
- **Monitoring**: turn on the built-in metrics endpoint and point the bundled Grafana stack at your providers. See [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring).

## Support

For troubleshooting input, see the [Troubleshooting](https://github.com/full-bars/sn/wiki/Troubleshooting) guide. For log line meanings, see the [Log Message Reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference).
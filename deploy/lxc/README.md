# pve-ci LXC prerequisites

Phase 1 runs the controller as one unprivileged LXC on the PVE host.

- Sizing: 2 vCPU / 2 GiB RAM / 30 GiB disk, Debian 12 or Ubuntu 24.04.
- Network: management interface on `vmbr0` with a fixed address. The test
  network lives on a separate bridge (`vmbr-ci`, `198.51.100.0/24`) with no
  uplink; a dual-homed gateway CT provides DHCP/DNS/NAT with a default-deny
  forward policy. The CI VMs must not reach the office LAN.
- Host access: install `deploy/pve-host/pve-ci-host` to
  `/usr/local/sbin/pve-ci-host`, `deploy/pve-host/sudoers.pve-ci` to
  `/etc/sudoers.d/pve-ci` (0440 root:root), and the controller public key to
  `~pve-ci/.ssh/authorized_keys` with `command=...,restrict,from=<LXC addr>`.
  Edit the constants at the top of the wrapper (template VMID, storage names,
  mirror root, CI network) to match the deployment.
- State: `/var/lib/pve-ci` on the LXC (SQLite + archives). Back up by copying
  the DB after stopping the service, or with the hot-backup helper.
- Verification: `deploy/pve-host/selftest.sh <vmid>` on the host, then a
  one-off clone/start/stop/destroy inside 900-999.

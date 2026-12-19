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
  mirror root, CI network) to match the deployment. The wrapper's
  `TEMPLATE_VMID` must equal `vmid.template` in the controller's `ci.json`:
  the host only lets read verbs touch the template VMID plus the 9xx CI pool,
  so a mismatch shows up as a rejected template read (preflight fails).
- State: `/var/lib/pve-ci` on the LXC (SQLite + archives). Use the hot-backup
  helper (`deploy/lxc/backup.sh`): every run writes a self-contained set
  `sets/<stamp>/` holding `ci.db` plus the `state/` mirror (encrypted mode: one
  `backup.tar.gz.age` with both inside). Restore DB and state from the *same*
  set - a DB-only copy loses the reap HMAC key and ledger state. Procedure:
  `deploy/lxc/install.md` section 5.
- Verification: `deploy/pve-host/selftest.sh <vmid>` on the host, then a
  one-off clone/start/stop/destroy inside 900-999.

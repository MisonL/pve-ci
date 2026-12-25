# pve-ci LXC prerequisites

Phase 1 runs the controller as one unprivileged LXC on the PVE host.

- Sizing: 2 vCPU / 2 GiB RAM / 30 GiB disk, Debian 12/13.
- Network: management interface on `vmbr0` with a fixed address. The test
  network lives on a separate bridge (`vmbr-ci`, `198.51.100.0/24`) with no
  uplink; a dual-homed gateway CT provides DHCP/DNS/NAT with a default-deny
  forward policy, a default-deny input chain (test net reaches only DHCP,
  DNS, and ICMP echo-request to the gateway's test address `198.51.100.1`),
  and `no-resolv`/`no-hosts` so test-net DNS is not relayed upstream and the
  gateway's own hostnames are not served. IPv6 is disabled on the host's
  `vmbr-ci` bridge and the gateway's test interface, so test VMs cannot reach
  the PVE host's management services over IPv6 link-local. The CI VMs must
  not reach the office LAN. Host and controller both need a static route to
  the test net via the gateway CT (`deploy/network/`).
- Host access: install `deploy/pve-host/pve-ci-host` to
  `/usr/local/sbin/pve-ci-host`, `deploy/pve-host/sudoers.pve-ci` to
  `/etc/sudoers.d/pve-ci` (0440 root:root), and the controller public key to
  `~pve-ci/.ssh/authorized_keys` with `command=...,restrict,from=<LXC addr>`.
  Edit the constants at the top of the wrapper (template VMID, storage names,
  mirror root, CI network, CI gateway) to match the deployment. The wrapper's
  `TEMPLATE_VMID` must equal `vmid.template` in `ci.json` (local mode) /
  `default.json` (server mode): the host only lets read verbs touch the
  template VMID plus the 9xx CI pool, so a mismatch shows up as a rejected
  template read (v1 `preflight` fails; in server mode the run fails at the
  wrapper). `MIRROR_ROOT` must equal the `storage.iso` dir storage path.
- State: `/var/lib/pve-ci` on the LXC (SQLite + archives). Use the hot-backup
  helper (`deploy/lxc/backup.sh`): every run writes a self-contained set
  `sets/<stamp>/` holding `ci.db` plus the `state/` mirror (encrypted mode: one
  `backup.tar.gz.age` with both inside). Restore DB and state from the *same*
  set - a DB-only copy loses the reap HMAC key and ledger state. Procedure:
  `deploy/lxc/install.md` section 5.
- Scheduled jobs: three systemd timers, all owned by the `pve-ci` user -
  `pve-ci-backup.timer` (state sets), `pve-ci-watch.timer` (readiness + set
  freshness, alerts via `PVE_CI_ALERT_CMD`), and `pve-ci-nightly.timer`
  (a real regression run through the public CLI verbs, driven by
  `deploy/lxc/nightly.sh` + `/etc/pve-ci/nightly.env` with a runner PAT).
  For the delivery side there is `pve-ci alert-send` (from v0.1.3): it reads the
  alert JSON on stdin, takes the webhook URL only from a 0600 file, and treats a
  channel `errcode` as failure - see install.md section 4.1 for the wiring.
  The nightly job holds the single serial lane until it finishes, so enable it
  only when that is acceptable; install.md sections 4.1-4.2 cover both.
- Verification: `deploy/pve-host/selftest.sh [vmid]` as root on the host, then a
  one-off clone/start/stop/destroy inside 900-999.

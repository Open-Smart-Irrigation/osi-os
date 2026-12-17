# Can a gateway prove that database writers stopped?

Offline proposal for #717. The test uses temporary files. No gateway runs it.
The background check on every Node-RED start continues. S90 stays dormant
and automatic restore stays off.

## Shutdown can reach unmount with writers still running

Both profiles generate K90umount, K98osi-identityd and K99node-red.
The image's [inittab](../../openwrt/package/base-files/files/etc/inittab)
requests K shutdown. The pinned [procd queue](https://github.com/openwrt/procd/blob/42d3937654508b04da64969f9d764ac2ec411904/rcS.c#L145-L192)
runs sorted links in ascending order, one at a time. Each shutdown script
gets 15 seconds before cancellation. K90 runs sync and attempts unmount
before either service gets its stop request. A busy mount may survive.
That ordering exposes writers even if the integrity trial never ships.

Moving the stop links earlier would remove the inversion. It would still
let a writer finish after the stop script returned. [instance_stop](https://github.com/openwrt/procd/blob/42d3937654508b04da64969f9d764ac2ec411904/service/instance.c#L866-L881)
sends TERM and arms a timer. The [offline test](../../scripts/shutdown-marker.test.js)
holds a child after TERM, then lets it write and exit.

## Require both earlier stops and a fence

Before K90, close admission to new work and restarts. Stop identity
supervision before Node-RED. Wait for actual exits, drain all other writers
and verify storage flushes. Keep admission closed through shutdown. This
adds coordination and a bounded wait. A timeout, forced kill or failed
flush leaves the session unknown. A process snapshot cannot prevent a restart.

Account for each of these paths before connecting a caller.

- Node-RED owns flows, local APIs, scheduled irrigation, sync, migrations,
  retention, SQLite helpers and worker children.
- osi-identityd can restart Node-RED. Include procd respawn, bootstrap,
  watchdogs and operator service starts even when they never write SQL.
- Keep the Go sidecar offline. Require the same fence for any future
  writer, including workers that outlive their parent.
- First boot includes S10 defaults, 97_osi_db_seed and 98_osi_node_red_seed.
  Arm before these or treat the whole session as unknown.
- Deploy and offline deploy can seed, migrate, baseline, reconcile, change
  capabilities or restart services. Include interrupted deploy recovery.
- Include manual integrity recovery, backup and restore, legacy FK repair,
  history and outbox repair, fingerprint restamping, maintenance jobs,
  ad hoc sqlite3 sessions and scripts that replace database files.
  Existing recovery holds take precedence throughout.

## Consume clean before admitting a writer

Use a private persistent directory such as /data/osi-session outside
/data/db and all recovery holds. Verify the actual mount and ownership
before use. The absence of a clean token represents an uncertain session.
Exactly one process arms the marker per boot. It claims a private
boot-local directory by exclusive creation. A second attempt returns
unknown and unarmed before touching any persistent file.

Create and sync a persistent consuming directory before reading clean.
A leftover directory means the previous arming was interrupted. Ignore
any clean token in that case. Remove only the owned clean and next files,
sync their directory, then remove the empty consuming directory and sync
again. A cut before the first durable intent leaves no evidence. No writer
may start in that interval. A missing or malformed token
means unknown. Only after a verified drain may shutdown sync a new token,
rename it into place and sync the directory.

If arming fails, discard the answer and prohibit clean publication. An
unwritable disk can retain an old clean token across another reset. If
irrigation must proceed without durable invalidation, clean cannot safely
skip a future check. Keep the feature disconnected until that case and
every admission path have a proven solution. A failed sync makes on-disk
state uncertain even if cleanup appears to work. The model tests process
ordering and error handling. Physical power loss, storage durability,
cold SD timing and installed service links still need board evidence.

# How much can a short read-only check tell us?

This is an offline trial for #717. Only the [test](../../scripts/uncertain-boot.test.js)
invokes it. It defaults off. It cannot authorize startup, stop irrigation,
move a database, restore a backup or enable S90. The background check
still runs on every Node-RED start.

## Conditions and cost

Skip a proven clean session. On an uncertain session, require exclusive
control of the stationary source first. A copy bypasses SQLite locks.
The fixture models that condition explicitly. Never copy a running
gateway database this way. Any outstanding recovery hold takes priority.

SQLite can write shared memory even on a read-only connection. The test
copies a synthetic database and any WAL to private scratch, lets SQLite
rebuild its own WAL index and checks that every source file keeps its
name, inode and bytes. A rollback journal makes the trial inconclusive.
The extra space and I/O could make copying impractical on an SD card.

The test gives copying and scanning one five-second budget. It records
the outcome and elapsed milliseconds even on a skip or failure. It
kills a blocked copy at a shorter test deadline. A timeout, lock or I/O
failure provides no verdict. A kernel storage stall can delay process
exit beyond the deadline. These are host experiments. Do not put this
wait in the irrigation startup path.

## Limits and next decision

The trial runs quick_check(1) and counts three core tables, using the
background check's result classifier. A damaged page can fail the check.
In synthetic tests a mismatched index and an orphaned reference both
passed. integrity_check found the index fault and foreign_key_check
found the orphan. A healthy result says nothing about data freshness.

Reserve those two deeper checks for an offline investigation on a
verified snapshot. Give them a separate shared deadline and cap the
reported rows. An incomplete scan stays inconclusive. No automatic
escalation runs on boot. Before considering a caller, prove the writer
fence and marker durability, measure cold SD performance and power cuts
on disposable media, and decide whether any delay is acceptable.

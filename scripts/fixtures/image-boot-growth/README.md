# Fstools formatting fixture

`common.c` is `libfstools/common.c` of fstools revision `16718b6e`, unchanged.
`openwrt/package/system/fstools/Makefile` pins that revision, and the source
archive matched its `PKG_MIRROR_HASH`. The licence line at the top is the
file's own (GPL-2.0-or-later).

The policy test compiles the formatting functions with fake I/O. No patch is
applied. It gives them the kernel command line of each full image and checks
that a blank overlay becomes ext4; without the setting a card-sized overlay
has to become F2FS. It also checks that an existing ext4 or F2FS filesystem
is left alone. It does not call a real formatter.

`overlay-lifecycle.c` preserves the cleanup functions (`handle_rmdir`,
`foreachdir`, `overlay_delete`), state functions (`fs_state_get`,
`fs_state_set`) and state enum of the earlier pin `408c2cc4`. The functions are
the same in `16718b6e`; the enum has moved to `libfstools.h` there. Only headers
needed by the isolated harness are supplied. The test's preinit driver uses
the UNKNOWN/PENDING/READY branch from `mount_overlay`; the S95 fixture uses
the existing ext4/F2FS `done` transition. Cleanup operates on disposable
upper directories containing markers, whiteout canaries and synthetic data.

The image fixture compiles the actual packaged `osi-rootfs-flush` helper.
It runs S07 before initialization, retains the native descriptor across S95,
and stops the monitor before each simulated power cycle. The volatile socket
uses a short temporary path to stay within Unix socket path limits.

`writeback-fuse.c` is a disposable kernel writeback-cache filesystem for the
separate writeback regression. Its writeback callback returns EIO after a
successful cached write. The test runs the actual packaged helper and S96,
including a successful bare BusyBox sync before the checked flush. FUSE is
required in CI; the test does not skip or substitute a shell error stub.

The same FUSE fixture supports the journal probe's create/write/fsync/unlink
and directory-fsync calls. Its third mode simulates an already-aborted
journal: cached data writes succeed without a kernel writeback error, then
probe creation returns EROFS. This mode is a filesystem stub, not an injected
ext4/JBD2 commit-record fault. The packaged helper and S96 still run unchanged.
The test also disables only the journal probe in a second compiled helper
and demonstrates that it permits the erroneous reboot with two successful
syncfs calls. Additional stub modes fail probe write, file fsync, unlink and
directory fsync; each must retain both intents and latch the failure.

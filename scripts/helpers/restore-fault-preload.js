'use strict';
// #872 test helper, loaded with `node -r` into a migrate-cli.js or
// reconcile-ledger-numbering.js child so the CLI's own exit code and output
// are tested. OSI_TEST_RESTORE_FAULT is JSON { db, kind }:
//   writer  - just before the restore inspects <db>-wal, bytes are written to
//             it, as a writer that is still running would (SQLite itself
//             removes a stray log beside a stopped database, so a fixture
//             cannot plant one earlier);
//   publish - renaming anything onto <db> fails with EIO, after the restore
//             has started to change the database family.
// Only disposable test fixtures are named here; without the variable this
// file does nothing.
const fs = require('node:fs');
const path = require('node:path');
const { WRITER_BYTES } = require('./restore-fault-fixture');

const spec = process.env.OSI_TEST_RESTORE_FAULT ? JSON.parse(process.env.OSI_TEST_RESTORE_FAULT) : null;

if (spec && spec.kind === 'writer') {
  const wal = `${spec.db}-wal`;
  const realLstat = fs.lstatSync;
  let wrote = false;
  fs.lstatSync = function (target, ...rest) {
    if (!wrote && path.resolve(String(target)) === wal) {
      wrote = true;
      fs.writeFileSync(wal, WRITER_BYTES);
    }
    return realLstat.call(this, target, ...rest);
  };
} else if (spec && spec.kind === 'publish') {
  const realRename = fs.renameSync;
  fs.renameSync = function (from, to) {
    if (path.resolve(String(to)) === spec.db) {
      const error = new Error(`EIO: i/o error, rename '${from}' -> '${to}'`);
      Object.assign(error, { code: 'EIO', errno: -5, syscall: 'rename' });
      throw error;
    }
    return realRename.call(this, from, to);
  };
} else if (spec) {
  throw new Error(`restore-fault-preload: unknown kind ${spec.kind}`);
}

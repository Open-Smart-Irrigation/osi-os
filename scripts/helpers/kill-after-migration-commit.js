'use strict';

// Preload for scripts/migrate-cli.js in tests (node -r). SIGKILLs the process
// right after the K-th migration's COMMIT returns (KILL_AFTER_COMMIT=K),
// before its postflight and its fingerprint stamp; or right after the K-th
// fingerprint stamp (KILL_AFTER_STAMP=K), before the next migration begins.
// With KILL_DB_PATH set, a script counts only when sqlite3's arguments include
// exactly that database path, so a reference chain the same process builds in
// scratch (the drift preflight's grace path) never takes the cut. Unset, every
// database counts, as before.
const childProcess = require('node:child_process');

const afterCommit = Number(process.env.KILL_AFTER_COMMIT || 0);
const afterStamp = Number(process.env.KILL_AFTER_STAMP || 0);
const onlyDb = process.env.KILL_DB_PATH || '';
const real = childProcess.execFileSync;
let commits = 0;
let stamps = 0;
childProcess.execFileSync = function execFileSync(file, args, options) {
  const out = real.apply(this, arguments);
  const input = options && typeof options.input === 'string' ? options.input : '';
  const counted = !onlyDb || (Array.isArray(args) && args.includes(onlyDb));
  if (file === 'sqlite3' && counted && /COMMIT;\s*$/.test(input)) {
    if (/INSERT OR REPLACE INTO schema_migrations/.test(input) && ++commits === afterCommit) process.kill(process.pid, 'SIGKILL');
    if (/DELETE FROM schema_object_fingerprints/.test(input) && ++stamps === afterStamp) process.kill(process.pid, 'SIGKILL');
  }
  return out;
};

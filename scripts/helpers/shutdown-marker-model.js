'use strict';

// Offline test fixture. The caller supplies private persistent and boot-local roots.
const fs = require('node:fs');
const path = require('node:path');

// A clean token is consumed before admission. Its absence means unknown.
// A failed directory sync must never grant admission, even after unlink.
function syncDir(root) {
  const fd = fs.openSync(root, 'r');
  try { fs.fsyncSync(fd); } finally { fs.closeSync(fd); }
}

function arm(root, run, sync = syncDir) {
  const token = path.join(root, 'clean');
  try {
    // A boot-local claim survives the caller, but disappears at reboot.
    fs.mkdirSync(path.join(run, 'arming'));
    const intent = path.join(root, 'consuming');
    let interrupted = false;
    try {
      fs.mkdirSync(intent);
    } catch (error) {
      if (error.code !== 'EEXIST' || !fs.lstatSync(intent).isDirectory()) throw error;
      interrupted = true;
    }
    sync(root);
    let prior = 'unknown';
    try {
      if (!interrupted && fs.lstatSync(token).isFile() && fs.readFileSync(token, 'utf8') === 'clean\n') prior = 'clean';
      fs.unlinkSync(token);
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    // Only a completed rename publishes a token. Discard an interrupted write.
    fs.rmSync(path.join(root, 'next'), { force: true });
    // Keep the intent until removal of the old token is durable.
    sync(root);
    fs.rmdirSync(intent);
    sync(root);
    return { prior, armed: true };
  } catch (error) {
    return { prior: 'unknown', armed: false, error: error.code };
  }
}

function finish(root, session, fence, sync = syncDir) {
  if (!session.armed || !fence.closed || !fence.exited || !fence.flushed) return 'unknown';
  const token = path.join(root, 'clean');
  const stage = path.join(root, 'next');
  let published = false;
  try {
    fs.writeFileSync(stage, 'clean\n', { flush: true, flag: 'wx' });
    fs.renameSync(stage, token);
    published = true;
    sync(root);
    return 'clean';
  } catch (error) {
    try { fs.rmSync(published ? token : stage, { force: true }); } catch (cleanup) {
      process.emitWarning('Marker cleanup failed: ' + cleanup.code);
    }
    return 'unknown';
  }
}

module.exports = { arm, finish };

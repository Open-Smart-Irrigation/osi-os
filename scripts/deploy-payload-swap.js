#!/usr/bin/env node
'use strict';

const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');

function payloadsRoot(root) {
  return path.join(root, 'payloads');
}

function payloadDir(root, stamp) {
  return path.join(payloadsRoot(root), stamp);
}

function flowsLink(root) {
  return path.join(root, 'flows.json');
}

function guiLink(guiRoot) {
  return path.resolve(guiRoot);
}

function guiPayloadDir(root, stamp) {
  return path.join(payloadDir(root, stamp), 'gui');
}

function compatibilityPath(root, stamp) {
  return path.join(payloadDir(root, stamp), 'compatibility.json');
}

function legacyCapturePath(root) {
  return path.join(payloadsRoot(root), '.legacy-capture.json');
}

// Issue S-1 (v0.8.2 review): one link switches every payload entry.
// payloads/active is a link to payloads/<stamp>; flows.json, the GUI and each
// helper-module link point through it (payloads/active/flows.json, ...) and
// stay put once converted. flipTo() switches a payload by renaming one new
// link over payloads/active, so a kill at any instant leaves the complete
// old payload or the complete new one. listStamps() and every stamp check
// here skip the name. It sorts after every timestamp stamp on purpose: the
// prune of an older deploy.sh keeps the newest names, so a downgrade cannot
// remove the link the module links lead through. The first version of this
// layout named it payloads/active; flipTo() converts a gateway that has it.
const ACTIVE = 'active';
const LEGACY_ACTIVE = '.active';

function activeLink(root) {
  return path.join(payloadsRoot(root), ACTIVE);
}

function legacyActiveLink(root) {
  return path.join(payloadsRoot(root), LEGACY_ACTIVE);
}

function viaFlows(root) {
  return path.join(activeLink(root), 'flows.json');
}

function viaGui(root) {
  return path.join(activeLink(root), 'gui');
}

function viaModule(root, name) {
  return path.join(activeLink(root), 'modules', name);
}

function linkedStamp(root, link) {
  let target;
  try {
    if (!fs.lstatSync(link).isSymbolicLink()) return null;
    target = fs.readlinkSync(link);
  } catch (error) {
    if (absent(error)) return null;
    throw error;
  }
  if (!target || target.includes('/') || target.startsWith('.') || target === ACTIVE) return null;
  return isDirectory(payloadDir(root, target)) ? target : null;
}

// The payload payloads/active (or the first version's payloads/active)
// names, or null when it is absent, is not a plain payload name or names a
// payload that is gone.
function activeStamp(root) {
  if (lstatOrNull(activeLink(root))) return linkedStamp(root, activeLink(root));
  return linkedStamp(root, legacyActiveLink(root));
}

function isStampName(name) {
  return Boolean(name) && !name.startsWith('.') && name !== ACTIVE;
}

// True when <link> is a link whose text leads to <via>, resolvable or not.
function linksTo(link, via) {
  const stat = lstatOrNull(link);
  return Boolean(stat && stat.isSymbolicLink() &&
    path.resolve(path.dirname(link), fs.readlinkSync(link)) === via);
}

// Puts a rename or removal in <dir> on storage (#873). A renamed link is on
// storage only once its directory is synced, so what it replaced is removed
// after this call, never before. Throws on failure; the caller then removes
// nothing.
function syncDirectory(dir) {
  const fd = fs.openSync(dir, 'r');
  try {
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
}

// Points payloads/active at <stamp> with one rename.
function pointActive(root, stamp) {
  const link = activeLink(root);
  const tmp = path.join(payloadsRoot(root), `.active-flip-${process.pid}-${Date.now()}`);
  try {
    fs.rmSync(tmp, { force: true });
    fs.symlinkSync(stamp, tmp);
    fs.renameSync(tmp, link);
    syncDirectory(payloadsRoot(root));
  } catch (error) {
    fs.rmSync(tmp, { force: true });
    throw new Error(`payload switch to ${stamp}: ${error.message}`);
  }
}

// Helper modules (issue #603). Each payload carries the osi-* modules deploy.sh
// fetched for it under modules/<name>/, and /srv/node-red/<name> is a link into
// the active payload, switched by flipTo() with flows and GUI. modules.json
// lists the payload's module set; a modules/ directory without it is a
// half-fetched payload and is never activated.
const MODULE_NAME = /^osi-[a-z0-9][a-z0-9-]*$/;
// These stay live directories outside every payload: deploy.sh activates the
// command-ledger pair on its own path, after the schema migration commits.
const LIVE_MODULES = ['osi-command-ledger', 'osi-watermark-binding'];
// Everything a payload module reaches through '../<name>' without it being a
// staged module: the command-ledger pair, plus the codecs and
// edge-channels.json that deploy.sh still writes in place
// (osi-sdi12-normalize requires '../edge-channels.json', osi-valve-control
// falls back to '../codecs/'). Node resolves those paths from the payload
// copy's real path, so every payload's modules/ links each one back.
const LIVE_ENTRIES = [...LIVE_MODULES, 'codecs', 'edge-channels.json'];

function modulesDir(root, stamp) {
  return path.join(payloadDir(root, stamp), 'modules');
}

function moduleManifestPath(root, stamp) {
  return path.join(payloadDir(root, stamp), 'modules.json');
}

function moduleLink(root, name) {
  return path.join(root, name);
}

function moduleTarget(root, stamp, name) {
  return path.join(modulesDir(root, stamp), name);
}

// Node files (#656, folded into the payload): Node-RED loads them by path from
// /srv/node-red/nodes at start. Each payload carries its own in
// payloads/<stamp>/nodes/, and /srv/node-red/nodes/<file> is a link through
// payloads/active, so the one switch moves them with the flows. The
// conversion from a real file renames a temporary link over it: the path is
// never absent.
const NODE_FILE_NAME = /^[A-Za-z0-9][A-Za-z0-9._-]*\.(js|html)$/;

function nodesDir(root) {
  return path.join(root, 'nodes');
}

function nodeLink(root, name) {
  return path.join(nodesDir(root), name);
}

function viaNode(root, name) {
  return path.join(activeLink(root), 'nodes', name);
}

function nodeTarget(root, stamp, name) {
  return path.join(payloadDir(root, stamp), 'nodes', name);
}

// The node files served now (real files, or links that resolve).
function servedNodeFiles(root) {
  let names = [];
  try {
    names = fs.readdirSync(nodesDir(root));
  } catch (error) {
    if (!absent(error)) throw error;
  }
  return names.filter((name) => NODE_FILE_NAME.test(name) && isFile(nodeLink(root, name))).sort();
}

function payloadNodeFiles(root, stamp) {
  let names = [];
  try {
    names = fs.readdirSync(path.join(payloadDir(root, stamp), 'nodes'));
  } catch (error) {
    if (!absent(error)) throw error;
  }
  return names.filter((name) => NODE_FILE_NAME.test(name) && isFile(nodeTarget(root, stamp, name))).sort();
}

// Gives payloads/<stamp> a copy of each node file served now that it does
// not carry. A payload from before the fold (0.8.1, 0.8.2, a capture of what
// ran) has no nodes/: a switch into it keeps the node files that run, so the
// flows' database connection stays serialized (#656). A payload that carries
// its own keeps them. Returns the names copied.
function ensureNodeFiles(root, stamp) {
  if (!stamp || !isDirectory(payloadDir(root, stamp))) return [];
  const copied = [];
  for (const name of servedNodeFiles(root)) {
    const target = nodeTarget(root, stamp, name);
    if (lstatOrNull(target)) continue;
    fs.mkdirSync(path.dirname(target), { recursive: true });
    writeDurable(target, fs.readFileSync(nodeLink(root, name)));
    copied.push(name);
  }
  return copied;
}

function hashFile(file) {
  return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

// followLinks hashes a symlink as the file or directory it points to, so a
// dereferenced copy of a module hashes like the original. The GUI evidence
// keeps the strict form: its digests are stored in .legacy-capture.json.
function hashTree(root, { followLinks = false, label = 'legacy capture: unsupported GUI entry' } = {}) {
  const hash = crypto.createHash('sha256');
  const walk = (current, relative) => {
    const entries = fs.readdirSync(current, { withFileTypes: true })
      .sort((a, b) => a.name.localeCompare(b.name));
    for (const entry of entries) {
      const childRelative = relative ? path.join(relative, entry.name) : entry.name;
      const child = path.join(current, entry.name);
      const stat = followLinks && entry.isSymbolicLink() ? fs.statSync(child) : entry;
      hash.update(`${stat.isDirectory() ? 'd' : 'f'}:${childRelative}\n`);
      if (stat.isDirectory()) walk(child, childRelative);
      else if (stat.isFile()) hash.update(fs.readFileSync(child));
      else throw new Error(`${label}: ${child}`);
    }
  };
  walk(root, '');
  return hash.digest('hex');
}

function hashModule(dir) {
  return hashTree(dir, { followLinks: true, label: 'module capture: unsupported entry' });
}

function legacyEvidence(flowsPath, guiRoot) {
  if (!fs.existsSync(flowsPath) || !fs.statSync(flowsPath).isFile()) {
    throw new Error(`legacy capture: current flows missing: ${flowsPath}`);
  }
  if (!fs.existsSync(guiRoot) || !fs.statSync(guiRoot).isDirectory()) {
    throw new Error(`legacy capture: current GUI missing: ${guiRoot}`);
  }
  return { flows_path: flowsPath, gui_path: path.resolve(guiRoot), flows_sha256: hashFile(flowsPath), gui_sha256: hashTree(guiRoot) };
}

function copyTree(source, destination) {
  fs.cpSync(source, destination, { recursive: true, dereference: true });
}

function discardBackup(backup) {
  if (!backup) return;
  try {
    fs.rmSync(backup, { recursive: true, force: true });
  } catch (_) {
    // Keep the backup if cleanup is interrupted; the active link is valid.
  }
}

// <staged> ("staged" from deploy.sh): record the payload as staged before
// anything is copied into it, in this one call, so a deploy cut while staging
// never leaves a payload without a health record (which would count as one
// from before the record, and so as a rollback target). The legacy capture
// stages without it: a copy of what was running is trusted.
// Candidate GUI content is untrusted. Pin every traversed directory by fd and
// open children without following links; retained legacy capture still uses
// copyTree because its installed GUI can legitimately contain links.
function copyCandidateGui(source, destination) {
  const directoryFlags = fs.constants.O_RDONLY | fs.constants.O_DIRECTORY | fs.constants.O_NOFOLLOW;
  function copy(fd, dest) {
    fs.mkdirSync(dest, { mode: 0o755 });
    fs.chmodSync(dest, 0o755);
    const pinned = `/proc/self/fd/${fd}`;
    for (const name of fs.readdirSync(pinned)) {
      const full = path.join(pinned, name);
      const target = path.join(dest, name);
      const stat = fs.lstatSync(full);
      if (stat.isDirectory()) {
        const next = fs.openSync(full, directoryFlags);
        try { copy(next, target); } finally { fs.closeSync(next); }
      } else {
        const child = fs.openSync(full, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
        try {
          const actual = fs.fstatSync(child);
          if (!actual.isFile() || actual.nlink !== 1) throw new Error('candidate GUI contains a link or special file');
          fs.copyFileSync(`/proc/self/fd/${child}`, target, fs.constants.COPYFILE_EXCL);
          fs.chmodSync(target, 0o644);
        } finally { fs.closeSync(child); }
      }
    }
  }
  const fd = fs.openSync(source, directoryFlags);
  try { copy(fd, destination); } finally { fs.closeSync(fd); }
}

function stagePayload(root, stamp, srcFlowsPath, srcGuiPath = null, staged = '') {
  const dir = payloadDir(root, stamp);
  fs.mkdirSync(dir, { recursive: true });
  if (staged === 'staged' || staged === true) markStaged(root, stamp);
  fs.copyFileSync(srcFlowsPath, path.join(dir, 'flows.json'));
  if (srcGuiPath) {
    if (!fs.existsSync(srcGuiPath) || !fs.statSync(srcGuiPath).isDirectory()) {
      throw new Error(`stagePayload: GUI directory missing: ${srcGuiPath}`);
    }
    if (staged === 'staged' || staged === true) copyCandidateGui(srcGuiPath, guiPayloadDir(root, stamp));
    else copyTree(srcGuiPath, guiPayloadDir(root, stamp));
  }
  return dir;
}

// A directory of the image's read-only layer (overlay root, the same path is
// a directory under /rom, redirect_dir off) cannot be renamed: rename(2)
// returns EXDEV. It can be removed (the image's copy stays under /rom) and a
// link created in its place. This read-only check decides how a switch
// converts a real directory; it never refuses one. OSI_SWAP_IMAGE_LAYER_PATHS
// (colon-separated) stands in for the overlay in tests, OSI_SWAP_ROM_ROOT for
// /rom.
function romRoot() {
  return process.env.OSI_SWAP_ROM_ROOT || '/rom';
}

function romCopy(target) {
  return path.join(romRoot(), path.resolve(target));
}

function imageLayerDir(target) {
  const resolved = path.resolve(target);
  if (process.env.OSI_SWAP_IMAGE_LAYER_PATHS !== undefined) {
    return process.env.OSI_SWAP_IMAGE_LAYER_PATHS.split(':').includes(resolved);
  }
  try {
    if (fs.readFileSync('/sys/module/overlay/parameters/redirect_dir', 'utf8').trim() === 'Y') return false;
  } catch (_) {
    // No overlay module parameters: no overlay to worry about.
    return false;
  }
  if (!isDirectory(romCopy(resolved))) return false;
  let mounts = '';
  try {
    mounts = fs.readFileSync('/proc/mounts', 'utf8');
  } catch (_) {
    return false;
  }
  let best = { point: '', type: '' };
  for (const line of mounts.split('\n')) {
    const [, point, type] = line.split(' ');
    if (!point) continue;
    if ((resolved === point || resolved.startsWith(point === '/' ? '/' : `${point}/`)) && point.length >= best.point.length) {
      best = { point, type };
    }
  }
  return best.type === 'overlay';
}

// replaceable: a verified identical copy of a real directory at <link>
// exists in the payload the link will lead to, so the directory may be
// removed instead of moved aside. The path is then absent until the link
// takes its place; resumeInterruptedSwitch() restores it after a kill.
function atomicSymlink(link, target, label, { keepBackup = false, replaceable = false } = {}) {
  const parent = path.dirname(link);
  const relativeTarget = path.relative(parent, target);
  const tmp = path.join(parent, `.${path.basename(link)}.flip-${process.pid}-${Date.now()}`);
  let backup = null;
  let previousTarget = null;
  let removing = null;
  try {
    fs.mkdirSync(parent, { recursive: true });
    fs.rmSync(tmp, { force: true });
    fs.symlinkSync(relativeTarget, tmp);
    // rename(2) replaces a file or link with the new link in one step; a
    // directory cannot be replaced by a link, so it is moved aside first and
    // the path is absent until the link takes its place. A file is kept as a
    // hard link, and its path is never absent.
    let backupIsLink = false;
    try {
      const existing = fs.lstatSync(link);
      if (existing.isSymbolicLink()) previousTarget = fs.realpathSync(link);
      else if (existing.isDirectory()) {
        let remove = replaceable && imageLayerDir(link);
        if (!remove) {
          backup = `${link}.osi-old-${process.pid}-${Date.now()}`;
          try {
            fs.renameSync(link, backup);
          } catch (error) {
            backup = null;
            if (error.code !== 'EXDEV' || !replaceable) throw error;
            remove = true;
          }
        }
        if (remove) {
          // The removal goes file by file, so a kill can leave the directory
          // partly removed. The marker beside it (the link's target) lets
          // resumeInterruptedSwitch() finish the removal and the link. It is
          // on storage, file and directory synced, before the first file goes.
          removing = `${link}.osi-removing`;
          writeDurable(removing, `${target}\n`);
          fs.rmSync(link, { recursive: true, force: true });
        }
      } else if (keepBackup) {
        backup = `${link}.osi-old-${process.pid}-${Date.now()}`;
        fs.linkSync(link, backup);
        backupIsLink = true;
      }
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    try {
      fs.renameSync(tmp, link);
    } catch (error) {
      if (!backup) throw error;
      if (backupIsLink) fs.rmSync(backup, { force: true });
      else fs.renameSync(backup, link);
      backup = null;
      throw error;
    }
    // The link is on storage before what it replaced goes (#873). If the
    // sync fails, the catch below renames a regular-file backup back over the
    // link, while a directory backup cannot replace a link (ENOTDIR) and stays
    // beside it for resumeInterruptedSwitch().
    syncDirectory(parent);
    if (removing) fs.rmSync(removing, { force: true });
    if (backup && !keepBackup) discardBackup(backup);
  } catch (error) {
    fs.rmSync(tmp, { force: true });
    if (backup) {
      try {
        fs.renameSync(backup, link);
      } catch (_) {
        // Preserve the original activation error; the caller fails closed.
      }
    }
    throw new Error(`${label}: ${error.message}`);
  }
  return { link, target, backup: keepBackup ? backup : null, previousTarget };
}

function restoreFlippedEntry(result) {
  if (result.previousTarget) {
    atomicSymlink(result.link, result.previousTarget, 'pair flip restore');
    return;
  }
  if (result.backup) {
    if (isDirectory(result.backup)) fs.rmSync(result.link, { force: true, recursive: true });
    fs.renameSync(result.backup, result.link);
    result.backup = null;
    return;
  }
  fs.rmSync(result.link, { force: true, recursive: true });
}

function absent(error) {
  return error.code === 'ENOENT' || error.code === 'ENOTDIR';
}

function lstatOrNull(target) {
  try {
    return fs.lstatSync(target);
  } catch (error) {
    if (absent(error)) return null;
    throw error;
  }
}

function statOrNull(target) {
  try {
    return fs.statSync(target);
  } catch (error) {
    if (absent(error)) return null;
    throw error;
  }
}

function isDirectory(target) {
  const stat = statOrNull(target);
  return Boolean(stat && stat.isDirectory());
}

function isFile(target) {
  const stat = statOrNull(target);
  return Boolean(stat && stat.isFile());
}

function assertModuleName(name, label) {
  if (typeof name !== 'string' || !MODULE_NAME.test(name)) {
    throw new Error(`${label}: invalid module name: ${JSON.stringify(name)}`);
  }
}

// null when the payload has no module set (a payload from before #603).
function readModuleManifest(root, stamp) {
  const file = moduleManifestPath(root, stamp);
  if (!fs.existsSync(file)) return null;
  let manifest;
  try {
    manifest = JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (error) {
    throw new Error(`module manifest unreadable: ${file}: ${error.message}`);
  }
  if (!manifest || manifest.format !== 1 || !Array.isArray(manifest.modules) ||
      !manifest.captured || typeof manifest.captured !== 'object' || Array.isArray(manifest.captured)) {
    throw new Error(`module manifest malformed: ${file}`);
  }
  for (const name of manifest.modules) assertModuleName(name, `module manifest ${file}`);
  return manifest;
}

function writeModuleManifest(root, stamp, manifest) {
  const target = moduleManifestPath(root, stamp);
  const ordered = { format: 1, modules: [...manifest.modules].sort(), captured: {} };
  for (const name of Object.keys(manifest.captured).sort()) ordered.captured[name] = manifest.captured[name];
  const temp = `${target}.tmp-${process.pid}-${Date.now()}`;
  try {
    fs.writeFileSync(temp, `${JSON.stringify(ordered)}\n`, { flag: 'wx' });
    fs.renameSync(temp, target);
  } finally {
    fs.rmSync(temp, { force: true });
  }
  return ordered;
}

// The payload a /srv/node-red/<name> link points into, read from the link
// text so a dangling link is still recognised; null for anything else.
function moduleLinkStamp(root, name) {
  const link = moduleLink(root, name);
  const stat = lstatOrNull(link);
  if (!stat || !stat.isSymbolicLink()) return null;
  const resolved = path.resolve(path.dirname(link), fs.readlinkSync(link));
  const parts = path.relative(payloadsRoot(root), resolved).split(path.sep);
  // A link through payloads/active belongs to the active payload while that
  // payload carries the module; otherwise it leads nowhere and counts as absent.
  if (resolved === viaModule(root, name) || resolved === path.join(legacyActiveLink(root), 'modules', name)) {
    const stamp = linkedStamp(root, path.dirname(path.dirname(resolved)));
    return stamp && lstatOrNull(moduleTarget(root, stamp, name)) ? stamp : null;
  }
  if (parts.length !== 3 || parts[1] !== 'modules' || parts[2] !== name ||
      parts[0] === '..' || !isStampName(parts[0])) return null;
  return parts[0];
}

// name -> stamp for every /srv/node-red/osi-* link into a payload.
function payloadModuleLinks(root) {
  const links = new Map();
  let entries;
  try {
    entries = fs.readdirSync(root);
  } catch (error) {
    if (absent(error)) return links;
    throw error;
  }
  for (const name of entries) {
    if (!MODULE_NAME.test(name)) continue;
    const stamp = moduleLinkStamp(root, name);
    if (stamp) links.set(name, stamp);
  }
  return links;
}

function ensureLiveModuleLinks(root, stamp) {
  const dir = modulesDir(root, stamp);
  for (const name of LIVE_ENTRIES) {
    const link = path.join(dir, name);
    const expected = path.relative(dir, moduleLink(root, name));
    const stat = lstatOrNull(link);
    if (!stat) {
      fs.symlinkSync(expected, link);
    } else if (!stat.isSymbolicLink() || fs.readlinkSync(link) !== expected) {
      throw new Error(`${link} must be a link to the live ${name}, which stays outside the payload`);
    }
  }
}

function moduleSetComplete(root, stamp, manifest) {
  for (const name of manifest.modules) {
    const target = moduleTarget(root, stamp, name);
    const stat = lstatOrNull(target);
    if (!stat || !stat.isDirectory() || !isFile(path.join(target, 'package.json'))) return false;
  }
  for (const name of LIVE_ENTRIES) {
    const dir = modulesDir(root, stamp);
    const stat = lstatOrNull(path.join(dir, name));
    if (!stat || !stat.isSymbolicLink() ||
        fs.readlinkSync(path.join(dir, name)) !== path.relative(dir, moduleLink(root, name))) return false;
  }
  return true;
}

// Seals the modules deploy.sh fetched into payloads/<stamp>/modules/: every
// entry is a module directory with a package.json, the links to the live
// entries are added, and modules.json records the set.
function sealModules(root, stamp) {
  const dir = modulesDir(root, stamp);
  if (!isDirectory(dir)) throw new Error(`sealModules: no staged modules in ${dir}`);
  if (fs.existsSync(moduleManifestPath(root, stamp))) {
    throw new Error(`sealModules: payload ${stamp} is already sealed`);
  }
  const names = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (LIVE_ENTRIES.includes(entry.name)) {
      if (entry.isSymbolicLink()) continue;
      throw new Error(`sealModules: ${entry.name} was staged, but it stays outside the payload`);
    }
    assertModuleName(entry.name, 'sealModules');
    if (!entry.isDirectory()) throw new Error(`sealModules: ${entry.name} is not a module directory`);
    if (!isFile(path.join(dir, entry.name, 'package.json'))) {
      throw new Error(`sealModules: ${entry.name} has no package.json`);
    }
    names.push(entry.name);
  }
  if (!names.length) throw new Error(`sealModules: no staged modules in ${dir}`);
  ensureLiveModuleLinks(root, stamp);
  return writeModuleManifest(root, stamp, { modules: names, captured: {} }).modules;
}

// Copies each live module the new payload replaces into the previous payload,
// so a switch back restores it. Real directories (or links that lead outside
// payloads/) are captured; a link into a payload only when the previous
// payload has no module set yet. Mirrors legacyCaptureStamp(): a module
// captured by an earlier attempt must still match its recorded digest.
// Returns one line per action.
function captureModules(root, prevStamp, deployStamp) {
  const next = readModuleManifest(root, deployStamp);
  if (!next) throw new Error(`captureModules: payload ${deployStamp} has no sealed module set`);
  if (!isDirectory(payloadDir(root, prevStamp))) throw new Error(`captureModules: payload missing: ${prevStamp}`);
  const prev = readModuleManifest(root, prevStamp);
  const manifest = prev ? { modules: [...prev.modules], captured: { ...prev.captured } } : { modules: [], captured: {} };
  const dir = modulesDir(root, prevStamp);
  const lines = [];
  let changed = !prev;
  // The new payload's modules, and every module served from another payload
  // that the new payload drops (through the flows' payload, payloads/active,
  // or a link an older deploy.sh made): a switch back must restore it too.
  const names = new Set(next.modules);
  for (const [name, linked] of payloadModuleLinks(root)) if (linked !== deployStamp) names.add(name);
  // Every check first, then the copies: a refusal leaves the previous
  // payload as it was.
  const copies = [];
  for (const name of [...names].sort()) {
    const live = moduleLink(root, name);
    const stat = lstatOrNull(live);
    if (!stat || (linksTo(live, viaModule(root, name)) && !isDirectory(live))) continue;
    // A link into a payload is part of that payload's module set, unless the
    // previous payload has no module set of its own: the legacy capture after
    // a sysupgrade (it keeps /srv and with it the module links, but not the
    // GUI link) or flows switched by an older deploy.sh. Those flows run the
    // linked copy, so it is captured like a real directory, and a retry checks
    // it against the recorded digest. A dangling link is a module the running
    // flows do not have.
    const linked = stat.isSymbolicLink() ? moduleLinkStamp(root, name) : null;
    if (linked && ((prev && prev.captured[name] === undefined) || linked === prevStamp || !isDirectory(live))) continue;
    if (!isDirectory(live)) throw new Error(`captureModules: live module is not a directory: ${live}`);
    const liveHash = hashModule(live);
    const target = moduleTarget(root, prevStamp, name);
    if (manifest.modules.includes(name)) {
      if (manifest.captured[name] !== undefined) {
        if (manifest.captured[name] !== liveHash) {
          throw new Error(`captureModules: refusing to recapture changed live module ${name} after a prior attempt (payloads/${prevStamp}/modules/${name} holds the earlier copy)`);
        }
      } else if (!isDirectory(target) || hashModule(target) !== liveHash) {
        lines.push(`WARN: ${name} is a directory in ${root} that differs from payloads/${prevStamp}/modules/${name}; the flip replaces it, and a switch back restores the payload copy`);
      }
      continue;
    }
    copies.push({ name, live, liveHash, target });
  }
  fs.mkdirSync(dir, { recursive: true });
  for (const { name, live, liveHash, target } of copies) {
    const temp = path.join(dir, `.${name}.capture-${process.pid}-${Date.now()}`);
    try {
      copyTree(live, temp);
      if (hashModule(temp) !== liveHash) throw new Error(`captureModules: ${live} changed while it was copied`);
      fs.rmSync(target, { recursive: true, force: true });
      fs.renameSync(temp, target);
    } finally {
      fs.rmSync(temp, { recursive: true, force: true });
    }
    manifest.modules.push(name);
    manifest.captured[name] = liveHash;
    changed = true;
    lines.push(`OK: captured ${name} into payloads/${prevStamp}/modules/${name}`);
  }
  ensureLiveModuleLinks(root, prevStamp);
  if (changed) writeModuleManifest(root, prevStamp, manifest);
  return lines.join('\n');
}

// npm install runs before Node-RED stops and needs every file: dependency on
// disk. A module the gateway does not have yet gets a link into the staged
// payload now; the flows that run until the flip cannot reference it. A link
// left by an earlier deploy that exited before cleaning up counts as absent.
function linkNewModules(root, stamp, prevStamp = '') {
  const next = readModuleManifest(root, stamp);
  if (!next) throw new Error(`linkNewModules: payload ${stamp} has no sealed module set`);
  const prev = prevStamp ? readModuleManifest(root, prevStamp) : null;
  const lines = [];
  for (const name of next.modules) {
    const link = moduleLink(root, name);
    let stat = lstatOrNull(link);
    // A link through payloads/active that leads nowhere is a module the
    // running flows do not have, and npm install needs it on disk.
    if (stat && linksTo(link, viaModule(root, name)) && !isDirectory(link)) stat = null;
    const linked = stat && stat.isSymbolicLink() ? moduleLinkStamp(root, name) : null;
    if (stat && (!linked || linked === stamp || linked === prevStamp || (prev && prev.modules.includes(name)))) continue;
    atomicSymlink(link, moduleTarget(root, stamp, name), `link new module ${name}`);
    lines.push(`OK: ${stat ? 'relinked' : 'linked'} ${name} -> payloads/${stamp}/modules/${name} (absent before this deploy)`);
  }
  return lines.join('\n');
}

function removeModuleLinksInto(root, stamp) {
  for (const [name, linked] of payloadModuleLinks(root)) {
    if (linked === stamp) fs.rmSync(moduleLink(root, name), { force: true });
  }
}

// Which module links a flip to <stamp> switches and which it removes.
function moduleFlipPlan(root, stamp) {
  const manifest = readModuleManifest(root, stamp);
  const linked = payloadModuleLinks(root);
  if (!manifest) {
    if (fs.existsSync(modulesDir(root, stamp))) {
      throw new Error(`flipTo: payload ${stamp} has an unsealed modules directory`);
    }
    if (linked.size) {
      throw new Error(`flipTo: payload ${stamp} carries no helper modules, but ${[...linked.keys()].sort().join(', ')} link into payloads`);
    }
    return { link: [], unlink: [] };
  }
  if (!moduleSetComplete(root, stamp, manifest)) {
    throw new Error(`flipTo: staged helper modules incomplete in ${modulesDir(root, stamp)}`);
  }
  return {
    link: manifest.modules,
    unlink: [...linked.keys()].filter((name) => !manifest.modules.includes(name)).sort(),
  };
}

// True when every module link matches the payload's module set.
function modulesActive(root, stamp, manifest) {
  const names = manifest ? manifest.modules : [];
  const linked = payloadModuleLinks(root);
  return names.every((name) => linked.get(name) === stamp) &&
    [...linked.keys()].every((name) => names.includes(name));
}

function resolveStamp(root, link, expectedChild) {
  let resolved;
  let payloadRoot;
  try {
    if (!fs.lstatSync(link).isSymbolicLink()) return null;
    resolved = fs.realpathSync(link);
    payloadRoot = fs.realpathSync(payloadsRoot(root));
  } catch (_) {
    return null;
  }
  const child = path.dirname(resolved);
  if (expectedChild && path.basename(resolved) !== expectedChild) return null;
  if (path.dirname(child) !== payloadRoot) return null;
  return path.basename(child);
}

function guiStamp(root, guiRoot) {
  return resolveStamp(root, guiLink(guiRoot), 'gui');
}

function restoreSwitched(switched) {
  const failures = [];
  for (const entry of [...switched].reverse()) {
    try {
      restoreFlippedEntry(entry);
    } catch (error) {
      failures.push(`${entry.link}: ${error.message}`);
    }
  }
  return failures;
}

// True when <live> serves the same bytes as <copy>: the same file or
// directory, or an identical copy of it.
function sameContent(live, copy, kind) {
  const liveStat = statOrNull(live);
  const copyStat = statOrNull(copy);
  if (!liveStat || !copyStat) return false;
  if (fs.realpathSync(live) === fs.realpathSync(copy)) return true;
  if (kind === 'file') return liveStat.isFile() && copyStat.isFile() && hashFile(live) === hashFile(copy);
  return liveStat.isDirectory() && copyStat.isDirectory() &&
    hashTree(live, { followLinks: true, label: 'payload switch: unsupported entry' }) ===
    hashTree(copy, { followLinks: true, label: 'payload switch: unsupported entry' });
}

// The live entries a switch to <stamp> routes through payloads/active, with
// the copy each must match in <base>.
function switchEntries(root, stamp, guiRoot, modules, base) {
  const entries = [{ link: flowsLink(root), via: viaFlows(root), copy: base && path.join(payloadDir(root, base), 'flows.json'), kind: 'file', label: 'flows' }];
  if (guiRoot) entries.push({ link: guiLink(guiRoot), via: viaGui(root), copy: base && guiPayloadDir(root, base), kind: 'dir', label: 'GUI' });
  const baseManifest = base ? readModuleManifest(root, base) : null;
  const baseModules = baseManifest ? baseManifest.modules : [];
  const names = new Set([...modules.link, ...modules.unlink, ...baseModules]);
  for (const name of [...names].sort()) {
    const copy = base && baseModules.includes(name) ? moduleTarget(root, base, name) : null;
    const sealed = Boolean(copy && baseManifest.captured[name] === undefined);
    entries.push({ link: moduleLink(root, name), via: viaModule(root, name), copy, sealed, kind: 'dir', label: `module ${name}`, name });
  }
  const nodeNames = new Set([...servedNodeFiles(root), ...payloadNodeFiles(root, stamp)]);
  for (const name of [...nodeNames].sort()) {
    const copy = base && isFile(nodeTarget(root, base, name)) ? nodeTarget(root, base, name) : null;
    entries.push({ link: nodeLink(root, name), via: viaNode(root, name), copy, kind: 'file', label: `node file ${name}`, nodeFile: name });
  }
  return entries;
}

// Why <base> cannot stand in for the live entries, or null. Every step before
// the switch points payloads/active at <base> or routes an entry through it,
// so each served entry must already serve <base>'s bytes, with two
// exceptions that are recorded on the entry:
// - no GUI is served at all: routing it restores the payload's GUI;
// - a module <base> carries as its own sealed copy while the flows already
//   run from <base>: a switch into <base> by an older deploy.sh was cut
//   during its module renames (state-table row S7), and routing the module
//   completes that switch, as that deploy.sh would have.
function baseMismatch(root, base, stamp, guiRoot, entries) {
  const heldMissing = flowRecoveryHeld(root) && base === activeStamp(root) &&
    !statOrNull(flowsLink(root)) && !isFile(path.join(payloadDir(root, base), 'flows.json'));
  if (!heldMissing && !isFile(path.join(payloadDir(root, base), 'flows.json'))) return `payloads/${base} has no flows.json`;
  if (guiRoot && !isDirectory(guiPayloadDir(root, base))) return `payloads/${base} has no GUI`;
  const flowsInBase = currentStamp(root) === base;
  for (const entry of entries) {
    if (entry.copy) {
      if (sameContent(entry.link, entry.copy, entry.kind)) continue;
      if (heldMissing && entry.label === 'flows') continue;
      // A node file does not depend on the flows' version (#656): routing it
      // through <base> serves <base>'s copy, never a missing file. A cut
      // switch can leave one node file converted and the other not.
      if (entry.nodeFile) continue;
      if (entry.label === 'GUI' && !statOrNull(entry.link)) {
        entry.restores = true;
        continue;
      }
      if (entry.sealed && flowsInBase) {
        entry.completes = true;
        continue;
      }
      return `the live ${entry.label} differs from payloads/${base}`;
    }
    // payloads/<base> has no copy: the old flows must not run from the entry.
    // Absent, leading nowhere, or linked into a payload the flows do not run
    // from (a module new in this release, linked early for npm install) is
    // fine; a module the flows' own payload carries is not.
    const stat = lstatOrNull(entry.link);
    if (!stat || !statOrNull(entry.link)) continue;
    if (entry.nodeFile) return `the live ${entry.label} is not held by payloads/${base}`;
    if (!stat.isSymbolicLink()) return `the live ${entry.label} is a directory payloads/${base} does not hold`;
    const into = moduleLinkStamp(root, entry.name);
    if (into && into !== base && (into === currentStamp(root) || into === activeStamp(root))) {
      return `the live ${entry.label} belongs to payloads/${into}, which the gateway runs from, and payloads/${base} does not hold it`;
    }
  }
  return null;
}

// No flows are served: Node-RED runs nothing a switch could break.
function nothingServed(entries) {
  return !statOrNull(entries[0].link);
}

// The entry paths a switch can move aside or leave a temporary link for.
function switchPaths(root, guiRoot) {
  const paths = [flowsLink(root)];
  if (guiRoot) paths.push(guiLink(guiRoot));
  let names = [];
  try {
    names = fs.readdirSync(root);
  } catch (error) {
    if (!absent(error)) throw error;
  }
  const modules = new Set();
  for (const name of names) {
    const base = name.replace(/^\./, '').replace(/\.(osi-old|flip)-.*$/, '').replace(/\.osi-removing$/, '');
    if (MODULE_NAME.test(base)) modules.add(base);
  }
  for (const name of [...modules].sort()) paths.push(moduleLink(root, name));
  let nodeNames = [];
  try {
    nodeNames = fs.readdirSync(nodesDir(root));
  } catch (error) {
    if (!absent(error)) throw error;
  }
  const nodes = new Set();
  for (const name of nodeNames) {
    const base = name.replace(/^\./, '').replace(/\.(osi-old|flip)-.*$/, '');
    if (NODE_FILE_NAME.test(base)) nodes.add(base);
  }
  for (const name of [...nodes].sort()) paths.push(nodeLink(root, name));
  return paths;
}

// The sibling a killed atomicSymlink() left for <link>: the entry it moved
// aside ("<name>.osi-old-<pid>-<ms>"), newest first, and its temporary links.
function leftovers(link) {
  const dir = path.dirname(link);
  const base = path.basename(link);
  let names = [];
  try {
    names = fs.readdirSync(dir);
  } catch (error) {
    if (!absent(error)) throw error;
  }
  const stampOf = (name) => Number(name.split('-').pop()) || 0;
  return {
    aside: names.filter((name) => name.startsWith(`${base}.osi-old-`)).sort((a, b) => stampOf(b) - stampOf(a)).map((name) => path.join(dir, name)),
    temps: names.filter((name) => name.startsWith(`.${base}.flip-`) || name.startsWith(`${base}.osi-rom-`)).map((name) => path.join(dir, name)),
  };
}

// True when <gui> is a real directory of the image layer missing an entry its
// image copy has, and the active payload holds a GUI to link instead.
function partlyRemovedImageGui(root, gui) {
  const stat = lstatOrNull(gui);
  if (!stat || !stat.isDirectory() || !imageLayerDir(gui)) return false;
  const active = activeStamp(root);
  if (!active || !isFile(path.join(guiPayloadDir(root, active), 'index.html'))) return false;
  const missing = (rom, live) => fs.readdirSync(rom).some((name) => {
    const romEntry = path.join(rom, name);
    const liveEntry = path.join(live, name);
    if (!lstatOrNull(liveEntry)) return true;
    return isDirectory(romEntry) && isDirectory(liveEntry) && missing(romEntry, liveEntry);
  });
  try {
    return missing(romCopy(gui), gui);
  } catch (_) {
    return false;
  }
}

// Finishes what a killed switch left behind, before deploy.sh reads the live
// state and before node-red.init starts Node-RED:
// - an entry that is absent while the directory or file a switch moved aside
//   lies beside it is moved back, which restores exactly what was served;
//   rename(2) cannot replace a directory with a link, so that window exists
//   once per converted directory, and older deploy.sh versions opened it for
//   files too;
// - leftover temporary links and moved-aside entries beside a present entry
//   are removed, as are temporary payloads/active links.
// Returns the lines deploy.sh prints, or null.
function resumeInterruptedSwitch(root, guiRoot) {
  const lines = [];
  for (const link of switchPaths(root, guiRoot)) {
    const { aside, temps } = leftovers(link);
    for (const temp of temps) fs.rmSync(temp, { recursive: true, force: true });
    const removing = `${link}.osi-removing`;
    if (lstatOrNull(removing)) {
      // Present means a removal began. An empty or unreadable marker (from
      // before it was written durably) still finishes the removal; the link
      // then follows from the active payload or the image below.
      let target = '';
      try {
        target = fs.readFileSync(removing, 'utf8').trim();
      } catch (_) {
        target = '';
      }
      const stat = lstatOrNull(link);
      if (!stat || !stat.isSymbolicLink()) {
        fs.rmSync(link, { recursive: true, force: true });
        if (target) {
          atomicSymlink(link, target, `finish ${path.basename(link)}`);
          lines.push(`WARN: an interrupted switch was removing ${path.basename(link)}; finished it and linked it to ${path.relative(path.dirname(link), target)}`);
        } else {
          lines.push(`WARN: an interrupted switch was removing ${path.basename(link)} (its marker is empty); finished the removal`);
        }
      }
      // Whatever now stands at <link> (and payloads/active if it resolves
      // through it) is on storage before the removal marker goes (#873).
      syncDirectory(path.dirname(link));
      if (lstatOrNull(activeLink(root))) syncDirectory(payloadsRoot(root));
      fs.rmSync(removing, { force: true });
    } else if (guiRoot && link === guiLink(guiRoot) && partlyRemovedImageGui(root, link)) {
      // No marker, but the image-layer GUI directory lacks files the image
      // has while the active payload holds a complete GUI: a conversion was
      // cut during its removal. Finish it; the link follows below.
      fs.rmSync(link, { recursive: true, force: true });
      lines.push(`WARN: ${path.basename(link)} was partly removed by an interrupted switch (no marker); finished the removal`);
    }
    const linkStat = lstatOrNull(link);
    const dangling = Boolean(linkStat && linkStat.isSymbolicLink() && !statOrNull(link));
    let restored = false;
    if ((!linkStat || dangling) && aside.length) {
      if (dangling && isDirectory(aside[0])) fs.rmSync(link, { force: true });
      fs.renameSync(aside[0], link);
      lines.push(`WARN: an interrupted switch left ${path.basename(link)} ${dangling ? 'dangling with its copy ' : ''}at ${path.basename(aside[0])}; moved it back`);
      aside.shift();
      restored = true;
    }
    if (restored || aside.length) {
      // Whatever now stands at <link> (and payloads/active if a discard relies
      // on it) is on storage before a moved-aside copy goes (#873).
      syncDirectory(path.dirname(link));
      if (aside.length && lstatOrNull(activeLink(root))) syncDirectory(payloadsRoot(root));
    }
    for (const stale of aside) discardBackup(stale);
  }
  // A directory of the image layer is removed before its link is made, since
  // rename(2) cannot move it. A kill in between leaves the path absent, also
  // across a reboot. Link it into the active payload, which holds an identical
  // copy; when no payload holds the GUI, copy it back from the image (/rom).
  const active = activeStamp(root);
  if (active) {
    const restore = [[flowsLink(root), viaFlows(root), path.join(payloadDir(root, active), 'flows.json')]];
    if (guiRoot) restore.push([guiLink(guiRoot), viaGui(root), guiPayloadDir(root, active)]);
    let manifest = null;
    try {
      manifest = readModuleManifest(root, active);
    } catch (_) {
      // A malformed manifest restores no module; the deploy preflight refuses it.
    }
    for (const name of manifest ? manifest.modules : []) {
      restore.push([moduleLink(root, name), viaModule(root, name), moduleTarget(root, active, name)]);
    }
    for (const name of payloadNodeFiles(root, active)) {
      restore.push([nodeLink(root, name), viaNode(root, name), nodeTarget(root, active, name)]);
    }
    for (const [link, via, copy] of restore) {
      if (lstatOrNull(link) || !statOrNull(copy)) continue;
      if (linkedStamp(root, activeLink(root)) !== active) pointActive(root, active);
      atomicSymlink(link, via, `restore ${path.basename(link)}`);
      lines.push(`WARN: an interrupted switch left ${path.basename(link)} absent; linked it into payloads/${active} again`);
    }
  }
  if (guiRoot && !lstatOrNull(guiLink(guiRoot)) && isDirectory(romCopy(guiLink(guiRoot)))) {
    const temp = `${guiLink(guiRoot)}.osi-rom-${process.pid}-${Date.now()}`;
    try {
      copyTree(romCopy(guiLink(guiRoot)), temp);
      fs.renameSync(temp, guiLink(guiRoot));
    } finally {
      fs.rmSync(temp, { recursive: true, force: true });
    }
    lines.push(`WARN: the GUI was absent and no payload holds it; copied it back from ${romCopy(guiLink(guiRoot))}`);
  }
  let names = [];
  try {
    names = fs.readdirSync(payloadsRoot(root));
  } catch (error) {
    if (!absent(error)) throw error;
  }
  for (const name of names) {
    if (name.startsWith('.active.flip-') || name.startsWith('.active-flip-')) fs.rmSync(path.join(payloadsRoot(root), name), { force: true });
  }
  return lines.length ? lines.join('\n') : null;
}

// How a switch to <stamp> proceeds: the payload whose bytes the live entries
// serve (the base), the entries to route, and the notes deploy.sh prints.
// Throws when something is served and no payload holds it; deploy.sh calls
// switchPreflight() before Node-RED stops, so that refusal comes first.
function planSwitch(root, stamp, guiRoot, fromStamp) {
  const flowTarget = path.join(payloadDir(root, stamp), 'flows.json');
  if (!fs.existsSync(flowTarget)) {
    throw new Error(`flipTo: staged payload missing: ${flowTarget}`);
  }
  if (guiRoot && !isDirectory(guiPayloadDir(root, stamp))) {
    throw new Error(`flipTo: staged GUI payload missing: ${guiPayloadDir(root, stamp)}`);
  }
  const active = activeStamp(root);
  if (!guiRoot && active && isDirectory(guiPayloadDir(root, active)) && !isDirectory(guiPayloadDir(root, stamp))) {
    throw new Error(`flipTo: payload ${stamp} has no GUI, and switching payloads/active would take the GUI away`);
  }
  if (fromStamp && !isDirectory(payloadDir(root, fromStamp))) {
    throw new Error(`flipTo: rollback payload missing: ${fromStamp}`);
  }
  const modules = moduleFlipPlan(root, stamp);
  // The rollback payload deploy.sh names; the payload .active names; the one
  // the flows link into; the target itself (a rollback before the forward
  // switch began serves the target's own captured bytes).
  const candidates = fromStamp ? [fromStamp] : [...new Set([active, currentStamp(root), stamp].filter(Boolean))];
  const reasons = [];
  for (const base of candidates) {
    const entries = switchEntries(root, stamp, guiRoot, modules, base);
    const mismatch = baseMismatch(root, base, stamp, guiRoot, entries);
    if (!mismatch) {
      const notes = entries.filter((entry) => entry.completes)
        .map((entry) => `WARN: ${entry.label} was left behind by a switch into payloads/${base} that was cut; this switch completes it`);
      for (const entry of entries) {
        const stat = lstatOrNull(entry.link);
        if (stat && stat.isDirectory() && !stat.isSymbolicLink() && imageLayerDir(entry.link)) {
          notes.push(`OK: the ${entry.label} is a directory of the image layer; the switch removes it and links it into payloads/${base} (the image's copy stays under ${romRoot()})`);
        }
      }
      return { stamp, base, entries, modules, notes };
    }
    reasons.push(mismatch);
  }
  // No payload holds what is served. With a rollback payload named, that is
  // a refusal. Without one there is nothing to return to anyway (a first
  // deploy, or regular flows without a GUI to capture): the entries are
  // linked one by one, as before payloads/active existed.
  if (fromStamp) throw new Error(`flipTo: ${reasons.join('; ')}; refusing to switch`);
  const entries = switchEntries(root, stamp, guiRoot, modules, null);
  return { stamp, base: null, entries, modules, notes: nothingServed(entries) ? [] :
    ['WARN: no retained payload holds the live flows, GUI and modules; they are replaced one by one'] };
}

// The checks flipTo() makes, without changing anything; deploy.sh runs it
// before Node-RED stops. Returns the lines to print, or null.
function switchPreflight(root, stamp, guiRoot = null, fromStamp = '') {
  const plan = planSwitch(root, stamp, guiRoot, fromStamp);
  return plan.notes.length ? plan.notes.join('\n') : null;
}

// Switches flows, the GUI and the helper modules to <stamp>. <fromStamp> is
// the payload the live entries serve, as deploy.sh captured it (PREV_STAMP).
//
// With such a base, every step before the switch only re-points a live entry
// at an identical copy in it (see baseMismatch() for the two exceptions), and
// the switch is one rename of payloads/active: a kill at any instant leaves
// the complete old payload or the complete new one. Each step is idempotent,
// so a rerun resumes. Without a base (a first deploy, or regular flows with
// no GUI to capture) the entries are linked before payloads/active exists.
// A payload's files must be on storage before a switch makes them the ones
// that start: after a power cut a renamed link could otherwise lead to bytes
// the kernel never flushed. sync(1) is on both gateway bases (BusyBox) and
// flushes everything staged, whichever path staged it.
function syncStorage() {
  require('node:child_process').execFileSync('sync', [], { stdio: 'ignore' });
}

function flipTo(root, stamp, guiRoot = null, fromStamp = '') {
  // A switch killed earlier may have left an entry set aside, partly removed
  // or absent: finish that first (it only restores what was served), so the
  // rollback and the HELD restore command start from a whole entry.
  resumeInterruptedSwitch(root, guiRoot);
  // Every payload this switch may route through keeps the node files that
  // run (see ensureNodeFiles); copies into payloads change nothing served.
  for (const candidate of new Set([stamp, fromStamp, activeStamp(root), currentStamp(root)].filter(Boolean))) {
    ensureNodeFiles(root, candidate);
  }
  const { base, entries, modules } = planSwitch(root, stamp, guiRoot, fromStamp);
  if (entries.some((entry) => entry.nodeFile)) fs.mkdirSync(nodesDir(root), { recursive: true });
  syncStorage();
  if (base) {
    if (linkedStamp(root, activeLink(root)) !== base) pointActive(root, base);
    for (const entry of entries) {
      if (!linksTo(entry.link, entry.via)) atomicSymlink(entry.link, entry.via, `${entry.label} link`, { replaceable: true });
    }
    if (base !== stamp) pointActive(root, stamp);
  } else {
    // With no flows served, the links are made before payloads/active, and a
    // link left from an earlier payload must not bring its flows back first.
    if (!statOrNull(flowsLink(root))) {
      // A node file served through payloads/active would go with it: keep a
      // real copy in its place first (renamed over the link, never absent).
      for (const entry of entries) {
        if (!entry.nodeFile || !isFile(entry.link) || !lstatOrNull(entry.link).isSymbolicLink()) continue;
        const temp = `${path.dirname(entry.link)}/.${path.basename(entry.link)}.flip-${process.pid}-${Date.now()}`;
        try {
          writeDurable(temp, fs.readFileSync(entry.link));
          fs.renameSync(temp, entry.link);
          // The real copy is on storage before payloads/active goes (#873).
          syncDirectory(path.dirname(entry.link));
        } catch (error) {
          fs.rmSync(temp, { force: true });
          throw error;
        }
      }
      fs.rmSync(activeLink(root), { force: true });
      fs.rmSync(legacyActiveLink(root), { force: true });
    }
    const switched = [];
    try {
      for (const entry of entries) {
        if (entry.name && modules.unlink.includes(entry.name)) continue;
        // A node file is linked once payloads/active leads to <stamp> (below):
        // routed earlier, it would lead nowhere and Node-RED would not load it.
        if (entry.nodeFile) continue;
        if (!linksTo(entry.link, entry.via)) switched.push(atomicSymlink(entry.link, entry.via, `${entry.label} link`, { keepBackup: true }));
      }
      pointActive(root, stamp);
      // Each rename replaces the served file with a link to <stamp>'s copy:
      // the path is never absent, and a cut leaves each file old or new.
      for (const entry of entries) {
        if (entry.nodeFile && !linksTo(entry.link, entry.via)) atomicSymlink(entry.link, entry.via, `${entry.label} link`, { replaceable: true });
      }
    } catch (error) {
      const failures = restoreSwitched(switched);
      if (failures.length) error.message += `; could not restore: ${failures.join('; ')}`;
      throw error;
    }
    for (const entry of switched) discardBackup(entry.backup);
  }
  // Every entry now leads through payloads/active.
  if (lstatOrNull(legacyActiveLink(root))) fs.rmSync(legacyActiveLink(root), { force: true });
  // Links the new payload does not carry now lead nowhere; remove them.
  for (const name of modules.unlink) {
    const stat = lstatOrNull(moduleLink(root, name));
    if (stat && stat.isSymbolicLink()) fs.rmSync(moduleLink(root, name), { force: true });
  }
  const result = { flowsLink: flowsLink(root), target: path.join(payloadDir(root, stamp), 'flows.json') };
  if (guiRoot) Object.assign(result, { guiLink: guiLink(guiRoot), guiTarget: guiPayloadDir(root, stamp) });
  if (modules.link.length || modules.unlink.length) result.modules = modules;
  return result;
}

function currentStamp(root) {
  return resolveStamp(root, flowsLink(root), 'flows.json');
}

function currentPair(root, guiRoot) {
  const flows = currentStamp(root);
  const gui = guiRoot ? guiStamp(root, guiRoot) : null;
  if (!flows || !gui) return null;
  return { flows, gui, compatible: flows === gui };
}

function verifyPair(root, stamp, guiRoot) {
  const flowsTarget = path.join(payloadDir(root, stamp), 'flows.json');
  const guiTarget = guiPayloadDir(root, stamp);
  if (!(fs.existsSync(flowsTarget) && fs.statSync(flowsTarget).isFile() &&
      fs.existsSync(guiTarget) && fs.statSync(guiTarget).isDirectory())) return false;
  let manifest;
  try {
    manifest = readModuleManifest(root, stamp);
  } catch (_) {
    return false; // a malformed module manifest is not a verified payload
  }
  if (!manifest && fs.existsSync(modulesDir(root, stamp))) return false;
  if (manifest && !moduleSetComplete(root, stamp, manifest)) return false;
  if (!guiRoot) return true;
  const pair = currentPair(root, guiRoot);
  return Boolean(pair && pair.flows === stamp && pair.gui === stamp && pair.compatible) &&
    modulesActive(root, stamp, manifest);
}

function captureGui(root, stamp, guiRoot) {
  const destination = guiPayloadDir(root, stamp);
  if (fs.existsSync(destination)) return destination;
  const source = guiLink(guiRoot);
  if (!fs.existsSync(source)) throw new Error(`captureGui: current GUI missing: ${source}`);
  copyTree(source, destination);
  return destination;
}

function captureExisting(root, stamp, flowsPath, guiRoot) {
  const evidence = legacyEvidence(flowsPath, guiRoot);
  const marker = legacyCapturePath(root);
  if (fs.existsSync(marker)) {
    let existing;
    try { existing = JSON.parse(fs.readFileSync(marker, 'utf8')); }
    catch (error) { throw new Error(`captureExisting: legacy evidence is unreadable: ${error.message}`); }
    if (!existing || existing.format !== 1 || !existing.stamp ||
        existing.flows_path !== evidence.flows_path || existing.gui_path !== evidence.gui_path ||
        existing.flows_sha256 !== evidence.flows_sha256 || existing.gui_sha256 !== evidence.gui_sha256 ||
        !fs.existsSync(payloadDir(root, existing.stamp))) {
      throw new Error('captureExisting: refusing to recapture changed legacy files after a prior attempt');
    }
    return payloadDir(root, existing.stamp);
  }
  const staged = stagePayload(root, stamp, flowsPath, guiRoot);
  // The captured files reach storage before the marker that publishes them.
  syncStorage();
  writeDurable(marker, `${JSON.stringify({ format: 1, stamp, ...evidence })}\n`);
  return staged;
}

function legacyCaptureStamp(root, flowsPath, guiRoot) {
  const marker = legacyCapturePath(root);
  if (!fs.existsSync(marker)) return null;
  const evidence = legacyEvidence(flowsPath, guiRoot);
  let existing;
  try { existing = JSON.parse(fs.readFileSync(marker, 'utf8')); }
  catch (error) { throw new Error(`legacyCaptureStamp: legacy evidence is unreadable: ${error.message}`); }
  if (!existing || existing.format !== 1 || existing.flows_path !== evidence.flows_path ||
      existing.gui_path !== evidence.gui_path || existing.flows_sha256 !== evidence.flows_sha256 ||
      existing.gui_sha256 !== evidence.gui_sha256 || !fs.existsSync(payloadDir(root, existing.stamp))) {
    throw new Error('legacyCaptureStamp: refusing to recapture changed legacy files after a prior attempt');
  }
  return existing.stamp;
}

// Why the live flows, GUI and helper modules are not one set, or null.
// deploy.sh records no committed payload, so the live links are checked
// against the payload the flows point into. flipTo() now switches every entry
// with one rename of payloads/active, but the flipTo() of v0.8.2 and
// earlier switched flows first, then the GUI, then each module in that
// payload's modules.json, so a deploy interrupted on such a gateway leaves
// flows linked into a payload that the GUI or one of those modules does not
// point into. What no switch leaves behind is one set:
// - a regular flows file: no switch is under way;
// - a regular GUI directory: a sysupgrade keeps /srv but replaces the GUI
//   link with the image GUI, and an older deploy.sh wrote the GUI in place;
// - a GUI link into another payload while the flows payload has no gui/:
//   flipTo() never switches flows into a payload without a GUI, only the
//   flows-only switch of a v0.7.0 deploy.sh does;
// - a payload without modules.json (from before #603): its flows run the live
//   module directories;
// - a module that is a directory, not a link into a payload, with a digest in
//   modules.json: captureModules() copied it from the live directory these
//   flows were already running on, and no switch turns a link back into a
//   directory. A sysupgrade may have copied the image's helper over it since;
//   the capture block copies it as it is now.
// A module modules.json lists without a digest was sealed with the payload,
// and a switch into the payload links it there.
function halfSwitchedReason(root, flows, gui) {
  if (!flows) return null;
  if (gui && gui !== flows && isDirectory(guiPayloadDir(root, flows))) {
    return `the live flows point into payloads/${flows} but the GUI into payloads/${gui}`;
  }
  const manifest = readModuleManifest(root, flows);
  if (!manifest) return null;
  const stray = manifest.modules.filter((name) => {
    const present = isDirectory(moduleLink(root, name));
    const linked = moduleLinkStamp(root, name);
    if (linked !== null) return linked !== flows || !present;
    return manifest.captured[name] === undefined || !present;
  });
  if (!stray.length) return null;
  return `the live flows point into payloads/${flows}, but its helper modules ${stray.join(', ')} are not linked into it`;
}

// deploy.sh calls this before it replaces any live file. When the live flows
// and GUI are not one payload, the capture block further down keeps them, and
// the live helper modules, as the rollback target. This decides first:
// - a legacy-capture marker whose capture exists is reused when the live files
//   match and refused when they changed;
// - a marker whose capture directory is gone (pruned, or removed by a
//   deploy.sh that did not know the marker) guards nothing and is moved aside,
//   so the capture block starts fresh;
// - a fresh capture is refused when the live set is half switched
//   (halfSwitchedReason), whichever deploy attempt switched it.
// - a fresh capture on a factory layout (a regular flows.json) is refused while
//   a pending-switch record exists, before the marker is moved aside.
// Returns the line deploy.sh prints, or null.
const PREVIOUS_SUFFIX = '-previous';

function legacyCapturePreflight(root, flowsPath, guiRoot) {
  // The condition under which deploy.sh's capture block runs.
  if (!isFile(flowsPath) || !isDirectory(guiRoot)) return null;
  const flows = currentStamp(root);
  const gui = guiStamp(root, guiRoot);
  if (flows && flows === gui) return null;
  const marker = legacyCapturePath(root);
  let stamp = null;
  if (fs.existsSync(marker)) {
    let existing;
    try { existing = JSON.parse(fs.readFileSync(marker, 'utf8')); }
    catch (error) { throw new Error(`legacyCapturePreflight: legacy evidence is unreadable: ${error.message}`); }
    stamp = existing ? existing.stamp : undefined;
    if (!existing || existing.format !== 1 || typeof stamp !== 'string' || !stamp ||
        stamp.includes('/') || stamp.startsWith('.')) {
      throw new Error('legacyCapturePreflight: refusing to recapture changed legacy files after a prior attempt');
    }
    if (isDirectory(payloadDir(root, stamp))) {
      legacyCaptureStamp(root, flowsPath, guiRoot);
      return null;
    }
    const attempt = stamp.endsWith(PREVIOUS_SUFFIX) ? stamp.slice(0, -PREVIOUS_SUFFIX.length) : '';
    if (!attempt) {
      throw new Error(`legacyCapturePreflight: the legacy-capture marker names payload ${stamp}, which is gone, and no deploy attempt can be read from it; refusing recapture`);
    }
    if (flows === attempt || gui === attempt) {
      throw new Error(`legacyCapturePreflight: the legacy-capture marker names payload ${stamp}, which is gone, and the live ${flows === attempt ? 'flows' : 'GUI'} point into payloads/${attempt} from the deploy that wrote it; refusing to capture a half-switched state`);
    }
  }
  // From here the served files would be captured, and the capture's schema record
  // taken from the live database. On a factory layout a recorded migration
  // attempt means an earlier capture held the original schema: the live one
  // cannot stand in for it.
  const attempts = isRegularFile(flowsPath) ? pendingSwitchFiles(root) : null;
  if (attempts) {
    throw new Error(`legacyCapturePreflight: a migration attempt is recorded (${attempts.split('\n').join(', ')}) and its legacy capture is ${stamp === null ? 'not recorded' : `gone (payloads/${stamp})`}; refusing to capture the served files again. Keep payloads/ and the database as they are. The gateway's owner must establish the schema the served files ran on from offline evidence from before the first migration attempt, bound to these served files independently of the live database; the live ledger is no such evidence, and a hold stays in force`);
  }
  const reason = halfSwitchedReason(root, flows, gui);
  if (reason) throw new Error(`legacyCapturePreflight: ${reason}; refusing to capture a half-switched state`);
  if (stamp === null) return null;
  const aside = `${marker}.stale-${process.pid}-${Date.now()}`;
  fs.renameSync(marker, aside);
  return `WARN: stale legacy-capture marker (payload ${stamp} gone); moved to payloads/${path.basename(aside)}; recapturing`;
}

function clearLegacyCapture(root) {
  fs.rmSync(legacyCapturePath(root), { force: true });
}

// Removing payloads/active takes every entry routed through it away at once;
// the links that led through it are removed after it.
function deactivate(root, stamp, guiRoot = null) {
  const current = currentStamp(root);
  const gui = guiRoot ? guiStamp(root, guiRoot) : null;
  if (activeStamp(root) === stamp) {
    fs.rmSync(activeLink(root), { force: true });
    fs.rmSync(legacyActiveLink(root), { force: true });
    if (linksTo(flowsLink(root), viaFlows(root))) fs.rmSync(flowsLink(root), { force: true });
    if (guiRoot && linksTo(guiLink(guiRoot), viaGui(root))) fs.rmSync(guiLink(guiRoot), { force: true });
    for (const name of fs.readdirSync(root)) {
      if (MODULE_NAME.test(name) && linksTo(moduleLink(root, name), viaModule(root, name))) {
        fs.rmSync(moduleLink(root, name), { force: true });
      }
    }
  }
  if (current === stamp) fs.rmSync(flowsLink(root), { force: true });
  if (gui === stamp) fs.rmSync(guiLink(guiRoot), { force: true });
  removeModuleLinksInto(root, stamp);
}

// Also removes module links into the payload: the links linkNewModules made
// for modules the gateway did not have before this deploy.
function discardPayload(root, stamp, recovery) {
  if (currentStamp(root) === stamp || activeStamp(root) === stamp) {
    throw new Error(`discardPayload: payload is still live: ${stamp}`);
  }
  removeModuleLinksInto(root, stamp);
  const dir = payloadDir(root, stamp);
  if (!carriesAdvancedChain(root, stamp)) {
    fs.rmSync(dir, { recursive: true, force: true });
    return;
  }
  // Losing the flows marks the retry as refused. During an as-found restart,
  // retain them until init checks the old payload. Removing the staged GUI
  // precludes forward selection during that restart.
  const restoring = recovery === 'as-found';
  if (!restoring) removeDurable(path.join(dir, 'flows.json'));
  for (const name of fs.readdirSync(dir)) {
    if (name !== PENDING_SWITCH && !(restoring && name === 'flows.json')) {
      fs.rmSync(path.join(dir, name), { recursive: true, force: true });
    }
  }
}

// A retry's record holds the hazards of the attempts it replaced. When those
// advanced the database, the record outlives its stage: a deploy that exits on
// its own discards the stage, and nothing else says what they stamped. The next
// attempt's record takes it over. It is evidence for that deploy and never lets
// the old payload start.
function carriesAdvancedChain(root, stamp) {
  const record = readPendingSwitches(root).find((r) => r.payload_stamp === stamp);
  return Boolean(record) && sinceLedger(record) !== record.from_ledger;
}

// Payloads a deploy staged and never switched to (a retry that stopped before
// its switch leaves one each time): recorded "staged" by deploy.sh, not
// active or served, no helper module linked into them, and no pending switch
// (the boot may still need that candidate). A payload from before the health
// record, or one that was ever activated, is never among them.
function staleStages(root, keepStamp = '') {
  const live = new Set([activeStamp(root), currentStamp(root), keepStamp].filter(Boolean));
  const linked = new Set(payloadModuleLinks(root).values());
  return listStamps(root).filter((stamp) => {
    if (live.has(stamp) || linked.has(stamp)) return false;
    if (fs.existsSync(pendingSwitchPath(root, stamp))) return false;
    const record = readHealth(root, stamp);
    return Boolean(record && record.state === 'staged');
  });
}

function treeKb(target) {
  let bytes = 0;
  const walk = (entry) => {
    const stat = lstatOrNull(entry);
    if (!stat) return;
    if (stat.isDirectory()) for (const name of fs.readdirSync(entry)) walk(path.join(entry, name));
    else bytes += stat.size;
  };
  walk(target);
  return Math.ceil(bytes / 1024);
}

// "<stamp> <KiB>" per stale stage, one per line (the deploy's free-space
// preflight counts them).
function staleStageSizes(root, keepStamp = '') {
  return staleStages(root, keepStamp).map((stamp) => `${stamp} ${treeKb(payloadDir(root, stamp))}`).join('\n');
}

// Removes the stale stages; returns one line per removed payload.
function clearStaleStages(root, keepStamp = '') {
  const lines = [];
  for (const stamp of staleStages(root, keepStamp)) {
    const kb = treeKb(payloadDir(root, stamp));
    discardPayload(root, stamp);
    lines.push(`removed payloads/${stamp}, staged by an earlier deploy that never switched to it (${kb} KiB)`);
  }
  return lines.join('\n');
}

function sha256Bytes(bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function sealPristineFlows(root, stamp, source) {
  const dir = payloadDir(root, stamp);
  const bytes = fs.readFileSync(source);
  const value = JSON.parse(bytes);
  if (!Array.isArray(value) || value.some(node => !node || typeof node.id !== 'string' || typeof node.type !== 'string')) {
    throw new Error('downloaded flows contain invalid node entries');
  }
  const tabs = new Set(value.filter(node => node.type === 'tab').map(node => node.id));
  if (!value.some(node => node.type === 'http in' && tabs.has(node.z) &&
      typeof node.url === 'string' && node.url.startsWith('/') && typeof node.method === 'string' && node.method)) {
    throw new Error('downloaded flows are missing the OSI tab or HTTP route structure');
  }
  const digest = sha256Bytes(bytes);
  if (hashFile(path.join(dir, 'flows.json')) !== digest) {
    throw new Error('staged flows differ from the downloaded flows');
  }
  writeDurable(path.join(dir, 'flows.pristine.json'), bytes, 0o444);
  if (hashFile(path.join(dir, 'flows.pristine.json')) !== digest) {
    throw new Error('pristine flows failed readback');
  }
  return writeDurable(path.join(dir, 'flows-seed.json'), JSON.stringify({ stamp, digest }) + '\n');
}

function verifiedFlowSeed(root, stamp) {
  const dir = payloadDir(root, stamp);
  const sealPath = path.join(dir, 'flows-seed.json');
  const pristine = path.join(dir, 'flows.pristine.json');
  const sealStat = lstatOrNull(sealPath);
  const pristineStat = lstatOrNull(pristine);
  if (!sealStat && !pristineStat) return null;
  if (!sealStat || !pristineStat) throw new Error('pristine flows file or its seal is missing');
  if (!sealStat.isFile() || !pristineStat.isFile()) {
    throw new Error('pristine flows or seal are not regular files');
  }
  const seal = JSON.parse(fs.readFileSync(sealPath, 'utf8'));
  const bytes = fs.readFileSync(pristine);
  if (seal.stamp !== stamp || seal.digest !== sha256Bytes(bytes)) {
    throw new Error('pristine flows failed the payload digest check');
  }
  return { digest: seal.digest, bytes };
}

function readPristineFlows(root, stamp) {
  const seal = verifiedFlowSeed(root, stamp);
  const compatibility = readCompatibility(root, stamp);
  if (!seal || !compatibility || seal.digest !== compatibility.flows_pristine_sha256) {
    throw new Error('no pristine flows verified for the selected payload');
  }
  return seal.bytes;
}

function flowRecoveryHeld(root) {
  const state = readPayloadState(root);
  return Boolean(state && state.state === 'held' && state.writer === 'flow-recovery' &&
    state.active === (activeStamp(root) || currentStamp(root) || ''));
}

function writeCompatibility(root, stamp, schemaHead, schemaLedger) {
  const dir = payloadDir(root, stamp);
  if (!fs.existsSync(dir) || !fs.statSync(dir).isDirectory()) {
    throw new Error(`writeCompatibility: payload missing: ${dir}`);
  }
  const metadata = {
    format: 1,
    payload_stamp: stamp,
    schema_head: String(schemaHead),
    schema_ledger: String(schemaLedger),
  };
  const digest = verifiedFlowSeed(root, stamp)?.digest;
  if (digest) metadata.flows_pristine_sha256 = digest;
  const target = compatibilityPath(root, stamp);
  // A valid record is immutable; an empty or invalid one counts as missing.
  if (compatibilityExists(root, stamp)) {
    if (fs.readFileSync(target, 'utf8') !== `${JSON.stringify(metadata)}\n`) {
      throw new Error(`writeCompatibility: refusing to overwrite existing metadata: ${target}`);
    }
    return target;
  }
  writeDurable(target, `${JSON.stringify(metadata)}\n`);
  return target;
}

function compatibilityExists(root, stamp) {
  try {
    const m = JSON.parse(fs.readFileSync(compatibilityPath(root, stamp), 'utf8'));
    return m.format === 1 && m.payload_stamp === stamp && typeof m.schema_head === 'string' && typeof m.schema_ledger === 'string';
  } catch (_) {
    return false;
  }
}

function verifyCompatibility(root, stamp, schemaHead, schemaLedger) {
  const target = compatibilityPath(root, stamp);
  let metadata;
  try {
    metadata = JSON.parse(fs.readFileSync(target, 'utf8'));
  } catch (_) {
    return false;
  }
  return metadata && metadata.format === 1 && metadata.payload_stamp === stamp &&
    metadata.schema_head === String(schemaHead) &&
    metadata.schema_ledger === String(schemaLedger);
}

// Health record (v0.8.2 review, S-1 follow-up). A rollback target must be a
// payload that passed deploy.sh's health check. payloads/<stamp>/health.json
// says "activated" from just before a deploy switches to the payload, and
// "healthy" once its health check passed, with the digests of the flows, the
// GUI and each module as they were then. A payload without the file predates
// the record (or is a capture of what was running) and is trusted.
function healthPath(root, stamp) {
  return path.join(payloadDir(root, stamp), 'health.json');
}

// Writes <text> to <target> through a temporary file, with the file synced
// before the rename and the directory after it, so a power cut leaves the old
// or the new record on storage, never none, and the record is on storage
// before the payload switch that follows it.
function writeDurable(target, text, mode) {
  const temp = `${target}.tmp-${process.pid}-${Date.now()}`;
  try {
    const fd = fs.openSync(temp, 'wx', mode);
    try {
      fs.writeSync(fd, text);
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    fs.renameSync(temp, target);
    syncDirectory(path.dirname(target));
  } finally {
    fs.rmSync(temp, { force: true });
  }
  return target;
}

function writeHealth(root, stamp, record) {
  if (!isDirectory(payloadDir(root, stamp))) throw new Error(`health record: payload missing: ${stamp}`);
  return writeDurable(healthPath(root, stamp), `${JSON.stringify({ format: 1, payload_stamp: stamp, ...record })}\n`);
}

// A payload this deploy staged: never a rollback target until a health check
// passes. A payload from before the record (v0.8.0, v0.8.1, a capture of what
// was running) has no file and stays trusted.
function markStaged(root, stamp) {
  return writeHealth(root, stamp, { state: 'staged' });
}

function payloadDigests(root, stamp) {
  const manifest = readModuleManifest(root, stamp);
  const modules = {};
  for (const name of manifest ? manifest.modules : []) modules[name] = hashModule(moduleTarget(root, stamp, name));
  return {
    flows_sha256: hashFile(path.join(payloadDir(root, stamp), 'flows.json')),
    gui_sha256: isDirectory(guiPayloadDir(root, stamp)) ? hashTree(guiPayloadDir(root, stamp), { followLinks: true }) : null,
    modules,
  };
}

function markActivated(root, stamp) {
  const compatibility = readCompatibility(root, stamp);
  const digest = verifiedFlowSeed(root, stamp)?.digest;
  if (digest && compatibility?.flows_pristine_sha256 !== digest) {
    throw new Error('pristine flows are not bound to the payload schema record');
  }
  syncStorage();
  return writeHealth(root, stamp, { state: 'activated' });
}

function markHealthy(root, stamp) {
  return writeHealth(root, stamp, { state: 'healthy', ...payloadDigests(root, stamp) });
}

// True for a payload without a health record, and for one recorded healthy
// whose files still match the digests. An "activated" payload never passed
// its health check; files changed since (an older deploy.sh writes helper
// modules in place, through the module links) make it a set that did not.
function payloadTrusted(root, stamp) {
  const file = healthPath(root, stamp);
  if (!fs.existsSync(file)) return true;
  let record;
  try {
    record = JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (_) {
    return false;
  }
  if (!record || record.format !== 1 || record.payload_stamp !== stamp || record.state !== 'healthy' ||
      !record.modules || typeof record.modules !== 'object') return false;
  // The files recorded healthy must be unchanged. A module captureModules()
  // copied into the payload later is a copy of what its flows ran with.
  try {
    const dir = payloadDir(root, stamp);
    if (hashFile(path.join(dir, 'flows.json')) !== record.flows_sha256) return false;
    const gui = isDirectory(guiPayloadDir(root, stamp)) ? hashTree(guiPayloadDir(root, stamp), { followLinks: true }) : null;
    if (gui !== record.gui_sha256) return false;
    return Object.entries(record.modules).every(([name, digest]) =>
      MODULE_NAME.test(name) && isDirectory(moduleTarget(root, stamp, name)) && hashModule(moduleTarget(root, stamp, name)) === digest);
  } catch (_) {
    return false;
  }
}

// A payload a deploy may return to: complete, trusted, and, on a gateway
// whose helper modules link into payloads, carrying its own modules
// (flipTo refuses one without; a payload staged by a deploy cut before its
// modules has flows and GUI only).
function returnable(root, stamp, linked = payloadModuleLinks(root)) {
  if (!verifyPair(root, stamp) || !payloadTrusted(root, stamp)) return false;
  if (linked.size === 0) return true;
  try {
    return readModuleManifest(root, stamp) !== null;
  } catch (_) {
    return false;
  }
}

// The payload a failed deploy returns to: the served one when it is trusted,
// else the newest other complete, trusted payload, else the served one (a
// complete set is better than none; deploy.sh warns).
function rollbackTarget(root, servedStamp, deployStamp = '') {
  if (!servedStamp) return '';
  if (payloadTrusted(root, servedStamp)) return servedStamp;
  const candidates = listStamps(root).filter((stamp) => stamp !== servedStamp && stamp !== deployStamp).reverse();
  const linked = payloadModuleLinks(root);
  for (const stamp of candidates) {
    if (returnable(root, stamp, linked)) return stamp;
  }
  return servedStamp;
}

function readHealth(root, stamp) {
  try {
    const record = JSON.parse(fs.readFileSync(healthPath(root, stamp), 'utf8'));
    return record && record.format === 1 && record.payload_stamp === stamp ? record : null;
  } catch (_) {
    return null;
  }
}

// A payload whose health check ran and failed: known bad, never a target.
function markFailed(root, stamp, reason = '') {
  return writeHealth(root, stamp, { state: 'failed', reason: String(reason) });
}

// The gateway's payload state, for status and for the next deploy:
// /srv/node-red/payload-state.json, written only through this helper (by
// deploy.sh, by node-red.init's start-up step, and by the operator's HELD
// restore command). Format 1:
//   { "format": 1, "active": "<stamp>", "state": "healthy" | "unverified" | "held",
//     "reason": "<one sentence>", "updated_at": "<ISO 8601>", "writer": "deploy.sh" | "node-red.init" | "operator" }
// osi-health-helper reports state "unverified" or "held" as health_state, so
// it reaches the heartbeat and the local health summary.
const PAYLOAD_STATE = 'payload-state.json';

function payloadStatePath(root) {
  return path.join(root, PAYLOAD_STATE);
}

function writePayloadState(root, active, state, reason = '', writer = 'deploy.sh') {
  if (!['healthy', 'unverified', 'held'].includes(state)) throw new Error(`payload state: unknown state ${state}`);
  const target = payloadStatePath(root);
  const record = { format: 1, active: String(active || ''), state, reason: String(reason), updated_at: new Date().toISOString(), writer };
  return writeDurable(target, `${JSON.stringify(record)}\n`);
}

function readPayloadState(root) {
  try {
    const record = JSON.parse(fs.readFileSync(payloadStatePath(root), 'utf8'));
    return record && record.format === 1 ? record : null;
  } catch (_) {
    return null;
  }
}

// The active payload when a deploy switched to it and was cut before its
// health check ran ("activated"): not known bad, only unchecked.
function unverifiedActive(root) {
  const active = activeStamp(root) || currentStamp(root);
  if (!active) return null;
  const record = readHealth(root, active);
  return record && record.state === 'activated' ? active : null;
}

const UNVERIFIED_REASON = 'switched in by a deploy that was cut before its health check; it runs because it matches the database';

// node-red.init, before Node-RED starts: an unchecked active payload still
// starts (it is the code that matches the database; older code never starts
// on a migrated database), and the state file says it is unverified.
// Returns the line node-red.init logs, or null.
function recordBootState(root) {
  const active = unverifiedActive(root);
  if (!active) return null;
  const current = readPayloadState(root);
  if (current && current.active === active && current.state !== 'healthy') return null;
  writePayloadState(root, active, 'unverified', UNVERIFIED_REASON, 'node-red.init');
  return `WARN: payloads/${active} runs unverified: ${UNVERIFIED_REASON}`;
}

// What the next deploy does first when the active payload is unchecked:
// "<payload>|<migrated 0/1>|<fallback>|<restore target>", or null.
// - fallback: the newest complete, trusted payload recorded for the current
//   schema. Empty means the cut deploy migrated the database (or the schema
//   is unknown): only the unchecked payload matches it, so its owed health
//   check decides, and a failure holds Node-RED stopped.
// - restore target: the payload a held gateway returns to after restoring
//   the pre-migration backup.
function owedCheckPlan(root, schemaHead = '', schemaLedger = '') {
  if (flowRecoveryHeld(root)) return null;
  const active = unverifiedActive(root);
  if (!active) return null;
  const linked = payloadModuleLinks(root);
  const others = listStamps(root).filter((stamp) => stamp !== active).reverse()
    .filter((stamp) => returnable(root, stamp, linked));
  const fits = schemaHead === '' ? null : others.find((stamp) => verifyCompatibility(root, stamp, schemaHead, schemaLedger));
  return [active, fits ? '0' : '1', fits || '', others[0] || ''].join('|');
}

// Item 3 of #636's last round: a cut between the migration and the switch.
// Before migrate-cli runs, deploy.sh records in the candidate's own directory
// the ledger the migration will produce (schema_*) and the one it starts from
// (from_*). The boot decides from the database's actual applied ledger, never
// from the record alone (bootSchemaDecision).
const PENDING_SWITCH = 'pending-switch.json';

function pendingSwitchPath(root, stamp) {
  return path.join(payloadDir(root, stamp), PENDING_SWITCH);
}

// <bootOwned>: JSON from lib/osi-migrate/boot-owned-fingerprints.js (the
// fingerprints of the new bodies pending migrations give objects the old boot
// node recreates), or "null" when they could not be derived.
// <servedStamp>: the validated payload the live entries serve (deploy.sh's
// SERVED_STAMP), the base a boot-forward switch routes through.
function writePendingSwitch(root, stamp, schemaHead, schemaLedger, fromHead, fromLedger, bootOwned = 'null', servedStamp = '') {
  if (!isDirectory(payloadDir(root, stamp))) throw new Error(`pending switch: payload missing: ${stamp}`);
  let owned = typeof bootOwned === 'string' ? JSON.parse(bootOwned) : bootOwned;
  if (owned !== null && !Array.isArray(owned)) throw new Error('pending switch: boot-owned fingerprints must be a list or null');
  // A retry's pending set no longer holds what an earlier attempt applied:
  // keep the hazards of the records it replaces. One that cannot be read, or
  // could not tell, makes the list null (a cut part way then holds).
  // since_ledger: where the oldest attempt of this unbroken chain started. The
  // hazards of anything applied before it are not in the list. Null means the
  // older attempt could not establish where the chain started.
  // refused: the retries of this chain whose deploy exited on its own.
  let since = String(fromLedger);
  const refused = [];
  for (const other of listStamps(root).filter((name) => name !== stamp && fs.existsSync(pendingSwitchPath(root, name)))) {
    let prior = null;
    try { prior = JSON.parse(fs.readFileSync(pendingSwitchPath(root, other), 'utf8')); } catch (_) { prior = null; }
    owned = owned && prior && Array.isArray(prior.boot_owned) ? [...owned, ...prior.boot_owned] : null;
    if (prior) refused.push(...refusedRetries(root, { ...prior, payload_stamp: other }));
    const start = prior && sinceLedger(prior);
    if (prior?.format === 2 && (prior.since_ledger === null || (prior.since_ledger === undefined &&
      prior.boot_owned === null && prior.from_ledger === String(fromLedger)))) {
      since = null;
    } else if (since !== null && typeof start === 'string' && properSubset(start, since)) {
      since = start;
    }
  }
  return writeDurable(pendingSwitchPath(root, stamp), `${JSON.stringify({
    format: 2,
    payload_stamp: stamp,
    schema_head: String(schemaHead),
    schema_ledger: String(schemaLedger),
    from_head: String(fromHead),
    from_ledger: String(fromLedger),
    boot_owned: owned,
    served_stamp: String(servedStamp || ''),
    since_ledger: since,
    refused,
  })}\n`);
}

// A record without the field (an older helper's) accounts for its own attempt.
function sinceLedger(record) {
  return record.since_ledger === null || typeof record.since_ledger === 'string' ? record.since_ledger : record.from_ledger;
}

// The payloads of the refused retries a record accounts for, its own included: a
// deploy that exited on its own left the record without its stage.
function refusedRetries(root, record) {
  const earlier = record.refused === undefined ? [] : Array.isArray(record.refused) ? record.refused : ['unknown'];
  return lstatOrNull(path.join(payloadDir(root, record.payload_stamp), 'flows.json')) ? earlier : [...earlier, record.payload_stamp];
}

// The pending-switch records any payload carries, readable or not, one per
// line (a deploy recorded a migration attempt there), or null.
function pendingSwitchFiles(root) {
  return listStamps(root).map((stamp) => pendingSwitchPath(root, stamp)).filter((f) => fs.existsSync(f)).join('\n') || null;
}

function readPendingSwitches(root) {
  const records = [];
  for (const stamp of listStamps(root)) {
    let record;
    try {
      record = JSON.parse(fs.readFileSync(pendingSwitchPath(root, stamp), 'utf8'));
    } catch (_) {
      continue;
    }
    if (record && (record.format === 1 || record.format === 2) && record.payload_stamp === stamp &&
        typeof record.schema_ledger === 'string' && typeof record.from_ledger === 'string') records.push(record);
  }
  return records;
}

function removeDurable(target) {
  if (!fs.existsSync(target)) return;
  fs.rmSync(target, { force: true });
  syncDirectory(path.dirname(target));
}

function clearPendingSwitch(root, stamp) {
  removeDurable(pendingSwitchPath(root, stamp));
  // Nothing but the record was left of a discarded stage.
  try {
    fs.rmdirSync(payloadDir(root, stamp));
  } catch (error) {
    if (!['ENOENT', 'ENOTEMPTY', 'EEXIST'].includes(error.code)) throw error;
  }
  return true;
}

// A deploy that records its own pending switch removes every older one.
function clearOtherPendingSwitches(root, keepStamp) {
  for (const record of readPendingSwitches(root)) {
    if (record.payload_stamp !== keepStamp) clearPendingSwitch(root, record.payload_stamp);
  }
  return true;
}

function readCompatibility(root, stamp) {
  try {
    const metadata = JSON.parse(fs.readFileSync(compatibilityPath(root, stamp), 'utf8'));
    return metadata && metadata.format === 1 && metadata.payload_stamp === stamp ? metadata : null;
  } catch (_) {
    return null;
  }
}

// True when every "v:c" entry of ledger <a> ("v:c,v:c,...") is in ledger <b>
// and <b> has more (#759). On an in-order ledger this is the proper-prefix
// relation the boot used before. After a ledger renumber
// it is not: the database can hold ...,80,84 with 81 to 83 still pending, so
// "between the start and the target" is a set relation, entries compared by
// version and checksum both.
function properSubset(a, b) {
  const entries = (ledger) => new Set(String(ledger).split(',').filter(Boolean));
  const left = entries(a);
  const right = entries(b);
  if (left.size >= right.size) return false;
  for (const entry of left) if (!right.has(entry)) return false;
  return true;
}

// Why the boot may not switch to a candidate, or null: it must be complete,
// with its modules sealed where helpers are linked, and never one whose health
// check failed.
function forwardProblem(root, stamp) {
  const record = readHealth(root, stamp);
  if (record && record.state === 'failed') return 'its health check failed';
  // Without a GUI root: verifyPair(root, stamp, guiRoot) also checks the live
  // GUI link, which a candidate that is not active yet never matches.
  if (!verifyPair(root, stamp)) {
    return isFile(path.join(payloadDir(root, stamp), 'flows.json')) && isDirectory(guiPayloadDir(root, stamp))
      ? 'its helper modules are incomplete' : 'its flows or GUI are missing';
  }
  if (payloadModuleLinks(root).size === 0) return null;
  try {
    return readModuleManifest(root, stamp) !== null ? null : 'its helper modules are not sealed';
  } catch (_) {
    return 'its helper modules are incomplete';
  }
}

function forwardable(root, stamp) {
  return forwardProblem(root, stamp) === null;
}

// --- The factory layout: flows.json is a regular file and nothing resolves to
// an active payload. The schema the served files ran on is then known only from
// the legacy capture the first deploy made of them, so the boot reads it as
// evidence. The capture is never the active payload: nothing is switched to it
// and no record is cleared because of it.
function isRegularFile(target) {
  const stat = lstatOrNull(target);
  return Boolean(stat && stat.isFile());
}

function isRealDirectory(target) {
  const stat = lstatOrNull(target);
  return Boolean(stat && stat.isDirectory());
}

// "v:c,v:c,..." with each version once and SHA-256 checksums; empty is an
// unstamped database.
function ledgerHead(ledger) {
  if (typeof ledger !== 'string') return null;
  const versions = new Set();
  for (const entry of ledger === '' ? [] : ledger.split(',')) {
    const match = /^([1-9][0-9]*):[0-9a-f]{64}$/.exec(entry);
    if (!match || versions.has(Number(match[1]))) return null;
    versions.add(Number(match[1]));
  }
  return Math.max(0, ...versions);
}

// { stamp, compat } of a capture whose retained and live flows and GUI still
// are what its marker recorded, with the schema record written then; or
// { problem }: why it cannot vouch for the original schema.
function factoryCapture(root, guiRoot) {
  try {
    const markerPath = legacyCapturePath(root);
    if (!isRealDirectory(payloadsRoot(root)) || !isRegularFile(markerPath)) return { problem: 'the legacy capture has no marker' };
    const marker = JSON.parse(fs.readFileSync(markerPath, 'utf8'));
    const stamp = marker && marker.stamp;
    if (!marker || marker.format !== 1 || typeof stamp !== 'string' || !isStampName(stamp) || path.basename(stamp) !== stamp ||
        marker.flows_path !== flowsLink(root) || marker.gui_path !== guiLink(guiRoot)) {
      return { problem: 'the legacy-capture marker is invalid' };
    }
    const flows = path.join(payloadDir(root, stamp), 'flows.json');
    const gui = guiPayloadDir(root, stamp);
    if (!isRealDirectory(payloadDir(root, stamp)) || !isRegularFile(flows) || !isRealDirectory(gui)) {
      return { problem: `the legacy capture payloads/${stamp} is not complete` };
    }
    for (const [what, evidence] of [['served', legacyEvidence(flowsLink(root), guiLink(guiRoot))], ['captured', legacyEvidence(flows, gui)]]) {
      if (evidence.flows_sha256 !== marker.flows_sha256 || evidence.gui_sha256 !== marker.gui_sha256) {
        return { problem: `the ${what} flows or GUI differ from the legacy capture's marker` };
      }
    }
    const record = isRegularFile(compatibilityPath(root, stamp)) ? readCompatibility(root, stamp) : null;
    const head = record ? ledgerHead(record.schema_ledger) : null;
    if (head === null || record.schema_head !== String(head)) {
      return { problem: `payloads/${stamp} has no valid schema record` };
    }
    return { stamp, compat: record };
  } catch (error) {
    return { problem: `the legacy capture could not be read: ${error.message}` };
  }
}

// Evidence of a recorded attempt: valid ledgers and a named served payload
// unless the factory capture was skipped.
function credibleAttempt(root, record, allowUnnamed = false) {
  return isRegularFile(pendingSwitchPath(root, record.payload_stamp)) &&
    ledgerHead(record.from_ledger) !== null && ledgerHead(record.schema_ledger) !== null &&
    ((allowUnnamed && record.format === 2 && record.served_stamp === '') ||
      (typeof record.served_stamp === 'string' && isStampName(record.served_stamp) && path.basename(record.served_stamp) === record.served_stamp));
}

// The first version at which the original ledger contradicts the live one: both
// hold it, with different checksums. Credit exact moves into a new slot, then
// moves into the slots those checksums vacated. A closed exchange is still
// ambiguous and does not vouch for the captured schema.
function contradictedVersion(original, live) {
  const parse = (ledger) => new Map(String(ledger).split(',').filter(Boolean).map((entry) => entry.split(':')));
  const then = parse(original);
  const now = parse(live);
  const moved = new Set();
  let previousSize;
  do {
    previousSize = moved.size;
    for (const [version, checksum] of now) {
      const before = then.get(version);
      if (before === undefined || (before !== checksum && moved.has(before))) moved.add(checksum);
    }
  } while (moved.size > previousSize);
  for (const [version, checksum] of then) {
    if (now.has(version) && now.get(version) !== checksum && !moved.has(checksum)) return version;
  }
  return null;
}

// The pending records that are not attempts of this capture: unreadable, not
// credible, or naming another served payload. "" when there is none.
function conflictingRecords(root, capture, credible) {
  return listStamps(root).filter((stamp) => lstatOrNull(pendingSwitchPath(root, stamp))).map((stamp) => {
    const name = `payloads/${stamp}/${PENDING_SWITCH}`;
    const record = credible.find((r) => r.payload_stamp === stamp);
    if (record) return record.served_stamp === capture.stamp ? '' : `${name} names payloads/${record.served_stamp} as the served payload, not payloads/${capture.stamp}`;
    try { JSON.parse(fs.readFileSync(pendingSwitchPath(root, stamp), 'utf8')); } catch (_) { return `${name} is unreadable`; }
    return `${name} is invalid`;
  }).filter(Boolean).join('; ');
}

const INTERRUPTED_REASON = 'the upgrade was interrupted while the database was being updated';

// node-red.init, after the switch repair and before the hold check, with the
// database's applied ledger read read-only ("<head>|<ledger>"). Returns the
// line node-red.init logs, or null. Decides one of:
// - the active payload fits the database: nothing to do; pending records are
//   moot and removed;
// - (a) the ledger is a candidate's complete one: switch forward to it
//   (checked by the next deploy, state "unverified");
// - (g) the ledger lies strictly between a candidate's start and its complete
//   one: the migration was cut part way. The old code must not start (its boot
//   node would rewrite triggers the migration replaced, and the retry would
//   then refuse): held, and the deploy run again completes the update;
// - (b) any other mismatch: start what is there, state "unverified" with the
//   reason, as before.
// On a factory layout the schema record of the verified legacy capture stands
// in for the active payload's (factoryCapture). It is held as well when the
// capture proves the database advanced and no bound attempt explains it, when
// the payload for the reached target cannot be started, and when a credible
// attempt is recorded and the original schema cannot be established.
// <storedFingerprints>: schema_object_fingerprints as lines
// "<type> <name> <fingerprint>".
function bootSchemaDecision(root, guiRoot, dbHead, dbLedger, storedFingerprints = '') {
  const stored = new Map(String(storedFingerprints).split('\n').map((line) => line.trim().split(/\s+/))
    .filter((parts) => parts.length === 3).map(([type, name, fingerprint]) => [`${type} ${name}`, fingerprint]));
  // A hold deploy.sh wrote (a failure it observed) stands; only the boot's own
  // hold of an interrupted update is decided again.
  const state = readPayloadState(root);
  if (state && state.state === 'held' && state.writer !== 'node-red.init') return null;
  const active = activeStamp(root) || currentStamp(root);
  const activeCompat = active ? readCompatibility(root, active) : null;
  const records = readPendingSwitches(root);
  if (activeCompat && activeCompat.schema_ledger === dbLedger) {
    for (const record of records) clearPendingSwitch(root, record.payload_stamp);
    return null;
  }
  const others = records.filter((record) => record.payload_stamp !== active).reverse();
  for (const record of records) {
    if (record.payload_stamp === active) clearPendingSwitch(root, active);
  }
  const forward = others.find((record) => record.schema_ledger === dbLedger && forwardable(root, record.payload_stamp));
  if (forward) {
    const stamp = forward.payload_stamp;
    writeCompatibility(root, stamp, forward.schema_head, forward.schema_ledger);
    markActivated(root, stamp);
    // The captured old payload the deploy served from is the base: a factory
    // layout links nothing into payloads before the first switch.
    const served = forward.served_stamp && isDirectory(payloadDir(root, forward.served_stamp)) ? forward.served_stamp : '';
    flipTo(root, stamp, guiRoot, active || served);
    const reason = `the deploy that migrated the database to schema ${forward.schema_head} was cut before its switch; the boot switched to payloads/${stamp}, the only payload that fits it; its health check is owed`;
    writePayloadState(root, stamp, 'unverified', reason, 'node-red.init');
    clearPendingSwitch(root, stamp);
    return `WARN: switched forward to payloads/${stamp}: ${reason}`;
  }
  // A retry cut before its first commit starts at the live ledger, ahead of
  // the active payload's: an interrupted upgrade too.
  // Set relations (from ⊆ db ⊂ target), not prefixes: a renumbered ledger
  // (#759) fills its gap below an already applied version.
  const factory = !active && isRegularFile(flowsLink(root)) ? factoryCapture(root, guiRoot) : null;
  const contradicted = factory && factory.compat ? contradictedVersion(factory.compat.schema_ledger, dbLedger) : null;
  if (contradicted !== null) {
    factory.problem = `payloads/${factory.stamp}'s schema record contradicts the database at migration ${contradicted}`;
    factory.compat = null;
  }
  const noCapture = factory && !factory.stamp && (!isDirectory(guiRoot) || !lstatOrNull(legacyCapturePath(root)));
  const credible = factory ? others.filter((record) => credibleAttempt(root, record)) : [];
  const firstCut = (record) => properSubset(dbLedger, record.schema_ledger) && properSubset(record.from_ledger, dbLedger);
  const startsAtLive = (record) => record.from_ledger === dbLedger && properSubset(dbLedger, record.schema_ledger);
  const reachesLive = (record) => record.schema_ledger === dbLedger && properSubset(record.from_ledger, dbLedger);
  const reachedNamed = credible.find(reachesLive);
  // A renumber can make the active compatibility ledger incomparable with
  // the live one. The completed attempt still identifies the served payload.
  const reachedLinked = active && others.find((record) =>
    record.format === 2 && record.served_stamp === active && reachesLive(record) && credibleAttempt(root, record));
  const reached = reachedNamed || reachedLinked || (noCapture && others.find((record) =>
    record.served_stamp === '' && reachesLive(record) && credibleAttempt(root, record, true)));
  let rejectedMatchingCapture = false;
  if (factory && factory.compat && factory.compat.schema_ledger === dbLedger) {
    const atLive = credible.filter(startsAtLive);
    // Older format-2 writers carried stamped hazards without the earlier ledger.
    const predatesCapture = reached || others.some(firstCut) || atLive.some((record) =>
      (record.format === 2 && ledgerHead(record.since_ledger) !== null && properSubset(record.since_ledger, dbLedger)) ||
      (Array.isArray(record.boot_owned) && record.boot_owned.some((o) =>
        typeof o?.fingerprint === 'string' && stored.get(`${o.type} ${o.name}`) === o.fingerprint)));
    if (predatesCapture) {
      factory.problem = `payloads/${factory.stamp}'s capture was recorded after the database advanced`;
    } else {
      // An older matching retry without fingerprints has no way to vouch for
      // the capture. With an earlier ledger the writer can account for it.
      const uncertain = atLive.find(({ since_ledger: since, boot_owned: owned }) => {
        if (since !== undefined && since !== dbLedger) return true;
        if (owned === null) return since === undefined;
        return !Array.isArray(owned) || owned.some((o) => typeof o?.type !== 'string' ||
          typeof o.name !== 'string' || typeof o.fingerprint !== 'string' || !/^[0-9a-f]{64}$/.test(o.fingerprint));
      });
      factory.problem = conflictingRecords(root, factory, credible) ||
        (uncertain ? `payloads/${uncertain.payload_stamp}/${PENDING_SWITCH} cannot prove when the capture was recorded` : '');
      if (!factory.problem) return null;
    }
    rejectedMatchingCapture = true;
    factory.compat = null;
  }
  // The payload the served files are, for the rules below: the active one, or
  // the capture of a factory layout.
  const served = factory ? factory.stamp : active;
  const servedCompat = factory ? factory.compat || null : activeCompat;
  const attempts = factory ? credible.filter((record) => record.served_stamp === factory.stamp) : others;
  // A retry's carried ledger can prove an advance even without comparable served compatibility.
  // An unnamed attempt is valid on a factory layout where there was no capture.
  const retryWithHistory = (record) => record.format === 2 && ledgerHead(record.since_ledger) !== null &&
    ledgerHead(record.schema_ledger) !== null && properSubset(record.since_ledger, dbLedger) &&
    isRegularFile(pendingSwitchPath(root, record.payload_stamp)) &&
    (served ? record.served_stamp === served : noCapture && record.served_stamp === '');
  const interrupted = attempts.find((record) => firstCut(record) ||
    (startsAtLive(record) && servedCompat && properSubset(servedCompat.schema_ledger, dbLedger))) || others.find(firstCut) ||
    others.find((record) => startsAtLive(record) && sinceLedger(record) !== dbLedger &&
      (refusedRetries(root, record).length > 0 || retryWithHistory(record)));
  // (g) as ruled after the old-boot matrix: hold only where the retry
  // provably cannot finish once the old payload has started. That is when a
  // pending migration's new body for an object the old boot node recreates is
  // already stamped: the old boot writes its own body, and the retry's drift
  // preflight then refuses. Unstamped, the old boot puts back exactly the
  // stamped schema and the retry completes. A record that cannot tell (old
  // format, or the fingerprints not derived) holds.
  const holdFor = (reason, stamp, head, remedy = ['Run the deploy again, the same way: it completes the update and starts the new release.', 'run the deploy again to complete it']) => {
    const line = `HELD: Node-RED not started: ${INTERRUPTED_REASON} (schema ${dbHead}${stamp ? ` of ${head}, upgrade to payloads/${stamp}` : ''}); ${reason}. ${remedy[0]} Until then the gateway does not irrigate.`;
    writePayloadState(root, active || stamp, 'held', `${INTERRUPTED_REASON}; ${reason}; ${remedy[1]}`, 'node-red.init');
    writeDurable(path.join(root, 'DEPLOY-HELD'), `${line}\n`);
    return line;
  };
  // A credible factory attempt reached its target but forward selection failed.
  const unforwardable = reached && `payloads/${reached.payload_stamp} fits the database and cannot be started: ${forwardProblem(root, reached.payload_stamp)}`;
  // Factory layout, a credible attempt is recorded and the original schema is
  // not. A from-ledger equal to the live one is a first cut or a retry, and
  // nothing tells them apart.
  const unproven = factory && !servedCompat && (reachedNamed || credible.find((record) => firstCut(record) || startsAtLive(record)));
  if (unproven || rejectedMatchingCapture) {
    return holdFor(`${unforwardable ? `${unforwardable}; ` : ''}the schema the served flows ran on cannot be established (${factory.problem})`,
      unproven?.payload_stamp || '', unproven?.schema_head || '', contradicted !== null ? undefined : [
        "Keep payloads/ as it is, the pending-switch record and the legacy capture included: they are the evidence. The gateway's owner must establish that schema independently of the current database before a deploy can continue.",
        "keep payloads/ as it is; the gateway's owner must establish that schema",
      ]);
  }
  if (reached) return holdFor(unforwardable, reached.payload_stamp, reached.schema_head);
  if (interrupted) {
    const owned = interrupted.boot_owned;
    if (!Array.isArray(owned)) {
      return holdFor(owned === null
        ? 'the deploy could not derive what the old payload would rewrite, so nothing proves the retry can finish'
        : 'its pending-switch record is of an older format, so nothing proves the retry can finish', interrupted.payload_stamp, interrupted.schema_head);
    }
    const stamped = owned.find((o) => stored && stored.get(`${o.type} ${o.name}`) === o.fingerprint);
    if (stamped) {
      return holdFor(`migration ${stamped.version}'s new body of ${stamped.type} ${stamped.name} is stamped, which the old payload's start would undo and the retry would then refuse`, interrupted.payload_stamp, interrupted.schema_head);
    }
    // An attempt before the recorded ones advanced the database, and its record
    // is gone: what it stamped is not in the list.
    if (servedCompat && properSubset(servedCompat.schema_ledger, sinceLedger(interrupted))) {
      return holdFor(`payloads/${interrupted.payload_stamp}'s attempt starts after the schema of payloads/${served}, and the record of an earlier attempt is gone: what that one stamped is not known`, interrupted.payload_stamp, interrupted.schema_head);
    }
    const refused = refusedRetries(root, interrupted);
    if (refused.length) {
      return holdFor(`a retry was refused after an earlier attempt advanced the database (payloads/${refused.join(', payloads/')}); its record is kept for the deploy run again and does not let the old payload start`, interrupted.payload_stamp, interrupted.schema_head);
    }
    const conflict = factory && servedCompat ? conflictingRecords(root, factory, credible) : '';
    if (conflict) return holdFor(conflict, interrupted.payload_stamp, interrupted.schema_head);
    const base = servedCompat ? servedCompat.schema_head : interrupted.from_head;
    const reason = `${served ? `payloads/${served}` : 'the served payload'} was recorded for schema ${base}, the database is at schema ${dbHead}: the upgrade to payloads/${interrupted.payload_stamp} was cut during its migration; running the deploy again completes it`;
    writePayloadState(root, active, 'unverified', reason, 'node-red.init');
    return `WARN: ${reason}`;
  }
  if (factory && servedCompat && properSubset(servedCompat.schema_ledger, dbLedger)) {
    return holdFor(conflictingRecords(root, factory, credible) ||
      (credible.length ? 'no pending-switch record matches the database' : 'no pending-switch record proves the retry can finish'), '', '');
  }
  // No usable record, but the database is ahead of the active payload's
  // schema: nothing proves a retry can finish after the old payload starts.
  if (activeCompat && properSubset(activeCompat.schema_ledger, dbLedger)) {
    return holdFor('no readable pending-switch record proves the retry can finish', '', '');
  }
  if (activeCompat) {
    const reason = `payloads/${active} was recorded for schema ${activeCompat.schema_head}, the database is at schema ${dbHead}`;
    const current = readPayloadState(root);
    if (!(current && current.active === active && current.state === 'held')) {
      writePayloadState(root, active, 'unverified', reason, 'node-red.init');
    }
    return `WARN: ${reason}`;
  }
  return null;
}

function listStamps(root) {
  try {
    return fs.readdirSync(payloadsRoot(root))
      .filter((entry) => isStampName(entry) && fs.lstatSync(payloadDir(root, entry)).isDirectory())
      .sort();
  } catch (_) {
    return [];
  }
}

function previousStamp(root) {
  const current = currentStamp(root);
  const candidates = listStamps(root).filter((stamp) => stamp !== current && isFile(path.join(payloadDir(root, stamp), 'flows.json')));
  return candidates.length ? candidates[candidates.length - 1] : null;
}

function rollback(root) {
  const previous = previousStamp(root);
  if (!previous) {
    throw new Error('rollback: no previous payload retained to fall back to');
  }
  flipTo(root, previous);
  return { flippedTo: previous };
}

function prunePayloads(root, keepN) {
  const current = currentStamp(root);
  const stamps = listStamps(root);
  const keep = new Set(stamps.slice(Math.max(0, stamps.length - keepN)));
  if (current) {
    keep.add(current);
  }
  if (activeStamp(root)) keep.add(activeStamp(root));
  // The payload the next deploy would roll back to.
  const moduleLinks = payloadModuleLinks(root);
  const trusted = [...stamps].reverse().find((stamp) => returnable(root, stamp, moduleLinks));
  if (trusted) keep.add(trusted);
  for (const linked of payloadModuleLinks(root).values()) keep.add(linked);
  const removed = [];
  for (const stamp of stamps) {
    if (keep.has(stamp)) {
      continue;
    }
    fs.rmSync(payloadDir(root, stamp), { recursive: true, force: true });
    removed.push(stamp);
  }
  return { removed };
}

module.exports = {
  LIVE_MODULES,
  activeStamp,
  LIVE_ENTRIES,
  stagePayload,
  sealPristineFlows,
  readPristineFlows,
  flowRecoveryHeld,
  sealModules,
  captureModules,
  linkNewModules,
  flipTo,
  currentStamp,
  guiStamp,
  currentPair,
  captureGui,
  captureExisting,
  legacyCaptureStamp,
  legacyCapturePreflight,
  resumeInterruptedSwitch,
  switchPreflight,
  imageLayerDir,
  clearLegacyCapture,
  verifyPair,
  markStaged,
  markActivated,
  markHealthy,
  payloadTrusted,
  rollbackTarget,
  readHealth,
  markFailed,
  writePayloadState,
  readPayloadState,
  unverifiedActive,
  recordBootState,
  ensureNodeFiles,
  servedNodeFiles,
  staleStages,
  staleStageSizes,
  clearStaleStages,
  writePendingSwitch,
  readPendingSwitches,
  pendingSwitchFiles,
  clearPendingSwitch,
  clearOtherPendingSwitches,
  readCompatibility,
  bootSchemaDecision,
  properSubset,
  owedCheckPlan,
  writeCompatibility,
  compatibilityExists,
  verifyCompatibility,
  deactivate,
  discardPayload,
  previousStamp,
  rollback,
  prunePayloads,
};

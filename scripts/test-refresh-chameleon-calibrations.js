'use strict';

const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');

test('a partial calibration response leaves the bundled seed intact', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'calibration-refresh-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.mkdirSync(path.join(dir, 'scripts'));
  fs.mkdirSync(path.join(dir, 'database/seeds'), { recursive: true });
  fs.copyFileSync(path.join(__dirname, 'refresh-chameleon-calibrations.js'),
    path.join(dir, 'scripts/refresh.js'));
  const seed = path.join(dir, 'database/seeds/chameleon-calibrations.sql');
  const original = "INSERT INTO chameleon_calibrations (array_id) VALUES ('A840410000000001');\n";
  fs.writeFileSync(seed, original);

  const result = spawnSync(process.execPath, ['-e', `
    const { Readable } = require('node:stream');
    require('node:https').request = (_, respond) => ({
      on() {},
      end() {
        const res = Readable.from(['[{"array_id":"A840410000000002"}]']);
        res.statusCode = 200;
        respond(res);
      },
    });
    require('./scripts/refresh.js');
  `], { cwd: dir, encoding: 'utf8', env: { OSI_ADMIN_TOKEN: 'fixture' } });
  assert.equal(result.status, 1, result.stdout);
  assert.match(result.stderr, /bundled but missing there: A840410000000001/);
  assert.equal(fs.readFileSync(seed, 'utf8'), original);
});

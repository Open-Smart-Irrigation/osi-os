#!/usr/bin/env python3
"""Run the emulator gates of a 1.0 image in order and write one result table.

Stops at the first red gate. A gate that could not judge does not stop the
run, but the run is then not a pass. Exit 0 only when all seven gates pass
on the unchanged image, 3 when all pass and at least one changed something,
4 when all pass and at least one of them only with the test link.
"""
import argparse
import json
from pathlib import Path
import shlex
import subprocess
import sys

from gatelib import BOARDS, CHANGED, FAIL, HERE, LINKED, PASS, STATUS, UNJUDGED, now, sha256

# (key, title, script, one of the seven)
GATES = (
    ('1', 'zero-Node', 'gate1_zero_node.py', True),
    ('sheet', 'card sheet names (extra)', 'check_card_sheet.py', False),
    ('2', 'fresh boot', 'gate2_fresh_boot.py', True),
    ('cards', 'card sizes (extra)', 'check_card_sizes.py', False),
    ('3', 'outbound and link', 'gate3_outbound_and_link.py', True),
    ('4', 'card import', 'gate4_card_import.py', True),
    ('5', 'real timers', 'gate5_timers.py', True),
    ('6', 'interrupted command', 'gate6_interrupted_command.py', True),
    ('7', 'power cut', 'gate7_power_cut.py', True),
)


def read_result(folder, code, digest, board, key):
    """(exit, result, problem): the gate's own file must agree with its exit status, this gate and this image."""
    try:
        result = json.loads((folder/'result.json').read_text())
    except (OSError, ValueError) as error:
        return UNJUDGED, {}, f'no readable result.json: {error}'
    if code not in STATUS:
        return UNJUDGED, result, f'exit status {code}'
    if result.get('image_sha256') != digest or result.get('board') != board:
        return UNJUDGED, result, 'result.json is for another image or board'
    # Every gate's name starts with its key in GATES.
    if str(result.get('gate')).split()[:1] != [key]:
        return UNJUDGED, result, f'result.json is from another gate: {result.get("gate")}'
    checks = result.get('checks') or []
    red = any(not isinstance(c, dict) or c.get('ok') is not True for c in checks)
    green = bool(checks) and not red and result.get('not_judged') == []
    unchanged = green and result.get('deviations') == []
    linked = any(isinstance(a, dict) and a.get('kind') == 'test link' for a in result.get('allowed_changes') or [])
    fits = {PASS: unchanged and not linked, LINKED: unchanged and linked, CHANGED: green and bool(result.get('deviations')),
            FAIL: red, UNJUDGED: True}[code]
    if not fits or result.get('exit') != code or result.get('status') != STATUS[code]:
        return UNJUDGED, result, f'exit status {code} does not agree with result.json'
    return code, result, ''


def cell(text):
    return str(text).replace('|', '\\|').replace('\n', ' ')


def table(rows, image, digest, board, started, status):
    lines = [f'# Emulator gates: {STATUS[status]}', '', f'- Image: `{image.name}`', f'- SHA-256: `{digest}`',
             f'- Board: {board}', f'- Started {started}, finished {now()}', '',
             '| Gate | Result | Checks | Red, not judged, changed by the harness, findings |', '|---|---|---|---|']
    for row in rows:
        lines.append('| ' + ' | '.join(map(cell, (row['gate'], row['status'], row['checks'], row['notes']))) + ' |')
    return '\n'.join(lines) + '\n'


def notes(result, problem):
    parts = [problem] if problem else []
    parts += [f'RED {c["name"]}: {c.get("detail", "")}' for c in result.get('checks') or []
              if isinstance(c, dict) and not c.get('ok')]
    parts += [f'not judged {u["name"]}: {u["reason"]}' if isinstance(u, dict) and 'name' in u else f'not judged {u}'
              for u in result.get('not_judged') or []]
    parts += [f'changed: {d}' for d in result.get('deviations') or []]
    parts += [f'{a["kind"]}: {a["text"]}' if isinstance(a, dict) and {'kind', 'text'} <= a.keys() else f'allowed: {a}'
              for a in result.get('allowed_changes') or []]
    parts += [f'finding: {f}' for f in result.get('findings') or []]
    return '; '.join(parts)


def run(image, board, out, only=None, extra=None, scripts=HERE, gates=GATES):
    out.mkdir(parents=True, exist_ok=True)
    if any(out.iterdir()):
        raise SystemExit(f'{out} is not empty')
    started, digest, rows, codes = now(), sha256(image), [], {}
    stopped = False
    for key, title, script, counts in gates:
        name = f'{key} {title}' if counts else title
        row = {'gate': name, 'status': 'not run', 'checks': '', 'notes': ''}
        rows.append(row)
        if stopped:
            row['notes'] = 'an earlier gate is red'
            continue
        if only and key not in only:
            row['notes'] = 'not selected'
            continue
        if not (scripts/script).is_file():
            row['notes'] = f'{script} does not exist'
            continue
        folder = out/f'gate-{key}'
        print(f'== {name}', flush=True)
        done = subprocess.run([sys.executable, scripts/script, '--image', image, '--board', board, '--out', folder,
                               *(extra or {}).get(key, [])])
        code, result, problem = read_result(folder, done.returncode, digest, board, key)
        codes[key] = code
        checks = result.get('checks') or []
        row.update(status=STATUS[code],
                   checks=f'{sum(bool(c.get("ok")) for c in checks if isinstance(c, dict))}/{len(checks)}',
                   notes=notes(result, problem))
        stopped = code == FAIL and counts
    if sha256(image) != digest:
        raise SystemExit('the image changed during the run; the results do not belong to it')
    seven = [key for key, _, _, counts in gates if counts]
    ends = {codes.get(key) for key in seven} | set(codes.values())     # the extra checks that ran count too
    status = (FAIL if FAIL in codes.values() else PASS if ends == {PASS} else
              LINKED if ends <= {PASS, LINKED} else CHANGED if ends <= {PASS, LINKED, CHANGED} else UNJUDGED)
    (out/'results.md').write_text(table(rows, image, digest, board, started, status))
    (out/'results.json').write_text(json.dumps({'image': image.name, 'image_sha256': digest, 'board': board,
                                                'started': started, 'finished': now(), 'status': STATUS[status],
                                                'gates': rows}, indent=2) + '\n')
    print((out/'results.md').read_text())
    return status


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument('--image', type=Path, required=True)
    p.add_argument('--board', choices=sorted(BOARDS), required=True)
    p.add_argument('--out', type=Path, required=True, help='new or empty folder')
    p.add_argument('--only', help='comma-separated gate numbers; the run is then never a pass')
    p.add_argument('--gate-args', action='append', default=[], metavar='GATE:ARGUMENTS',
                   help='for example 2:--rewrite-profile-region')
    a = p.parse_args(argv)
    keys = {g[0] for g in GATES}
    extra = {}
    for item in a.gate_args:
        key, _, words = item.partition(':')
        if key not in keys:
            p.error(f'no gate {key!r}')
        extra.setdefault(key, []).extend(shlex.split(words))
    only = set(a.only.split(',')) if a.only else None
    if only and not only <= keys:
        p.error(f'no gate {sorted(only - keys)}')
    return run(a.image.resolve(), a.board, a.out.resolve(), only, extra)


if __name__ == '__main__':
    sys.exit(main())

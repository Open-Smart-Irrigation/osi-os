"""The agreed boundary of the 0.9 to 1.0 card import, as the emulator gate reads it.

Copied from section 5.1 (states), 10.3 (output lines) and 10.4 (refusal codes) of the import design, SHA-256
ae25fbc9235e9b1a8184c46d0486efbefdaacade11ff9e0495297db4a7af28c2. It only reads: it holds no opinion of its own.
Whatever is not exactly an agreed line, once, with an agreed code, is Unreadable and never a pass.
"""
from collections import namedtuple
import re

HOST, CHECK, BOOT, CONFIRM = 'host', 'check', 'boot', 'confirm'
EVERYWHERE = frozenset((HOST, CHECK, BOOT, CONFIRM))
CODES = {code: EVERYWHERE if origin == 'all' else frozenset(origin.split()) for code, origin in {
    'source_dirty': 'host', 'source_changed': 'host', 'source_release_mismatch': 'host',
    'filesystem_unsupported': 'host', 'network_unsupported': 'host', 'space_insufficient': 'host',
    'write_verify_failed': 'host', 'copy_incomplete': 'host', 'ids_missing': 'host boot',
    'tenant_mismatch': 'host boot', 'class_c_present': 'host', 'profile_unsafe': 'host',
    'region_unsupported': 'host check', 'loracloud_unacknowledged': 'host boot', 'manifest_invalid': 'check',
    'file_mismatch': 'check', 'schema_mismatch': 'host check', 'integrity_failed': 'host check',
    'uuid_missing': 'host check', 'uuid_mismatch': 'host check', 'recovery_active': 'host check',
    'eui_mismatch': 'host check boot', 'water_pending': 'host check confirm', 'valve_uncertain': 'host check confirm',
    'exception_unapproved': 'check confirm', 'hold_state_invalid': 'check boot', 'stage_a_interrupted': 'boot',
    'board_mismatch': 'boot', 'api_secret_missing': 'boot', 'migration_failed': 'boot', 'key_change_failed': 'boot',
    'clock_untrusted': 'confirm', 'internal_error': 'all'}.items()}

# Line without a code: the program that prints it.
CHECK_OK, STAGE_A_OK, HELD, CONFIRMED = 'CHECK_COPY OK', 'STAGE_A OK', 'HELD', 'CONFIRMED'
REFUSED = 'REFUSED'
FORMS = (CHECK_OK, STAGE_A_OK, HELD, CONFIRMED, REFUSED)
MARK = 'OSI_IMPORT'


class Unreadable(Exception):
    """The output does not follow the agreed form."""


def parse(text):
    """One line without its newline: (form, code or None)."""
    words = text.split(' ')
    if words[0] != MARK:
        raise Unreadable(f'not an {MARK} line: {text[:200]!r}')
    rest = ' '.join(words[1:])
    if rest in (CHECK_OK, STAGE_A_OK, HELD, CONFIRMED):
        return rest, None
    if len(words) == 3 and words[1] == REFUSED:
        if words[2] not in CODES:
            raise Unreadable(f'unknown refusal code: {words[2][:80]!r}')
        return REFUSED, words[2]
    raise Unreadable(f'unknown form: {text[:200]!r}')


def command(status, output, origin=CHECK):
    """What a command said: 'OK' or the refusal code. Exit 0 is a pass, 1 a refusal with one line, 2 wrong usage."""
    lines = [line for line in output.split('\n') if MARK in line]
    if status not in (0, 1):
        raise Unreadable(f'exit status {status}' + (f' with {len(lines)} {MARK} line(s)' if lines else ''))
    if len(lines) != 1:
        raise Unreadable(f'{len(lines)} {MARK} lines instead of one')
    if output != lines[0] + '\n':
        raise Unreadable('standard output holds more than the one line and its newline')
    form, code = parse(lines[0])
    if status == 0:
        if form != CHECK_OK:
            raise Unreadable(f'exit 0 with {lines[0]!r}')
        return 'OK'
    if form != REFUSED:
        raise Unreadable(f'exit 1 with {lines[0]!r}')
    if origin not in CODES[code]:
        raise Unreadable(f'{code} is not a "{origin}" code')
    return code


LogLine = namedtuple('LogLine', 'program form code text')
# logd: 'Wed Dec 23 15:00:00 2026 daemon.notice osi-bootstrap: ...'; a line that came through /dev/kmsg has
# the program 'kernel' and the kernel's own '[   12.345678] ' before the text, and may repeat a program name.
SYSLOG = re.compile(r'^\w{3} \w{3} [ \d]\d \d\d:\d\d:\d\d \d{4} \w+\.\w+ (?P<program>[^\s:\[]+)(?:\[\d+\])?: '
                    r'(?:\[\s*\d+\.\d+\] )?(?:(?P<inner>[A-Za-z0-9_-]+): )?(?P<text>.*)$')


def log(text):
    """Every import line of a system log, in order. A line that names the mark in another form is Unreadable."""
    found = []
    for line in text.splitlines():
        if MARK not in line:
            continue
        match = SYSLOG.match(line.replace('\0', ''))
        if match is None:
            raise Unreadable(f'log line without the usual head: {line[:200]!r}')
        form, code = parse(match['text'])
        found.append(LogLine(match['inner'] or match['program'], form, code, match['text']))
    return found


def boot(lines, expected):
    """None when one boot printed exactly the expected lines, else what differs.

    expected is a list of forms, a refusal as 'REFUSED <code>'. The state check is the one exception to "once":
    every service that is asked to start in an invalid state logs hold_state_invalid itself (5.1), so that one
    refusal may repeat, once per program, or any number of times under the name osi-import, which the state library
    uses for every service.
    """
    expected = list(expected)
    got = [f'{REFUSED} {line.code}' if line.code else line.form for line in lines]
    invalid = f'{REFUSED} hold_state_invalid'
    if expected == [invalid]:
        programs = [line.program for line in lines]
        if got and set(got) == {invalid} and (
                len(set(programs)) == len(programs) or set(programs) == {'kernel'} or 'osi-import' in programs):
            return None
    elif got == expected:
        return None
    return f'expected {expected}, found {got}'


# ---------------------------------------------------------------- the states of 5.1

NONE, READY, CHECKED, STARTED, HELD_STATE, CONFIRMED_STATE, INVALID = (
    'none', 'ready', 'checked', 'started', 'held', 'confirmed', 'invalid')
STATES = (NONE, READY, CHECKED, STARTED, HELD_STATE, CONFIRMED_STATE, INVALID)
Card = namedtuple('Card', 'import_hold recovery_hold manifests folder word provisioned')
Card.__doc__ = """What the state is made of: both holds, the names of the manifest that exist ('manifest',
'manifest.checked', 'manifest.started'), whether /data/osi-import exists, whether the kernel command line has
osi.import=1, and whether the stamp and the env file with the key and all 13 ids are there."""


def state(card):
    names = tuple(card.manifests)
    if not card.import_hold and not names and not card.folder and not card.word:
        return NONE
    if len(names) != 1:
        return INVALID
    holds = card.import_hold, card.recovery_hold
    if holds == (True, True):
        return {'manifest': READY, 'manifest.checked': CHECKED, 'manifest.started': STARTED}.get(names[0], INVALID)
    if names[0] != 'manifest.started' or card.recovery_hold:
        return INVALID
    if card.import_hold:
        return HELD_STATE if card.provisioned else INVALID
    return CONFIRMED_STATE


# Processes that must not exist in a state, by the name of their program file (5.1, second table).
TRANSMIT = ('chirpstack-mqtt-forwarder', 'chirpstack-udp-forwarder', 'chirpstack-gateway-mesh')
CONCENTRATORD = ('chirpstack-concentratord-sx1301', 'chirpstack-concentratord-sx1302', 'chirpstack-concentratord-2g4')
RADIO = TRANSMIT + CONCENTRATORD
RUNTIME = ('osi-edge', 'chirpstack')
FORBIDDEN = {NONE: (), CONFIRMED_STATE: (), HELD_STATE: RADIO, READY: RADIO + RUNTIME, CHECKED: RADIO + RUNTIME,
             STARTED: RADIO + RUNTIME, INVALID: RADIO + RUNTIME}

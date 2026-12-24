"""Read a captured 0.9 card, check it, and stage the files of the 1.0 card.

The farm schema, UUID, EUI, region and watering rules are not here: they belong
to `osi-edge provision check-copy`, which card_import.py runs on the result.
"""
import hashlib
import ipaddress
import json
import os
import re
import shutil
import sqlite3
import stat
from collections import namedtuple
from datetime import datetime, timezone
from pathlib import Path

RELEASE_FILE = Path(__file__).with_name('accepted-release.json')

# The "host" codes of the import contract. card_import.py adds the check codes.
HOST_CODES = frozenset('''source_dirty source_changed source_release_mismatch filesystem_unsupported
    network_unsupported space_insufficient write_verify_failed copy_incomplete ids_missing tenant_mismatch
    class_c_present profile_unsafe region_unsupported loracloud_unacknowledged schema_mismatch integrity_failed
    uuid_missing uuid_mismatch recovery_active eui_mismatch water_pending valve_uncertain internal_error'''.split())


class Refused(Exception):
    """One fixed refusal code. The detail goes to the private report only."""

    def __init__(self, code, detail):
        super().__init__(detail)
        self.code, self.detail = code, detail


def require(condition, code, detail):
    if not condition:
        raise Refused(code, detail)


def file_sha256(path):
    with open(path, 'rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


# ---- the captured root file system

class Tree:
    """A mounted root file system. Links are resolved inside it, never outside."""

    def __init__(self, root):
        self.root = Path(root)

    def resolve(self, path):
        """The real path of an entry, or None when it does not exist."""
        todo, done, links = [p for p in path.split('/') if p][::-1], [], 0
        while todo:
            part = todo.pop()
            if part == '.':
                continue
            if part == '..':
                del done[-1:]
                continue
            here = self.root.joinpath(*done, part)
            try:
                mode = here.lstat().st_mode
            except (FileNotFoundError, NotADirectoryError):
                return None
            if not stat.S_ISLNK(mode):
                done.append(part)
                continue
            links += 1
            require(links <= 40, 'source_dirty', f'too many links: {path}')
            target = os.readlink(here)
            if target.startswith('/'):
                done = []
            todo += [p for p in target.split('/') if p][::-1]
        return self.root.joinpath(*done)

    def file(self, path, required=False):
        real = self.resolve(path)
        if real is None:
            require(not required, 'source_dirty', f'missing on the old card: {path}')
            return None
        require(stat.S_ISREG(real.lstat().st_mode), 'source_dirty', f'not a regular file: {path}')
        return real

    def names(self, path):
        real = self.resolve(path)
        return sorted(os.listdir(real)) if real is not None and real.is_dir() else []

    def uci(self, name, required=True):
        real = self.file(f'/etc/config/{name}', required)
        if real is None:
            return []
        try:
            return parse_uci(real.read_text('utf-8'))
        except (UnicodeDecodeError, ValueError) as error:
            raise Refused('source_dirty', f'/etc/config/{name}: {error}') from error


# ---- UCI files

Section = namedtuple('Section', 'kind name options lists')


def parse_uci(text):
    """Read a committed UCI file as libuci does; refuse what has two readings."""
    if '\0' in text:
        raise ValueError('NUL in a UCI file')
    sections = []
    for words in _uci_statements(text):
        if words[0] == 'package' and len(words) == 2 and not sections:
            continue
        if words[0] == 'config' and len(words) in (2, 3):
            sections.append(Section(words[1], words[2] if len(words) == 3 else '', {}, {}))
        elif words[0] in ('option', 'list') and len(words) == 3 and sections:
            here, key = sections[-1], words[1]
            if key in here.options or (words[0] == 'option' and key in here.lists):
                raise ValueError(f'{key} is given twice')
            if words[0] == 'option':
                here.options[key] = words[2]
            else:
                here.lists.setdefault(key, []).append(words[2])
        else:
            raise ValueError('unknown UCI statement')
    return sections


def _uci_statements(text):
    words, word, i = [], None, 0
    while i <= len(text):
        c = text[i] if i < len(text) else '\n'
        if c == '#':
            end = text.find('\n', i)
            i, c = (len(text), '\n') if end < 0 else (end, '\n')
        if c in '\n; \t\r\v\f':
            if word is not None:
                words.append(word)
                word = None
            if c in '\n;' and words:
                yield words
                words = []
        elif c == '\\':
            i += 1
            if i >= len(text):
                raise ValueError('open escape')
            if text[i] != '\n':
                word = (word or '') + text[i]
        elif c in '\'"':
            word, i = word or '', i + 1
            while i < len(text) and text[i] != c:
                if c == '"' and text[i] == '\\':
                    i += 1
                    if i >= len(text):
                        break
                    if text[i] == '\n':
                        i += 1
                        continue
                word += text[i]
                i += 1
            if i >= len(text):
                raise ValueError('open quote')
        else:
            word = (word or '') + c
        i += 1


def format_uci(sections):
    def quote(value):
        return "'" + value.replace("'", "'\\''") + "'"
    lines = []
    for s in sections:
        lines.append(f'config {quote(s.kind)}' + (f' {quote(s.name)}' if s.name else ''))
        lines += [f'\toption {key} {quote(value)}' for key, value in s.options.items()]
        lines += [f'\tlist {key} {quote(value)}' for key, values in s.lists.items() for value in values]
        lines.append('')
    return '\n'.join(lines)


def named(sections, name, code='source_dirty'):
    found = [s for s in sections if s.name == name]
    require(len(found) < 2, code, f'section {name} is given twice')
    return found[0] if found else None


# ---- network and system settings (settings-contract, design 4.5)

_IPV4 = r'(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)'
_ADDRESS_RULES = {
    'proto': r'dhcp|static', 'address': _IPV4, 'prefix': r'[1-9]|[12]\d|30', 'gateway': _IPV4,
    'dns': rf'{_IPV4}(?: {_IPV4}){{0,2}}', 'dhcp_server': r'on|off',
    'dhcp_start': r'[1-9]\d{0,4}', 'dhcp_limit': r'[1-9]\d{0,4}', 'dhcp_leasetime': r'infinite|[1-9]\d{0,8}[smhdw]?',
}
SETTING_RULES = {
    'system.hostname': r'[A-Za-z0-9][A-Za-z0-9._-]{0,62}',
    'system.timezone': r'[A-Za-z0-9<>+,./:-]{1,64}',
    'system.zonename': r'[A-Za-z0-9_+/ -]{1,64}',
    'wifi.role': r'access_point|client',
    'wifi.ssid': r'[^\x00-\x1f\x7f-\x9f]{1,32}',
    'wifi.encryption': r'none|(?:psk|psk2|psk-mixed|sae|sae-mixed)(?:\+ccmp|\+tkip|\+aes|\+tkip\+ccmp)?',
    'wifi.key': r'[ -~]{8,63}|[0-9A-Fa-f]{64}',
    'wifi.country': r'[A-Z]{2}|00',
    **{f'{side}.{key}': rule for side in ('lan', 'wifi') for key, rule in _ADDRESS_RULES.items()},
}
_TRUE = ('1', 'on', 'true', 'yes', 'enabled')
_NTP = [f'{n}.openwrt.pool.ntp.org' for n in range(4)]
# IPv6 is not carried; these are what the stock image itself writes.
_IFACE_OPTIONS = {'device', 'proto', 'ipaddr', 'netmask', 'gateway', 'dns', 'ip6assign', 'ipv6', 'delegate'}
_DHCP_OPTIONS = {'interface', 'start', 'limit', 'leasetime', 'ignore', 'dhcpv4', 'dhcpv6', 'ndp', 'ra', 'ra_slaac',
                 'ra_flags', 'ra_management', 'ra_default', 'max_preferred_lifetime', 'max_valid_lifetime'}
_WIFI_OPTIONS = {'device', 'network', 'mode', 'ssid', 'encryption', 'key', 'disabled'}


def _need(condition, detail):
    require(condition, 'network_unsupported', detail)


def _keys(section):
    return set(section.options) | set(section.lists)


def _values(section, key):
    """An option that UCI also accepts as a list, such as network or dns."""
    return section.options.get(key, '').split() + section.lists.get(key, [])


def format_settings(pairs):
    lines = []
    for key, value in pairs:
        _need(re.fullmatch(SETTING_RULES[key], value) is not None, f'{key} has a value that cannot be carried over')
        _need(key != 'wifi.ssid' or len(value.encode()) <= 32, 'wifi.ssid is longer than 32 bytes')
        _need(not re.search(r'dhcp_(start|limit)$', key) or int(value) <= 65535, f'{key} is too large')
        lines.append(f'{key}={value}\n')
    data = ''.join(lines).encode()
    _need(len(data) <= 4096, 'the settings file is too large')
    return data


def network_settings(source, old_image, new_image):
    """The settings pairs, or network_unsupported for anything beyond them.

    source is the captured card; old_image and new_image are the shipped root
    file systems of the 0.9 card and of the 1.0 image.
    """
    network = source.uci('network')
    _check_network_sections(network)
    pairs = _system(source.uci('system'))
    dhcp = _dhcp_sections(source, old_image)
    lan = named(network, 'lan', 'network_unsupported')
    _need(lan is not None and lan.options.get('device') in ('br-lan', 'eth0'), 'interface lan is not the wired port')
    pairs += _address('lan', lan, dhcp.get('lan'))
    wifi = _active_wifi(source.uci('wireless', required=False))
    zones = _check_firewall(source, old_image, new_image)
    _need('lan' in zones, 'interface lan is not in the firewall zone lan')
    if wifi:
        radio, iface = wifi
        wwan = named(network, 'wwan', 'network_unsupported')
        _need(wwan is not None and not wwan.options.get('device'), 'the Wi-Fi has no plain interface wwan')
        _need('wwan' in zones, 'interface wwan is not in the firewall zone lan')
        role = {'ap': 'access_point', 'sta': 'client'}.get(iface.options.get('mode'))
        _need(role is not None, 'unknown Wi-Fi mode')
        encryption = iface.options.get('encryption', 'none')
        pairs += [('wifi.role', role), ('wifi.ssid', iface.options.get('ssid', '')), ('wifi.encryption', encryption)]
        if encryption != 'none':
            pairs.append(('wifi.key', iface.options.get('key', '')))
        if radio.options.get('country'):
            pairs.append(('wifi.country', radio.options['country']))
        address = _address('wifi', wwan, dhcp.get('wwan'))
        if role == 'access_point':
            _need(('wifi.proto', 'static') in address, 'the access point has no static address')
            _need(not {'wifi.gateway', 'wifi.dns'} & {key for key, _ in address}, 'the access point names a router or DNS')
        else:
            _need(('wifi.dhcp_server', 'on') not in address, 'a DHCP server runs on the Wi-Fi client')
            address = [pair for pair in address if pair[0] != 'wifi.dhcp_server']
        pairs += address
    return pairs


def _check_network_sections(sections):
    for s in sections:
        if s.kind == 'interface' and s.name == 'loopback':
            _need(s.options.get('device') == 'lo' and _keys(s) <= {'device', 'proto', 'ipaddr', 'netmask'}, 'changed loopback')
        elif s.kind == 'interface' and s.name == 'lan6':
            _need(s.options.get('proto') == 'dhcpv6' and _keys(s) <= {'device', 'proto', 'reqaddress', 'reqprefix'}, 'changed lan6')
        elif s.kind == 'interface' and s.name in ('lan', 'wwan'):
            _need(_keys(s) <= _IFACE_OPTIONS, f'interface {s.name} has other options')
        elif s.kind == 'globals':
            _need(_keys(s) <= {'ula_prefix', 'packet_steering', 'dhcp_default_duid'}, 'changed network globals')
        elif s.kind == 'device':
            _need(s.options == {'name': 'br-lan', 'type': 'bridge'} and set(s.lists) <= {'ports'}
                  and _values(s, 'ports') == ['eth0'], 'a network device other than the stock bridge')
        else:
            _need(False, f'network section {s.kind} {s.name}')


def _system(sections):
    systems = [s for s in sections if s.kind == 'system']
    _need(len(systems) == 1, 'not exactly one system section')
    for s in sections:
        if s.kind == 'timeserver':
            _need(_values(s, 'server') == _NTP, 'other time servers than the stock ones')
    options = systems[0].options
    pairs = [('system.hostname', options.get('hostname', '')), ('system.timezone', options.get('timezone', 'UTC'))]
    return pairs + ([('system.zonename', options['zonename'])] if options.get('zonename') else [])


def _dhcp_sections(source, old_image):
    sections, stock, found = source.uci('dhcp'), old_image.uci('dhcp'), {}
    _need([s for s in sections if s.kind == 'dnsmasq'] == [s for s in stock if s.kind == 'dnsmasq'],
          'the DNS server settings differ from the 0.9 image')
    for s in sections:
        if s.kind == 'dnsmasq':
            continue
        if s.kind == 'odhcpd':
            _need(s.options.get('maindhcp', '0') == '0', 'odhcpd is the main DHCP server')
            continue
        _need(s.kind == 'dhcp', f'DHCP section {s.kind} {s.name}')
        _need(_keys(s) <= _DHCP_OPTIONS, f'DHCP section {s.name} has other options')
        _need(s.name in ('lan', 'wwan', 'wan') and s.name not in found and s.options.get('interface') == s.name,
              f'DHCP section {s.name}')
        found[s.name] = s
    return found


def _address(side, interface, dhcp):
    options, proto = interface.options, interface.options.get('proto')
    address, dns = _values(interface, 'ipaddr'), _values(interface, 'dns')
    if proto == 'dhcp':
        _need(not (address or dns or options.get('netmask') or options.get('gateway')), f'{side}: DHCP with fixed values')
        return [(f'{side}.proto', 'dhcp')]
    _need(proto == 'static' and len(address) == 1, f'{side}: not one static address or DHCP')
    try:
        text = address[0] if '/' in address[0] else f"{address[0]}/{options.get('netmask', '')}"
        parsed = ipaddress.IPv4Interface(text)
    except ValueError as error:
        raise Refused('network_unsupported', f'{side}: unreadable address') from error
    pairs = [('proto', 'static'), ('address', str(parsed.ip)), ('prefix', str(parsed.network.prefixlen))]
    if options.get('gateway'):
        pairs.append(('gateway', options['gateway']))
    if dns:
        pairs.append(('dns', ' '.join(dns)))
    # dnsmasq serves an interface only when it has a section that is not off.
    serving = dhcp is not None and dhcp.options.get('ignore', '0') not in _TRUE and dhcp.options.get('dhcpv4', 'server') == 'server'
    pairs.append(('dhcp_server', 'on' if serving else 'off'))
    if serving:
        pairs += [('dhcp_start', dhcp.options.get('start', '100')), ('dhcp_limit', dhcp.options.get('limit', '150')),
                  ('dhcp_leasetime', dhcp.options.get('leasetime', '12h'))]
    return [(f'{side}.{key}', value) for key, value in pairs]


def _active_wifi(sections):
    """The radio and the interface of the one Wi-Fi network in use, or None."""
    radios = {s.name: s for s in sections if s.kind == 'wifi-device'}
    active = []
    for s in sections:
        _need(s.kind in ('wifi-device', 'wifi-iface'), f'Wi-Fi section {s.kind}')
        if s.kind == 'wifi-iface' and s.options.get('disabled') not in _TRUE:
            radio = radios.get(s.options.get('device'))
            _need(radio is not None, 'a Wi-Fi network without a radio')
            if radio.options.get('disabled') not in _TRUE:
                active.append((radio, s))
    if not active:
        return None
    _need(len(active) == 1 and active[0][0].name == 'radio0', 'more than one Wi-Fi network, or a second radio')
    _need(_keys(active[0][1]) <= _WIFI_OPTIONS, 'the Wi-Fi network has other options')
    _need(_values(active[0][1], 'network') == ['wwan'], 'the Wi-Fi network does not use interface wwan')
    return active[0]


def _lan_zone(sections, where):
    zones = [s for s in sections if s.kind == 'zone' and s.options.get('name') == 'lan']
    _need(len(zones) == 1, f'{where}: not exactly one firewall zone named lan')
    return zones[0]


def _check_firewall(source, old_image, new_image):
    """Compare with the shipped rules. Return the interfaces of the zone lan.

    The first boot of 0.9 adds wwan and masq to that zone and nothing else. A
    zone counts by its name, so an uplink in another zone is a difference.
    """
    def comparable(sections):
        out = []
        for s in sections:
            options, lists = dict(s.options), dict(s.lists)
            if s.kind == 'zone':
                networks = _values(s, 'network')
                options.pop('network', None)
                if options.get('name') == 'lan' and 'wwan' in networks:
                    networks.remove('wwan')
                    options.pop('masq', None)
                lists['network'] = networks
            out.append((s.kind, s.name, options, lists))
        return out

    used = source.uci('firewall')
    zone, target = _lan_zone(used, 'old card'), _lan_zone(new_image.uci('firewall'), '1.0 image')
    _need(comparable(used) == comparable(old_image.uci('firewall')), 'the firewall differs from the 0.9 image')
    for key in ('input', 'output', 'forward'):
        _need(zone.options.get(key) == target.options.get(key) == 'ACCEPT', f'zone lan: {key} policy differs in 1.0')
    networks = _values(zone, 'network')
    _need('wwan' not in networks or zone.options.get('masq') == '1', 'zone lan: wwan without masq')
    for folder in ('/etc/nftables.d', '/usr/share/nftables.d'):
        _need(_folder_hashes(source, folder) == _folder_hashes(old_image, folder), 'other nftables rules')
    return networks


def _folder_hashes(tree, path):
    found = {}
    for name in tree.names(path):
        child = f'{path}/{name}'
        found[name] = _folder_hashes(tree, child) if _is_dir(tree, child) else file_sha256(tree.file(child, required=True))
    return found


def _is_dir(tree, path):
    real = tree.resolve(path)
    return real is not None and real.is_dir()


# ---- databases

CHIRPSTACK_MIGRATIONS = ['00000000000000', '20240917104125', '20241112161305', '20250113163304', '20250127100007']


def connect(path):
    db = sqlite3.connect(path, isolation_level=None)
    db.text_factory = bytes
    return db


def consolidate(source, path, scratch):
    """Copy a database with its journal and return a checked standalone file.

    The copy is compared table by table with a second copy that is read through
    its own WAL, as the database stood on the card.
    """
    folders = scratch / 'as-found', scratch / 'standalone'
    real = source.file(path, required=True)
    for folder in folders:
        folder.mkdir(parents=True, exist_ok=True)
        for suffix in ('', '-wal', '-journal'):
            part = real.with_name(real.name + suffix)
            if suffix == '' or part.is_symlink() or part.exists():
                require(stat.S_ISREG(part.lstat().st_mode), 'source_dirty', f'{path}{suffix} is not a regular file')
                shutil.copyfile(part, folder / (real.name + suffix))
    found, copy = (folder / real.name for folder in folders)
    try:
        db = connect(copy)
        try:
            busy = db.execute('PRAGMA wal_checkpoint(TRUNCATE)').fetchone()[0]
            mode = db.execute('PRAGMA journal_mode=DELETE').fetchone()[0]
        finally:
            db.close()
        require(busy == 0 and mode in ('delete', b'delete'), 'source_dirty', f'{path} could not be consolidated')
        for suffix in ('-wal', '-shm', '-journal'):
            require(not os.path.lexists(f'{copy}{suffix}'), 'source_dirty', f'{path}{suffix} remains')
        original = connect(found)
        try:
            original.execute('PRAGMA query_only=ON')
            before = table_facts(original)
        finally:
            original.close()
        after = read_database(copy, table_facts)
    except sqlite3.DatabaseError as error:
        raise Refused('integrity_failed', f'{path}: {error}') from error
    require(before == after, 'copy_incomplete', f'{path}: the copy differs from the card')
    return copy, {name: rows for name, (rows, _) in after.items() if not name.startswith('sqlite_')}


def read_database(path, read):
    db = connect(f'{path}')
    try:
        db.execute('PRAGMA query_only=ON')
        return read(db)
    finally:
        db.close()


def table_facts(db):
    """Row count and content digest of every table, and of the schema itself."""
    db.text_factory = lambda value: ('text', value)  # keeps TEXT apart from BLOB
    names = [name[1].decode() for name, in db.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
    queries = {name: 'SELECT * FROM "%s"' % name.replace('"', '""') for name in names}
    queries['sqlite_master'] = 'SELECT type,name,tbl_name,sql FROM sqlite_master'
    facts = {}
    for name, query in queries.items():
        digest, rows = hashlib.sha256(), 0
        for row in db.execute(query):
            digest.update(repr(row).encode() + b'\n')
            rows += 1
        facts[name] = rows, digest.hexdigest()
    return facts


def _text(db, query, *values):
    return [tuple(v.decode() if isinstance(v, bytes) else v for v in row) for row in db.execute(query, values)]


# ---- release, identity and ChirpStack checks

SAVED_IDS = ['APP_SENSORS', 'APP_ACTUATORS', 'APP_FIELD_TESTER', 'PROFILE_KIWI', 'PROFILE_STREGA', 'PROFILE_STREGA_GEN2',
             'PROFILE_LSN50', 'PROFILE_CLOVER', 'PROFILE_RAK10701', 'PROFILE_S2120', 'PROFILE_LORAIN', 'PROFILE_UC512',
             'PROFILE_SDI12']


def shipped_flows_sha256(data, eui, release):
    """The hash of flows.json without the values that a 0.9 start writes into it.

    node-red.init sets the client ID of the cloud broker and the address of a
    second broker, then writes the file as JSON.stringify(flows, null, 2).
    """
    try:
        flows = json.loads(data)
        for node in flows:
            for key, shipped in release['flowsStartFields'].get(node['id'], {}).items():
                if key == 'clientid':
                    require(node[key] in (shipped, f'device_{eui}'), 'source_release_mismatch', 'another MQTT client ID')
                node[key] = shipped
        return hashlib.sha256((json.dumps(flows, ensure_ascii=False, indent=2) + '\n').encode()).hexdigest()
    except (ValueError, KeyError, TypeError, AttributeError) as error:
        raise Refused('source_release_mismatch', f'flows.json is unreadable: {error}') from error


def check_release(source, cloud, farm, release):
    def last_migration(db):
        return _text(db, "SELECT MAX(version), SUM(status<>'applied') FROM schema_migrations")[0]
    require(cloud.options.get('firmware_version') == release['version'], 'source_release_mismatch', 'recorded version')
    flows = source.file('/srv/node-red/flows.json', required=True)
    eui = cloud.options.get('device_eui', '').upper()
    require(shipped_flows_sha256(flows.read_bytes(), eui, release) == release['flowsSha256'],
            'source_release_mismatch', 'flows.json differs from the release')
    try:
        found = read_database(farm, last_migration)
    except sqlite3.OperationalError as error:
        raise Refused('source_release_mismatch', f'no migration ledger: {error}') from error
    require(found == (release['lastMigration'], 0), 'source_release_mismatch', f'migration ledger ends at {found}')


def saved_ids(source, cloud):
    """The 13 IDs, equal in UCI and in the env file."""
    env = {}
    for line in source.file('/srv/node-red/.chirpstack.env', required=True).read_text('utf-8').splitlines():
        key, separator, value = line.strip().partition('=')
        if not separator or key.startswith('#'):
            continue
        require(key.strip() not in env, 'ids_missing', f'{key} is given twice in the env file')
        env[key.strip()] = re.sub(r'''^['"]|['"]$''', '', value.strip())
    require(env.get('CHIRPSTACK_API_URL') == 'http://localhost:8080', 'ids_missing', 'the ChirpStack address differs')
    ids = {}
    for name in SAVED_IDS:
        ids[name] = cloud.options.get(f'chirpstack_{name.lower()}', '')
        require(ids[name] and ids[name] == env.get(f'CHIRPSTACK_{name}'), 'ids_missing', name)
    return ids


def check_chirpstack(path, ids, acknowledged):
    """Rules 6, 7, 9, 10 and 12 of design 4.4. Return the LoraCloud applications."""
    apps = [value for name, value in ids.items() if name.startswith('APP_')]
    profiles = {value for name, value in ids.items() if name.startswith('PROFILE_')}

    def check(db):
        require(_text(db, 'PRAGMA integrity_check') == [('ok',)], 'integrity_failed', 'ChirpStack integrity_check')
        require(not _text(db, 'PRAGMA foreign_key_check'), 'integrity_failed', 'ChirpStack foreign_key_check')
        versions = [v for v, in _text(db, 'SELECT version FROM __diesel_schema_migrations ORDER BY version')]
        require(versions == CHIRPSTACK_MIGRATIONS, 'source_release_mismatch', f'ChirpStack migrations {versions}')
        rows = {row[0]: row[1:] for row in _text(
            db, 'SELECT id, supports_class_b, supports_class_c, supports_otaa, flush_queue_on_activate FROM device_profile')}
        require(all(row[1] == 0 for row in rows.values()), 'class_c_present', 'a profile supports Class C')
        require(all(row[0] == 0 for row in rows.values()), 'profile_unsafe', 'a profile supports Class B')
        require(not _text(db, "SELECT 1 FROM device WHERE enabled_class IS NULL OR enabled_class <> 'A' LIMIT 1"),
                'profile_unsafe', 'a device is outside Class A')
        require(not _text(db, 'SELECT 1 FROM multicast_group_queue_item LIMIT 1'),
                'water_pending', 'a multicast frame is queued')
        marks = ','.join('?' * len(apps))
        tenants = _text(db, f'SELECT tenant_id FROM application WHERE id IN ({marks})', *apps)
        require(len(set(apps)) == 3 and len(tenants) == 3 and len(set(tenants)) == 1 and tenants[0][0],
                'tenant_mismatch', 'the three applications do not share one tenant')
        require(profiles <= set(rows), 'ids_missing', 'a saved profile is not in ChirpStack')
        used = {p for p, in _text(db, f'SELECT DISTINCT device_profile_id FROM device WHERE application_id IN ({marks})', *apps)}
        for profile in profiles | used:
            require(profile in rows and rows[profile][2:] == (1, 1), 'profile_unsafe', 'a profile without OTAA or queue flush')
        return [a.lower() for a, in _text(
            db, "SELECT application_id FROM application_integration WHERE kind='LoraCloud' ORDER BY application_id")]

    try:
        lora_cloud = read_database(path, check)
    except sqlite3.DatabaseError as error:
        raise Refused('integrity_failed', f'ChirpStack: {error}') from error
    require(sorted(acknowledged) == lora_cloud, 'loracloud_unacknowledged', f'LoraCloud rows: {lora_cloud}')
    return lora_cloud


def gateway_eui(cloud, mac_suffix):
    eui = cloud.options.get('device_eui', '').upper()
    require(re.fullmatch('[0-9A-F]{16}', eui) is not None, 'eui_mismatch', 'no saved gateway EUI')
    provisional = eui in ('0101010101010101', '0' * 16, 'F' * 16) or eui[6:] == 'FFFE' + mac_suffix
    require(not provisional, 'eui_mismatch', 'the saved gateway EUI is provisional')
    return eui


def board_fact(source, operator):
    if operator:
        return {'macSuffix': operator.upper(), 'source': 'operator'}
    texts = [('hostname', 'chirpstack-', s.options.get('hostname', '')) for s in source.uci('system') if s.kind == 'system']
    texts += [('access_point', 'OSI-OS-', s.options.get('ssid', '')) for s in source.uci('wireless', False) if s.kind == 'wifi-iface']
    facts = []
    for kind, prefix, text in texts:
        found = re.fullmatch(prefix + '([0-9A-Fa-f]{6})', text)
        if found:
            facts.append({'macSuffix': found[1].upper(), 'source': kind})
    require(len({f['macSuffix'] for f in facts}) == 1, 'internal_error',
            'the card does not name its board clearly; read the eth0 MAC off the board and give --board-mac')
    return facts[0]


# ---- the staged upper folder

IMPORT_DIR = '/data/osi-import'
MANIFEST = f'{IMPORT_DIR}/manifest'
OLD_CHIRPSTACK = f'{IMPORT_DIR}/chirpstack-0.9.sqlite'
SETTINGS = f'{IMPORT_DIR}/settings'
TAILSCALE_STATE = '/etc/tailscale/tailscaled.state'
HOLDS = ['/etc/osi-import.hold', '/data/db/farming.db.osi-recovery']
PRIVATE_FOLDERS = {'/srv/node-red': 0o700, IMPORT_DIR: 0o700}


class Stage:
    """Files for the upper folder of the 1.0 card, owned by whoever runs this."""

    def __init__(self, root, image):
        self.root, self.image, self.paths = Path(root), image, []
        self.root.mkdir(mode=0o755)

    def _folder(self, path):
        if path == '/':
            return
        here = self.root / path[1:]
        if here.is_dir():
            return
        self._folder(os.path.dirname(path))
        # An upper folder replaces the owner and mode that the image shows.
        shipped = self.image.root / path[1:]
        mode = 0o755
        if os.path.lexists(shipped):
            info = shipped.lstat()
            require(stat.S_ISDIR(info.st_mode), 'internal_error', f'{path} is not a folder in the 1.0 image')
            mode = stat.S_IMODE(info.st_mode) & ~0o022
        here.mkdir()
        here.chmod(PRIVATE_FOLDERS.get(path, mode))

    def add(self, path, content, mode=0o600):
        require(path not in self.paths, 'internal_error', f'{path} would be written twice')
        self._folder(os.path.dirname(path))
        here = self.root / path[1:]
        if isinstance(content, bytes):
            here.write_bytes(content)
        else:
            shutil.copyfile(content, here)
            info = content.stat()  # Go compares the age of copied files with its own
            os.utime(here, ns=(info.st_atime_ns, info.st_mtime_ns))
        here.chmod(mode)
        self.paths.append(path)

    def add_from(self, source, path, required=False, mode=None, to=None):
        real = source.file(path, required)
        if real is not None:
            kept = stat.S_IMODE(real.lstat().st_mode) & 0o755
            self.add(to or path, real, kept if mode is None else mode)
        return real is not None


def build_stage(source, old_image, new_image, stage, scratch, options, report):
    """Check the captured card and fill the stage. Every problem is a Refused."""
    release = json.loads(RELEASE_FILE.read_text())
    db_entries = set(source.names('/data/db'))
    for marker in ('osi-account-link-config.json', 'farming.db.osi-recovery',
                   'farming.db.legacy-device-fk-repair.lock', 'farming.db.legacy-device-fk-writer-hold'):
        require(marker not in db_entries, 'source_dirty', f'unfinished operation: {marker}')
    cloud = named(source.uci('osi-server'), 'cloud')
    require(cloud is not None, 'source_dirty', 'no osi-server.cloud section')

    farm, farm_rows = consolidate(source, '/data/db/farming.db', scratch / 'farm')
    check_release(source, cloud, farm, release)
    radio = radio_rows = None
    if 'radio.db' in db_entries:
        source.file('/data/db/radio.db', required=True)
        radio, radio_rows = consolidate(source, '/data/db/radio.db', scratch / 'radio')
    chirpstack, chirpstack_rows = consolidate(source, '/srv/chirpstack/chirpstack.sqlite', scratch / 'chirpstack')
    board = board_fact(source, options.board_mac)
    eui = gateway_eui(cloud, board['macSuffix'])
    lora_cloud = check_chirpstack(chirpstack, saved_ids(source, cloud), options.ack_loracloud)
    settings = format_settings(network_settings(source, old_image, new_image))

    for hold in HOLDS:
        stage.add(hold, b'')
    stage.add('/data/db/farming.db', farm)
    if radio:
        stage.add('/data/db/radio.db', radio)
    stage.add('/srv/chirpstack/chirpstack.sqlite', chirpstack)
    stage.add(OLD_CHIRPSTACK, chirpstack)
    stage.add(SETTINGS, settings)
    _add_files(source, new_image, stage, cloud, report)

    uuid = read_database(farm, lambda db: _text(db, 'SELECT installation_uuid FROM installation_identity'))
    require(len(uuid) < 2, 'uuid_mismatch', 'more than one installation row')
    manifest = {
        'createdAt': datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
        'installationUuid': uuid[0][0] if uuid else None,
        'gatewayEui': eui,
        'sourceImageSha256': options.source_sha256,
        'sourceRelease': release['commit'],
        'boardFact': board,
        'files': [{'path': p, 'sha256': file_sha256(stage.root / p[1:]), 'size': (stage.root / p[1:]).stat().st_size}
                  for p in sorted(set(stage.paths) - set(HOLDS), key=str.encode)],
        'rowCounts': {'farm': farm_rows, 'radio': radio_rows, 'chirpstack': chirpstack_rows},
        'loraCloudAcknowledged': lora_cloud,
        'valveExceptions': options.valve_exceptions,
    }
    stage.add(MANIFEST, json.dumps(manifest, ensure_ascii=False, indent=1).encode())


# SX1302 boards whose GPS setting Concentratord 4.4.8 of 0.9 ignored. The one of 1.0, 4.7.2, opens /dev/ttyAMA0 for them:
# it stops when that fails, and sends beacons when there is a GPS.
GPS_IGNORED = {'dragino_pg1302', 'seeed_wm1302', 'waveshare_sx1302_lorawan_gateway_hat'}


def _add_files(source, new_image, stage, cloud, report):
    if not stage.add_from(source, '/srv/redis/dump.rdb'):
        report('Redis: no dump.rdb on the old card')
    stage.add_from(source, '/srv/node-red/.chirpstack.env', required=True, mode=0o600)
    stage.add_from(source, '/srv/node-red/flows.json', required=True)
    # Without a broker password 0.9 has nothing to store there.
    if not stage.add_from(source, '/srv/node-red/flows_cred.json', required=bool(cloud.options.get('mqtt_password')), mode=0o600):
        report('MQTT: no flows_cred.json on the old card')
    secret = '/data/db/osi_auth_token_secret'
    if not (stage.add_from(source, secret, mode=0o600)
            or stage.add_from(source, '/var/lib/node-red/.node-red/osi_auth_token_secret', mode=0o600, to=secret)):
        report('Login secret: not on the old card. Everyone logs in again.')
    stage.add_from(source, '/data/db/osi_session_refresh_v1', mode=0o600)

    for name in ('osi-server', 'chirpstack-mqtt-forwarder'):
        stage.add_from(source, f'/etc/config/{name}', required=True)
    sections = source.uci('chirpstack-concentratord')
    ignored = [s for s in sections if s.kind == 'sx1302' and s.options.get('model') in GPS_IGNORED and s.options.get('gnss') == '1']
    for section in ignored:
        section.options['gnss'] = '0'
        report(f'Radio: GPS was set for {section.options["model"]}, where 0.9 ignored it. It is switched off on the new card.')
    if ignored:
        stage.add('/etc/config/chirpstack-concentratord', format_uci(sections).encode())
    else:
        stage.add_from(source, '/etc/config/chirpstack-concentratord', required=True)
    sections = source.uci('chirpstack')
    removed = False
    for section in sections:
        if section.kind == 'api' and 'secret' in section.options:
            del section.options['secret']
            removed = True
    if removed:
        report('ChirpStack: an API secret was left out; 1.0 creates its own')
        stage.add('/etc/config/chirpstack', format_uci(sections).encode())
    else:
        stage.add_from(source, '/etc/config/chirpstack', required=True)

    shadow = {}
    for label, tree in (('old card', source), ('1.0 image', new_image)):
        shadow[label] = tree.file('/etc/shadow', required=True).read_bytes().splitlines(keepends=True)
        require(sum(line.startswith(b'root:') for line in shadow[label]) == 1, 'source_dirty', f'{label}: no root entry')
    root = next(line for line in shadow['old card'] if line.startswith(b'root:')).rstrip(b'\n') + b'\n'
    stage.add('/etc/shadow', b''.join(root if line.startswith(b'root:') else line for line in shadow['1.0 image']))
    for name in source.names('/etc/dropbear'):
        if name == 'authorized_keys' or re.fullmatch(r'dropbear_\w+_host_key', name):
            stage.add_from(source, f'/etc/dropbear/{name}', mode=0o600)

    # Only the state itself, to the path 1.0 uses. A non-empty state is what makes
    # 1.0 enable Tailscale, so an empty one stays behind, and so does any auth key.
    settings = named(source.uci('tailscale', required=False), 'settings')
    state = settings.options.get('state_file') if settings else None
    found = source.file(state or TAILSCALE_STATE)
    if found is not None and found.stat().st_size:
        stage.add(TAILSCALE_STATE, found)
        report('Tailscale: the state was copied. The old and the new card must never run together.')
    else:
        report('Tailscale: no state on the old card; it stays off on the new one')

    media = cloud.options.get('journal_media_root') or '/data/journal-media'
    require(media == os.path.normpath(media) and media.startswith(('/data/', '/srv/')), 'internal_error', 'odd media folder')
    count = _add_folder(source, stage, media)
    report(f'Media files copied: {count}')
    for path in ('/data/osi-sync', '/data/osi-sync-witness'):
        report(f'{path}: ' + ('left on the old card' if source.resolve(path) else 'not on the old card'))
    for folder in ('/data', '/data/db'):
        carried = {p[len(folder) + 1:].split('/')[0] for p in stage.paths if p.startswith(folder + '/')}
        left = sorted(set(source.names(folder)) - carried)
        report(f'Entries outside the copy list in {folder}: {left!r}')
    left = [n for n in source.names('/etc/config') if f'/etc/config/{n}' not in stage.paths]
    report('Configuration left on the old card: ' + ', '.join(left))


def _add_folder(source, stage, path):
    count = 0
    for name in source.names(path):
        child = f'{path}/{name}'
        if _is_dir(source, child):
            require(not (source.resolve(path) / name).is_symlink(), 'source_dirty', f'a linked folder: {child}')
            count += _add_folder(source, stage, child)
        else:
            stage.add_from(source, child, required=True)
            count += 1
    return count

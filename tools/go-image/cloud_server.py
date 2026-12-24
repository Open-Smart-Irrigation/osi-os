"""An isolated stand-in for OSI Server over HTTPS, for one gateway and one run.

It speaks the REST calls edge/go/cmd/osi-edge makes: account link, bootstrap,
events, pending commands and command answers. Key, certificate, token and
passwords are made at run time and are never logged. It listens on the host's
loopback only; the guest reaches it as https://192.0.2.100 through relay.py.
"""
import base64
import ctypes
import ctypes.util
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import shutil
import ssl
import subprocess
import threading
import time

ADDRESS = '192.0.2.100'
URL = f'https://{ADDRESS}'
MAX_BODY = 32 << 20


def remove_all(*paths):
    """Remove files and folders, each one whatever happens to the others; the first error, or None."""
    first = None
    for path in paths:
        try:
            shutil.rmtree(path) if path.is_dir() else path.unlink(missing_ok=True)
        except OSError as error:
            first = first or error
    return first


def make_certificates(folder):
    """A test authority and a certificate for ADDRESS; (authority PEM, chain file, key file)."""
    folder = Path(folder)
    folder.mkdir(mode=0o700)
    # The guest has no clock chip and no time server, so its date can be old. Only "openssl ca" sets the first day in
    # every OpenSSL 3; "req -not_before" needs 3.4, and Ubuntu 24.04 has 3.0.
    work = folder/'work'
    work.mkdir()
    (work/'index').touch()
    (work/'conf').write_text(f"""[ca]
default_ca = test
[test]
database = {work}/index
new_certs_dir = {work}
serial = {work}/serial
default_md = sha256
policy = names
[names]
commonName = supplied
[authority]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign
subjectKeyIdentifier = hash
[server]
basicConstraints = critical,CA:FALSE
extendedKeyUsage = serverAuth
subjectAltName = IP:{ADDRESS}
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
""")
    try:
        for name, kind, signer in (('ca', 'authority', ['-selfsign']), ('server', 'server', ['-cert', folder/'ca.pem'])):
            for command in (['req', '-new', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes',
                             '-subj', f'/CN=OSI gate test {kind}', '-keyout', folder/f'{name}.key', '-out', work/'request'],
                            ['ca', '-batch', '-notext', '-rand_serial', '-config', work/'conf', '-extensions', kind, *signer,
                             '-keyfile', folder/'ca.key', '-startdate', '20240101000000Z', '-enddate', '20400101000000Z',
                             '-in', work/'request', '-out', folder/f'{name}.pem']):
                subprocess.run(['openssl', *command], check=True, capture_output=True)
    except BaseException as error:
        # Nobody uses the server's key then, and the caller removes it only after a run.
        left = remove_all(folder/'ca.key', folder/'server.key', work)
        if left:
            error.add_note(f'not removed: {left}')
        raise
    # The folder is evidence: the authority's key must not stay in it.
    left = remove_all(folder/'ca.key', work)
    if left:
        remove_all(folder/'server.key')
        raise left
    return (folder/'ca.pem').read_bytes(), folder/'server.pem', folder/'server.key'


CRYPT = threading.Lock()


def bcrypt(text, salt):
    """The host's crypt(), which keeps its answer in one static buffer; '' when it refuses."""
    with CRYPT:
        crypt = ctypes.CDLL(ctypes.util.find_library('crypt') or 'libcrypt.so.2').crypt
        crypt.restype = ctypes.c_char_p
        out = (crypt(text.encode(), salt.encode()) or b'').decode()
    return out if out.startswith('$2') else ''


def verifier_subject(password, installation):
    """What verifier version 2 hashes (edge/go/internal/auth/identity.go, VerifierSubject)."""
    return f'{password}::{installation.strip().lower()}'


def offline_verifier(password, installation):
    """The hash osi-edge checks a login of the linked account against."""
    plain = b'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'
    own = b'./ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789'
    salt = base64.b64encode(os.urandom(16)).rstrip(b'=').translate(bytes.maketrans(plain, own)).decode()
    return bcrypt(verifier_subject(password, installation), '$2b$10$' + salt)


class CloudServer:
    username = 'gate-cloud'

    def __init__(self, folder):
        self.password, self.token = secrets.token_urlsafe(18), secrets.token_urlsafe(32)
        self.ca_pem, chain, key = make_certificates(folder)
        self.lock = threading.Lock()
        self.requests = []       # {'at', 'method', 'path', 'status'}; no bodies, no headers
        self.links = []          # the link requests without their password
        self.commands = {}       # id -> command, delivered at every poll until answered
        self.acks = []           # every answer received, in order
        self.tls_failures = 0
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(chain, key)
        cloud = self

        class Server(ThreadingHTTPServer):
            daemon_threads = True

            def finish_request(self, request, client_address):
                # In the connection's own thread: a client that never speaks holds up nobody.
                request.settimeout(60)
                try:
                    request = context.wrap_socket(request, server_side=True)
                except OSError:
                    with cloud.lock:
                        cloud.tls_failures += 1
                    return
                with request:
                    self.RequestHandlerClass(request, client_address, self)

            def handle_error(self, request, client_address):
                pass

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def log_message(self, *args):
                pass

            def do(self):
                length = int(self.headers.get('Content-Length') or 0)
                raw = self.rfile.read(length) if 0 < length <= MAX_BODY else b''
                try:
                    body = json.loads(raw) if raw else {}
                except ValueError:
                    body = {}
                path = self.path.partition('?')[0]
                status, reply = cloud.answer(self.command, path, body, self.headers.get('Authorization'))
                with cloud.lock:
                    cloud.requests.append({'at': time.time(), 'method': self.command, 'path': path, 'status': status})
                data = json.dumps(reply).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = do

        self.httpd = Server(('127.0.0.1', 0), Handler)
        self.port = self.httpd.server_port
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.httpd.shutdown()
        self.httpd.server_close()

    def queue(self, kind, payload, **outer):
        """Leave one command for the gateway; its id.

        outer are fields beside the payload. osi-edge answers a valve command only
        with eventUuid, effectKey and the lease fields there.
        """
        with self.lock:
            number = 1000 + len(self.commands) + len(self.acks) + 1
            self.commands[number] = {'commandId': number, 'commandType': kind, 'payload': payload, **outer}
        return number

    def answers(self, number):
        with self.lock:
            return [a for a in self.acks if str(a.get('commandId')) == str(number)]

    def write_log(self, path):
        with self.lock:
            Path(path).write_text(json.dumps({'tls_failures': self.tls_failures, 'requests': self.requests},
                                             indent=1) + '\n')

    def seen(self, method, path):
        with self.lock:
            return sum(r['method'] == method and r['path'].endswith(path) and r['status'] == 200 for r in self.requests)

    def answer(self, method, path, body, authorization):
        if (method, path) == ('POST', '/auth/local-sync'):
            return self.link(body)
        if authorization != f'Bearer {self.token}':
            return 401, {'message': 'not linked'}
        if method == 'GET' and path.startswith('/api/v1/sync/gateways/') and path.endswith('/pending-commands'):
            with self.lock:
                return 200, {'commands': list(self.commands.values())}
        if method == 'POST' and path.startswith('/api/v1/sync/gateways/') and path.endswith('/command-acks'):
            return self.acknowledge(body)
        if (method, path) == ('POST', '/api/v1/sync/edge/bootstrap'):
            return 200, {'success': True}
        if (method, path) == ('POST', '/api/v1/sync/edge/events'):
            return 200, {'results': [{'eventUuid': e.get('eventUuid') or e.get('event_uuid'), 'status': 'APPLIED'}
                                     for e in body.get('events', []) if isinstance(e, dict)]}
        return 404, {'message': 'the test server has no such route'}

    def link(self, body):
        if body.get('username') != self.username or body.get('password') != self.password:
            return 401, {'message': 'wrong account'}
        installation = body.get('installationUuid')
        if not isinstance(installation, str) or not installation:
            return 400, {'message': 'no installation identity'}
        with self.lock:
            self.links.append({k: v for k, v in body.items() if k != 'password'})
        return 200, {
            'username': self.username, 'userId': 7, 'token': self.token,
            'syncTokenExpiresAt': int((time.time() + 90 * 86400) * 1000),
            'offlineVerifier': offline_verifier(self.password, installation), 'offlineVerifierVersion': 2,
            'installationUuid': installation,
            'mqttPassword': secrets.token_urlsafe(18), 'mqttBrokerUrl': f'wss://{ADDRESS}/mqtt',
            'claimedDevices': [], 'skippedDevices': [], 'supportedSyncCapabilities': []}

    def acknowledge(self, body):
        results = []
        with self.lock:
            for ack in body.get('acks', []):
                number = ack.get('commandId')
                self.acks.append(ack)
                known = self.commands.pop(int(number), None) if str(number).isdigit() else None
                again = known is None and sum(str(a.get('commandId')) == str(number) for a in self.acks) > 1
                results.append({'commandId': number, 'status': 'ACKED' if known or again else 'UNKNOWN'})
        return 200, {'results': results}

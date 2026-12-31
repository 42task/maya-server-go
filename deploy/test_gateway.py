"""Run an isolated, real-TLS gateway drill. Requires Docker Compose, Go and OpenSSL."""
import json
import os
from pathlib import Path
import secrets
import subprocess as sp
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
DEPLOY = ROOT / 'deploy'
PROJECT = 'maya-drill-' + secrets.token_hex(5)
HAP = DEPLOY / 'compose.gateway.yml'
PYTHON = 'python:3.12-slim-bookworm'
TRAEFIK = 'traefik:v3.6'
NETWORK = PROJECT + '-net'
HOST = 'g.4mr.cn'
containers = {}


def run(*cmd, stdin=None, env=None, cwd=None):
    return sp.run(cmd, input=stdin, text=True, check=True, stdout=sp.PIPE,
                  env=env, cwd=cwd).stdout.strip()


def docker(*args, **kwargs):
    return run('docker', *args, **kwargs)


def start(name, *args, aliases=()):
    alias_args = [arg for alias in aliases for arg in ('--network-alias', alias)]
    containers[name] = docker('run', '--network', NETWORK, '--name', PROJECT + '-' + name,
                              '--network-alias', name, *alias_args, '-d', *args)
    return containers[name]


def address(container):
    return docker('inspect', '-f', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', container)


def certificate(work, host):
    (work / 'ext').write_text(f'subjectAltName=DNS:{host}\nextendedKeyUsage=serverAuth\n')
    run('openssl', 'req', '-new', '-newkey', 'rsa:2048',
        '-nodes', '-subj', '/CN=' + host, '-keyout', host + '.key', '-out', 'leaf.csr', cwd=work)
    run('openssl', 'x509', '-req', '-in', 'leaf.csr', '-CA', 'ca.crt', '-CAkey', 'ca.key',
        '-CAcreateserial', '-out', host + '.crt', '-days', '1', '-extfile', 'ext', cwd=work)


def router(work, host, rule, upstream, front=False):
    name = host.split('.')[0]
    target = {'loadBalancer': {'servers': [{'url': 'http://' + upstream + ':8080'}]}}
    routes = {'maya': {'rule': rule, 'service': 'maya', 'tls': {}, 'priority': 110}}
    services = {'maya': target}
    if front:
        routes['original'] = {'rule': 'Host(`g.4mr.cn`)', 'service': 'original', 'tls': {}}
        services['original'] = {'loadBalancer': {'servers': [{'url': 'http://probe:8000'}]}}
    else:
        routes['inject'] = {'rule': '(' + rule + ') && Header(`X-Drill`, `yes`)',
                            'priority': 200, 'tls': {}, 'service': 'failure', 'middlewares': ['which']}
        services['failure'] = {'loadBalancer': {'servers': [{'url': 'http://probe:8000'}]}}
    cfg = {'http': {'routers': routes, 'services': services, 'middlewares':
                    {'which': {'headers': {'customRequestHeaders': {'X-Node': name}}}}},
           'tls': {'certificates': [{'certFile': '/cert.crt', 'keyFile': '/cert.key'}]}}
    source = work / (name + '.json')
    source.write_text(json.dumps(cfg))
    start(name, '-v', f'{source}:/routes.yml:ro', '-v', f'{work}/{host}.crt:/cert.crt:ro',
          '-v', f'{work}/{host}.key:/cert.key:ro', TRAEFIK, '--providers.file.filename=/routes.yml',
          '--entrypoints.websecure.address=:443', '--log.level=ERROR', aliases=[host])


# The mock handles only test fault injection and the existing frontend's catch-all route.
FIXTURE = """
from http.server import BaseHTTPRequestHandler, HTTPServer
class Fault(BaseHTTPRequestHandler):
    seen = {}
    def log_message(self, *args): pass
    def do_GET(self):
        if self.headers.get('X-Drill') != 'yes':
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'original')
            return
        size = int(self.headers.get('Content-Length', 0))
        body = self.rfile.read(size)
        nodes = self.seen.setdefault(self.path, [])
        nodes.append(self.headers['X-Node'])
        status = int(self.headers['X-Status']) if len(nodes) == 1 else 200
        self.send_response(status)
        self.end_headers()
        self.wfile.write(('|'.join([','.join(nodes), self.headers['Host'], self.headers['X-Maya-Client-IP'],
                                    self.path, body.decode()])).encode())
    do_POST = do_PATCH = do_DELETE = do_GET
HTTPServer(('0.0.0.0', 8000), Fault).serve_forever()
"""

REQUEST = """
import ssl, json, http.client, sys
ctx = ssl.create_default_context(cafile='/ca.crt')
def call(path='/api/health', host='g.4mr.cn', method='GET', body=None, headers={}):
    conn = http.client.HTTPSConnection(host, context=ctx, timeout=6)
    conn.request(method, path, body, headers)
    r = conn.getresponse()
    result = r.status, r.read().decode()
    conn.close()
    return result
def samples(n):
    result = []
    for i in range(n):
        status, content = call()
        if status == 200:
            data = json.loads(content)
            assert data['ok']
            result.append(data['gitCommit'][0])
        else: result.append(str(status))
    return result
"""


def client(code):
    return docker('exec', '-i', containers['probe'], 'python', '-', stdin=REQUEST + code)


def wait_for(values, attempts=40):
    last = ''
    for _ in range(attempts):
        try:
            last = client('print(",".join(samples(4)))')
            if set(last.split(',')) == set(values):
                return
        except sp.CalledProcessError:
            pass
        time.sleep(1)
    raise RuntimeError(f'expected {values}, last samples {last}')


def drill(work, compose, env):
    (work / 'root.cfg').write_text('[req]\ndistinguished_name=dn\nx509_extensions=ca\n[dn]\n[ca]\nbasicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign,cRLSign\n')
    run('openssl', 'req', '-config', 'root.cfg', '-x509', '-newkey', 'rsa:2048', '-nodes',
        '-subj', '/CN=Ephemeral gateway drill', '-days', '1', '-keyout', 'ca.key', '-out', 'ca.crt', cwd=work)
    for host in (HOST, 'g0.4mr.cn', 'g1.4mr.cn'):
        certificate(work, host)
    override = work / 'local.json'
    override.write_text(json.dumps({'services': {'gateway': {
        'volumes': [f'{work}/ca.crt:/etc/ssl/certs/ca-certificates.crt:ro']}}}))
    cfg = json.loads(docker(*compose, 'config', '--format', 'json', env=env))['services']['gateway']
    assert cfg['labels']['traefik.enable'] == 'false'
    assert cfg['networks'].keys() == {'proxy'}
    assert json.loads(docker(*compose, 'config', '--format', 'json', env=env))['networks']['proxy']['name'] == NETWORK
    assert 'ports' not in cfg
    # The front route is simulated by a local Traefik file provider. No daemon socket is mounted.
    front_rule = cfg['labels']['traefik.http.routers.maya-gateway.rule']
    docker(*compose, 'up', '-d', env=env)
    gateway = docker(*compose, 'ps', '-q', 'gateway', env=env)
    containers['edge'] = gateway
    ip = address(gateway)
    assert ip
    password = secrets.token_hex(18)
    mysql = start('mysql', '-e', 'MYSQL_DATABASE=maya', '-e', 'MYSQL_ROOT_PASSWORD=' + password, 'mysql:8.4')
    start('redis', 'redis:8.4', 'redis-server', '--appendonly', 'no', '--save', '')
    probe = start('probe', '-v', f'{work}/ca.crt:/ca.crt:ro', PYTHON, 'python', '-c', FIXTURE)
    params = dict(env, MAYA_GATEWAY_IP=ip, MYSQL_PASSWORD=password, MYSQL_HOST='mysql', MYSQL_USER='root',
                  REDIS_URL='redis://redis:6379', WECHAT_APP_SECRET='drill', MAYA_TLS_HOST='g0.4mr.cn')
    api = json.loads(docker('compose', '--env-file', '/dev/null', '-f', DEPLOY / 'compose.go.yml',
                            'config', '--format', 'json', env=params))['services']['maya-go']
    node_rule = api['labels']['traefik.http.routers.maya-go.rule']
    flags = ['-v', f'{work}/maya-api:/maya-api:ro', '-v', f'{ROOT}/apps/api/database:/database:ro',
             '-e', 'DATABASE_DIR=/database', '-e', 'WECHAT_APP_ID=wx1111111111111111']
    for key in ['MYSQL_HOST','MYSQL_USER','MYSQL_PASSWORD','MYSQL_DATABASE','WECHAT_APP_SECRET',
                'REDIS_URL','TRUST_PROXY','PUBLIC_ORIGIN','ADDITIONAL_PUBLIC_ORIGINS','MAYA_GATEWAY_IP']:
        flags.extend(['-e', f"{key}={api['environment'][key]}"])
    for _ in range(75):
        if docker('exec', mysql, 'sh', '-c',
                  'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -h127.0.0.1 -sNe "SELECT 1" 2>/dev/null || true') == '1':
            break
        time.sleep(1)
    else:
        raise RuntimeError('disposable MySQL did not become ready')
    print('Initializing disposable shared MySQL and Redis', flush=True)
    docker('run', '--rm', '--network', NETWORK, *flags, 'alpine:3.20', '/maya-api', '-migrate')
    if 'MAYA_DRILL_SQL_DIR' in os.environ:
        for sql in ['039-gb-nintendo-life.sql','040-gb-admin-rating.sql']:
            assert (Path(os.environ['MAYA_DRILL_SQL_DIR']) / sql).read_bytes() == (ROOT / 'apps/api/database' / sql).read_bytes()
        print('Verified Node migrations 039 and 040 match the applied Go schema', flush=True)
    for i in ('0','1'):
        start('api' + i, *flags, '-e', 'GIT_COMMIT=' + i*40, 'alpine:3.20', '/maya-api', '-serve-only')
        router(work, 'g' + i + '.4mr.cn', node_rule, 'api' + i)
    router(work, HOST, front_rule, 'gateway', front=True)
    time.sleep(3)
    wait_for(['0','1'])
    print(client("""
s = samples(20)
assert s.count('0') == s.count('1') == 10, s
print('Healthy distribution', s.count('0'), s.count('1'))
for path in ['/', '/gb', '/health', '/version.json', '/mud/', '/bind-extra', '/api']:
    assert call(path) == (200, 'original'), path
for host in ['g0.4mr.cn','g1.4mr.cn']:
    assert call('/health', host)[0] == 200
    assert call('/health', host, headers={'Host':'g.4mr.cn'})[0] in (403,404,421)
assert 'leqi-manufacturing' in call('/api/v1/games')[1]
assert '扫码绑定' in call('/bind?ticket=drill')[1]
assert call('/api/v1/me')[0] == 401
for route in ['/admin/gb/library', '/admin/gb/personal/library', '/gb/games?sort=nintendoLife',
              '/games/pocket-gb/gb/games?sort=nintendoLife']:
    assert call('/api/v1'+route)[0] == 401, route
assert call('/api/v1/admin/gb/rating', method='POST', body='{}',
            headers={'Origin':'https://g.4mr.cn', 'Content-Type':'application/json'})[0] == 401
assert call('/api/v1/admin/mistbell')[0] == 410
challenge = '/api/v1/admin/auth/challenges'
headers = {'Origin':'https://g1.4mr.cn','Content-Type':'application/json'}
assert call(challenge, method='POST', body='{}', headers=headers)[0] == 403
headers['Origin'] = 'https://g.4mr.cn'
conn = http.client.HTTPSConnection('g.4mr.cn', context=ctx, timeout=6)
conn.request('POST', challenge, '{}', headers)
reply = conn.getresponse()
assert reply.status == 200, reply.status
cookie = reply.getheader('Set-Cookie')
assert all(x in cookie for x in ['Secure', 'HttpOnly', 'SameSite=Strict']) and 'Domain=' not in cookie
key = json.loads(reply.read())['id']
conn.close()
assert call(challenge + '/' + key, headers={'Cookie': cookie.split(';')[0]})[0] == 200
print('Routes, direct nodes, origin and status checks passed')
"""), flush=True)
    print(client(f'peer = "{address(probe)}"\n' + """
for i,(code,method,signed,retry) in enumerate([
    (502,'GET',False,True), (503,'GET',False,True), (504,'GET',False,True),
    (401,'GET',False,False), (403,'GET',False,False), (429,'GET',False,False),
    (503,'GET',True,False), (502,'POST',False,False), (503,'PATCH',False,False),
    (504,'DELETE',False,False), (500,'GET',False,False)]):
    path = '/api/v1/games?z=%2F&x=1&x=' + str(i)
    headers = {'X-Drill':'yes','X-Status':str(code), 'X-Maya-Client-IP':'192.0.2.90',
               'X-Forwarded-For':'192.0.2.91'}
    if signed: headers['X-Device-Signature'] = 'drill'
    body = '' if method == 'GET' else '{"drill":true}'
    status, detail = call(path,method=method,headers=headers,body=body)
    assert status == (200 if retry else code), (status,detail,i)
    nodes,host,ip,uri,payload = detail.split('|')
    assert (host,ip,uri,payload) == ('g.4mr.cn',peer,path,body), detail
    assert (nodes in ('g0,g1','g1,g0') if retry else nodes in ('g0','g1')), nodes
print('11 retry and single-dispatch cases passed, including request IP, body and URI')
"""), flush=True)
    outage(work, node_rule)


def check_standby(want):
    outcome = client('''
seen = []
for i in range(8):
    conn = http.client.HTTPConnection("gateway", 8081, timeout=6)
    conn.request("GET", "/api/health", headers={"Host":"g.4mr.cn","X-Forwarded-For":"192.0.2.10"})
    r = conn.getresponse()
    seen.append(json.loads(r.read())["gitCommit"][0] if r.status == 200 else "?")
    conn.close()
print("".join(seen))
''')
    assert outcome == want * 8, outcome


def outage(work, node_rule):
    # A second listener is private to the drill. Preserve the approved TCP source IP.
    docker('exec', '-d', '-e', 'G1_MODE=standby', containers['edge'], 'sh', '-ec',
           "sed 's/bind :8080/bind :8081/' /tmp/maya.cfg >/tmp/standby.cfg && exec haproxy -db -f /tmp/standby.cfg")
    time.sleep(13)
    check_standby('0')
    docker('stop', '-t', '1', containers['api0'])
    wait_for(['1'])
    assert client("print(samples(8).count('1'))") == "8"
    time.sleep(10)
    check_standby('1')
    print('B0 down, B1 served 8/8 in both modes', flush=True)
    docker('start', containers['api0'])
    wait_for(['0', '1'])
    time.sleep(5)
    check_standby('0')
    print('Standby mode: B0 primary, takeover and automatic return passed', flush=True)
    before = address(containers['g1'])
    docker('rm', '-f', containers.pop('g1'))
    start('hold', 'alpine:3.20', 'sleep', '300')
    wait_for(['0'])
    router(work, 'g1.4mr.cn', node_rule, 'api1')
    assert address(containers['g1']) != before
    wait_for(['0','1'], attempts=80)
    print('B1 returned with a different IP without a gateway restart', flush=True)
    docker('stop', '-t', '1', containers['api0'], containers['api1'])
    wait_for(['503'])
    assert client("print(call('/')[1])") == 'original'
    print('Both offline: 503, frontend intact', flush=True)
    docker('start', containers['api0'], containers['api1'])
    wait_for(['0','1'])
    print('Both recovered', flush=True)


def main():
    env = {k:v for k,v in os.environ.items() if not k.startswith(('MAYA_', 'TRAEFIK_', 'COMPOSE_'))}
    env.update(TRAEFIK_NETWORK=NETWORK, MAYA_GATEWAY_ACTIVE='false')
    with tempfile.TemporaryDirectory(prefix=PROJECT) as d:
        work = Path(d).resolve()
        arch = docker('version', '--format', '{{.Server.Arch}}')
        run('go', 'build', '-mod=readonly', '-tags', 'nodynamic', '-trimpath', '-o', work / 'maya-api', '.',
            cwd=ROOT / 'apps/api-go', env=dict(env, CGO_ENABLED='0', GOOS='linux', GOARCH=arch))
        compose = ['compose', '--env-file', '/dev/null', '-p', PROJECT, '-f', HAP, '-f', work / 'local.json']
        docker('network', 'create', '--internal', NETWORK)
        try:
            drill(work, compose, env)
        except Exception:
            for name, cid in containers.items():
                if name in ('edge','g','g0','g1','api0','api1'):
                    print(name, flush=True)
                    sp.run(['docker', 'logs', '--tail', '10', cid], check=False)
            raise
        finally:
            if (work / 'local.json').exists():
                sp.run(['docker', *compose, 'down', '-t', '1'], env=env, check=False)
            owned = [cid for key,cid in containers.items() if key != 'edge']
            if owned:
                docker('rm', '-fv', *owned)
            docker('network', 'rm', NETWORK)


if __name__ == '__main__':
    main()

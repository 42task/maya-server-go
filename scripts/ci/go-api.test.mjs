import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { checkNodes, current, probe, publish } from './go-api.mjs';

delete process.env.GITHUB_OUTPUT;
delete process.env.GITHUB_STEP_SUMMARY;
const sha = 'a'.repeat(40);
const other = 'b'.repeat(40);
const digest = 'sha256:' + 'c'.repeat(64);
const repo = 'hkccr.ccs.tencentyun.com/gdgeek/maya-api-go';
const env = { GITHUB_REPOSITORY: '42task/maya-server-go', GITHUB_REF: 'refs/heads/publish',
  GITHUB_EVENT_NAME: 'push', GITHUB_SHA: sha, GO_IMAGE_DIGEST: digest };

function fixture({ head = sha, revision = sha, arch = 'amd64', actual = digest, missing = false } = {}) {
  const writes = [];
  const run = (command, args) => {
    if (command === 'git' && args[0] === 'rev-parse') return { stdout: sha };
    if (command === 'git' && args[0] === 'ls-remote') {
      assert.equal(args.at(-1), env.GITHUB_REF);
      return { stdout: head + '\t' + env.GITHUB_REF };
    }
    assert.equal(command, 'docker');
    const prefix = args.slice(0, 3).join(' ');
    if (prefix === 'buildx imagetools inspect') {
      assert.equal(args[3], writes.length ? writes.at(-1)[2] : repo + ':sha-' + sha);
      if (missing) return { status: 1, stderr: 'manifest unknown' };
      return { status: 0, stdout: actual };
    }
    if (args[0] === 'pull') {
      assert.deepEqual(args, ['pull', '--platform', 'linux/amd64', repo + '@' + digest]);
      return { status: 0 };
    }
    if (args[0] === 'image' && args[1] === 'inspect') {
      assert.equal(args[2], repo + '@' + digest);
      return { stdout: JSON.stringify({ Os: 'linux', Architecture: arch,
        Config: { Labels: { 'org.opencontainers.image.revision': revision } } }) };
    }
    if (prefix === 'buildx imagetools create') {
      writes.push(args.slice(3));
      return { status: 0 };
    }
    assert.fail('unexpected command');
  };
  return { run, writes };
}

test('Go workflow builds only the API after verification and serializes publication', async () => {
  const yml = await readFile(new URL('../../.github/workflows/go-api.yml', import.meta.url), 'utf8');
  assert.equal(yml.match(/branches: \[main, develop, publish\]/g)?.length, 2);
  assert.ok(yml.includes("github.repository == '42task/maya-server-go'"));
  assert.ok(yml.includes("github.ref == 'refs/heads/publish'"));
  assert.match(yml, /needs: verify/);
  assert.match(yml, /group: maya-api-go-release\s+cancel-in-progress: false/);
  assert.match(yml, /TEST_NODE_INTEROP: "1"/);
  assert.match(yml, /go test -tags nodynamic -count=1 -race/);
  assert.match(yml, /context: apps\s+file: apps\/api-go\/Dockerfile/);
  assert.equal(yml.match(/docker\/build-push-action/g)?.length, 1);
  assert.ok(yml.includes('tags: ' + repo + ':sha-${{ github.sha }}'));
  assert.doesNotMatch(yml, /maya-admin|maya-api:|redeploy\.mjs|images\.mjs/);
  assert.match(yml, /vars\.MAYA_GO_VERIFY_NODES == 'true'/);
});

test('interoperability uses a pinned source checkout only in verify and compares the shared SQL', async () => {
  const yml = await readFile(new URL('../../.github/workflows/go-api.yml', import.meta.url), 'utf8');
  const [verify, release] = yml.split('\n  publish:\n');
  assert.match(verify, /repository: 42task\/maya-server\s+ref: 5b98b72ccfa107e38f7267644e927812c7e02916\s+path: \.baseline/);
  assert.ok(verify.includes('sparse-checkout: /apps/api/'));
  assert.ok(verify.includes('cmp "$source_api/database/037-gb-play-sessions.sql" apps/api/database/037-gb-play-sessions.sql'));
  const copied = verify.indexOf('cp -R "$source_api/src" apps/api/');
  assert.ok(copied > 0 && copied < verify.indexOf('pnpm --dir apps/api install'));
  assert.doesNotMatch(verify, /cp .*database/);
  assert.doesNotMatch(release, /\.baseline|pnpm|source_api/);
});

test('Go image publication denies the Node repo, PRs and verification-only branches before commands', () => {
  for (const patch of [{ GITHUB_REF: 'refs/heads/main' }, { GITHUB_REF: 'refs/heads/develop' },
    { GITHUB_REPOSITORY: '42task/maya-server' }, { GITHUB_REPOSITORY: 'fork/maya-server-go' },
    { GITHUB_EVENT_NAME: 'pull_request' }, { GITHUB_SHA: 'abc' }]) {
    assert.throws(() => current({ ...env, ...patch }, () => assert.fail('command attempted')), /may publish|SHA/);
  }
  assert.equal(probe(env, fixture({ missing: true }).run), null);
  assert.equal(probe(env, fixture().run), digest);
});

test('Go publish and latest update only for the verified digest and current head', () => {
  for (const opts of [{ revision: other }, { arch: 'arm64' }, { actual: 'sha256:' + 'd'.repeat(64) }]) {
    const f = fixture(opts);
    assert.throws(() => publish(env, f.run), /platform|digest/);
    assert.deepEqual(f.writes, []);
  }
  const stale = fixture({ head: other });
  assert.equal(publish(env, stale.run), false);
  assert.deepEqual(stale.writes, []);
  const fresh = fixture();
  assert.equal(publish(env, fresh.run), true);
  assert.deepEqual(fresh.writes, ['publish', 'latest'].map(tag =>
    ['--prefer-index=false', '--tag', repo + ':' + tag, repo + '@' + digest]));
});

test('both healthy Go nodes must report one identical revision in the same round', async () => {
  const urls = [];
  const options = { attempts: 3, wait: async () => {}, request: async (url, args) => {
    urls.push(url);
    const ok = args.redirect === 'error' && args.cache === 'no-store' && urls.length !== 2;
    return Response.json({ ok, gitCommit: urls.length === 3 ? other : sha });
  } };
  assert.equal(await checkNodes(sha, options), true);
  assert.deepEqual(urls, Array(3).fill(['https://g0.4mr.cn/health', 'https://g1.4mr.cn/health']).flat());
  await assert.rejects(checkNodes(sha, { attempts: 1, request: async () => Response.error() }), /unverified/);
});

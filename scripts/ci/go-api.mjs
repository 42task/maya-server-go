import { setTimeout as sleep } from 'node:timers/promises';
import { execute, fail, imageDigest, output, sourceRevision, summary } from './lib.mjs';
import { registryDigest } from './images.mjs';

const repository = 'hkccr.ccs.tencentyun.com/gdgeek/maya-api-go';
const branch = 'refs/heads/publish';
const endpoints = ['https://g0.4mr.cn/health', 'https://g1.4mr.cn/health'];

function checkout(env, run) {
  const sha = sourceRevision(env.GITHUB_SHA);
  if (env.GITHUB_REPOSITORY !== '42task/maya-server-go' || env.GITHUB_REF !== branch ||
      !['push', 'workflow_dispatch'].includes(env.GITHUB_EVENT_NAME))
    throw new Error('Only 42task/maya-server-go publish may publish Go images');
  if (run('git', ['rev-parse', 'HEAD']).stdout.trim() !== sha)
    throw new Error('Go API source checkout differs from the requested revision');
  return sha;
}

export function current(env = process.env, run = execute) {
  const sha = checkout(env, run);
  const result = run('git', ['ls-remote', '--exit-code', 'origin', branch]).stdout.trim();
  const [head, ref] = result.split(/\s+/);
  if (ref !== branch) throw new Error('Unable to confirm the publish branch');
  if (sourceRevision(head) === sha) return true;
  summary('Skipped superseded Go API release ' + sha + '. No release tags were changed.');
  return false;
}

export function probe(env = process.env, run = execute) {
  const sha = checkout(env, run);
  const digest = registryDigest(repository + ':sha-' + sha, { allowMissing: true, run });
  output('exists', digest !== null);
  output('digest', digest || '');
  return digest;
}

export function publish(env = process.env, run = execute) {
  const sha = checkout(env, run);
  const digest = imageDigest(env.GO_IMAGE_DIGEST);
  const tag = repository + ':sha-' + sha;
  if (registryDigest(tag, { run }) !== digest)
    throw new Error('Go API immutable tag digest differs from build output');
  const image = repository + '@' + digest;
  run('docker', ['pull', '--platform', 'linux/amd64', image]);
  const config = JSON.parse(run('docker', ['image', 'inspect', image, '--format', '{{json .}}']).stdout);
  if (config.Os !== 'linux' || config.Architecture !== 'amd64' ||
      config.Config?.Labels?.['org.opencontainers.image.revision'] !== sha)
    throw new Error('Go API image platform or source revision is incorrect');

  // Hold the Go-only publication lock while rechecking the source. Rerunning
  // an older commit may verify its immutable image but cannot move the release tags.
  if (!current(env, run)) return false;
  for (const alias of ['publish', 'latest']) {
    const target = repository + ':' + alias;
    run('docker', ['buildx', 'imagetools', 'create', '--prefer-index=false', '--tag', target, image]);
    if (registryDigest(target, { run }) !== digest)
      throw new Error('Go API ' + alias + ' failed digest verification');
  }
  summary('### Go API image published\n\n' + tag + '\n\n' + image + '\n\nVerified linux/amd64 and source revision ' + sha + '.');
  return true;
}

export async function checkNodes(sha, { request = fetch, wait = sleep, attempts = 96, interval = 5000, timeout = 480000 } = {}) {
  sourceRevision(sha);
  const deadline = Date.now() + timeout;
  for (let i = 1; i <= attempts && Date.now() < deadline; i++) {
    const ready = await Promise.all(endpoints.map(async url => {
      try {
        const res = await request(url, { redirect: 'error', cache: 'no-store', headers: { 'Cache-Control': 'no-cache' },
          signal: AbortSignal.timeout(Math.max(1, Math.min(10000, deadline - Date.now()))) });
        const data = res.ok ? await res.json() : null;
        return data?.ok === true && data.gitCommit === sha;
      } catch { return false; }
    }));
    console.log(`Go API health ${i}/${attempts} g0=${ready[0]} g1=${ready[1]}`);
    if (ready.every(Boolean) && Date.now() <= deadline) {
      const message = 'Verified g0.4mr.cn and g1.4mr.cn at ' + sha;
      console.log(message);
      summary(message);
      return true;
    }
    if (i < attempts && Date.now() < deadline) await wait(Math.min(interval, Math.max(0, deadline - Date.now())));
  }
  throw new Error('Both Go nodes did not report matching, healthy revisions. Deployment remains unverified.');
}

if (import.meta.main) {
  try {
    switch (process.argv[2]) {
      case 'current': output('current', current()); break;
      case 'probe': probe(); break;
      case 'publish': output('published', publish()); break;
      case 'health': await checkNodes(process.argv[3] || process.env.GITHUB_SHA); break;
      default: throw new Error('Expected go-api.mjs current, probe, publish or health <full SHA>');
    }
  } catch (error) { fail(error); }
}

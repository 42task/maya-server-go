import { execute, imageDigest } from './lib.mjs';

export function registryDigest(reference, { allowMissing = false, run = execute } = {}) {
  const result = run('docker', ['buildx', 'imagetools', 'inspect', reference, '--format', '{{.Manifest.Digest}}'], { allowFailure: true });
  if (result.status !== 0) {
    const message = (result.stderr || '') + (result.stdout || '');
    if (allowMissing && !/denied|unauthori[sz]ed|forbidden/i.test(message) && /not found|manifest unknown|name unknown/i.test(message)) return null;
    throw new Error(`Registry lookup failed for ${reference}; verify registry permissions and availability`);
  }
  return imageDigest(result.stdout.trim());
}

import { DiezhanCalls } from '../api/src/diezhan.ts';
import { DesignFeedbackStore } from '../api/src/design-feedback-store.ts';
import { createApp } from '../api/src/app.ts';
import { createHmac } from 'node:crypto';
import { once } from 'node:events';
import { isDeepStrictEqual } from 'node:util';
import { hash, secret, GAME_ID } from '../api/src/domain.ts';
import { MysqlStore } from '../api/src/store.ts';
import { DevicePairingStore } from '../api/src/device-pairing-store.ts';
import { deviceSecurityConfig } from '../api/src/device-security.ts';
import { RedisTickets } from '../api/src/tickets.ts';
import { adminStatistics } from '../api/src/admin-statistics.ts';
import { AdminLoginStore } from '../api/src/admin-login-store.ts';
import { AnnouncementStore } from '../api/src/announcement-store.ts';
import { modifiedFC } from '../api/src/gb-modified.ts';
import { GbLibrary } from '../api/src/gb-library.ts';
import { GbPlaySessions } from '../api/src/gb-play-sessions.ts';
import { createRequire } from 'node:module';
import assert from 'node:assert/strict';
// Invoked by TestNodeInterop only. No external identity service or application
// credentials are required. Failures describe routes and differing fields,
// never raw profiles, ticket URLs, QR images, tokens, or SQL parameters.
const mysql = createRequire(new URL('../api/package.json', import.meta.url))('mysql2/promise');
let phase = 'test setup';
async function interop() {
  const { appId, appSecret, publicOrigin, go } = JSON.parse(await new Response(process.stdin).text());
  assert.match(process.versions.node, /^24\./);
  assert.match(process.env.TEST_MYSQL_PORT || '', /^\d{1,5}$/);
  assert.ok(/^http:\/\/127\.0\.0\.1:\d+$/.test(go));
  assert.ok(/^redis:\/\/127\.0\.0\.1:\d+$/.test(process.env.TEST_REDIS_URL));
  const db = mysql.createPool({
    host: '127.0.0.1',
    port: Number(process.env.TEST_MYSQL_PORT),
    database: 'leqi_test',
    user: 'leqi_test',
    password: process.env.TEST_MYSQL_PASSWORD || 'disposable-test-password',
    charset: 'utf8mb4',
    timezone: 'Z',
    dateStrings: true,
    supportBigNumbers: true,
    bigNumberStrings: true,
  });
  const store = new MysqlStore(db),
    tickets = new RedisTickets(process.env.TEST_REDIS_URL);
  await tickets.connect();
  const admins = new AdminLoginStore(db);
  const app = createApp({
    store,
    diezhan: new DiezhanCalls(store, appId),
    designFeedback: new DesignFeedbackStore(store, appSecret),
    tickets,
    wechat: {},
    appId,
    publicOrigin,
    statistics: (range) => adminStatistics(store, appId, range),
    adminLogin: { repository: admins, codeProvider: {} },
    announcements: new AnnouncementStore(store, admins, appSecret),
    gbLibrary: new GbLibrary(store, appId, appSecret),
    gbPlaySessions: new GbPlaySessions(store, appId, appSecret),
    deviceSecurity: {
      ...deviceSecurityConfig({}, appSecret),
      repository: new DevicePairingStore(store),
      reserveNonce: tickets.reserveDeviceNonce.bind(tickets),
    },
  });
  // Expand the actual registered Express paths, including both per-game
  // scopes and both GB libraries. Go checks these against its live ServeMux.
  const routes = app.router.stack.flatMap(({ route }) => {
    if (!route) return [];
    return Object.keys(route.methods).flatMap((verb) =>
      [route.path].flat().map((path) => verb.toUpperCase() + ' ' + path));
  });
  console.log('routes=' + JSON.stringify(routes));
  const server = app.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const node = 'http://127.0.0.1:' + server.address().port;
  let count = 0;
  async function send(base, path, actor, params, method = params ? 'POST' : 'GET', status = 200) {
    const target = '/api/v1' + path,
      body = params == null ? undefined : JSON.stringify(params);
    const headers = { 'Content-Type': 'application/json', Origin: publicOrigin };
    if (actor?.cookie) headers.Cookie = 'leqi_admin=' + actor.cookie;
    else if (actor) headers.Authorization = 'Bearer ' + (actor.accessToken ?? actor);
    if (actor?.signingKey) {
      const nonce = secret().slice(0, 32),
        ts = String(Math.floor(Date.now() / 1000));
      headers['X-Device-Timestamp'] = ts;
      headers['X-Device-Nonce'] = nonce;
      headers['X-Device-Signature'] = createHmac('sha256', Buffer.from(actor.signingKey, 'hex'))
        .update(
          JSON.stringify([
            'leqi-device-v1',
            publicOrigin,
            method,
            target,
            hash(body || ''),
            actor.bindingId,
            ts,
            nonce,
          ]),
        )
        .digest('hex');
    }
    phase =
      (base === go ? 'Go ' : 'Node ') + method + ' ' + path.split('?')[0].replace(/[a-f0-9]{32}/g, ':id');
    const res = await fetch(base + target, {
        method,
        headers,
        body,
        redirect: 'error',
        signal: AbortSignal.timeout(10000),
      }),
      data = await res.json();
    ++count;
    if (res.status !== status) {
      phase += ' expected ' + status + ' received ' + res.status;
      throw Error();
    }
    return data;
  }
  function same(a, b) {
    if (!isDeepStrictEqual(a, b)) {
      const diff = Object.keys({ ...a, ...b }).filter((k) => !isDeepStrictEqual(a?.[k], b?.[k]));
      phase += ' mismatched response fields ' + diff.join(',');
      if (Array.isArray(a?.games) && Array.isArray(b?.games)) {
        const i = a.games.findIndex((row, j) => !isDeepStrictEqual(row, b.games[j]));
        const x = a.games[i], y = b.games[i];
        phase += ' sizes ' + a.games.length + '/' + b.games.length + ' index ' + i +
          ' keys ' + Object.keys({...x, ...y}).filter(k => !isDeepStrictEqual(x?.[k],y?.[k])).join(',');
      }
      throw Error();
    }
  }
  async function compare(path, actor, params) {
    const a = await send(node, path, actor, params),
      b = await send(go, path, actor, params);
    same(a, b);
    return a;
  }
  const users = [];
  async function person(kind) {
    const user = await store.login(appId, secret());
    users.push(user.id);
    await store.updatePhone(user.id, 'test-only');
    const token = secret();
    await store.createSession({
      kind,
      userId: user.id,
      hash: hash(token),
      expiresAt: new Date(Date.now() + 3600_000).toISOString(),
      agentDeviceId: null,
    });
    return { id: user.id, token };
  }
  try {
    const { id: miniId, token: mini } = await person('mini');
    const { id: admin, token: cookie } = await person('admin');
    await db.execute('INSERT INTO game_admin_authority(appid,user_id,active) VALUES(?,?,1)', [appId, admin]);
    await compare('/games', null);
    await compare('/invites', mini);
    await compare('/shares/me', mini);
    await compare('/games/' + GAME_ID + '/design-feedback', mini);
    await compare('/games/' + GAME_ID + '/announcements', mini);
    await compare('/admin/announcements', { cookie });
    await compare('/admin/design-feedback', { cookie });
    await compare('/admin/gb/library', { cookie });
    await compare('/admin/gb/personal/library', { cookie });
    for (const id of ['pocket-gb', 'storm-coast']) {
      await compare('/games/' + id + '/me', mini);
    }
    const ticket = async (base, secure) =>
      new URL((await send(base, '/bindings', mini, { secure })).qrText).searchParams.get('ticket');
    const legacy = await send(go, '/bindings/device/claim', null, {
      ticket: await ticket(node, false),
      agentDeviceId: secret(),
    });
    await compare('/me', legacy);
    const second = await send(node, '/bindings/device/claim', null, {
      ticket: await ticket(go, false),
      agentDeviceId: secret(),
    });
    await send(go, '/me', legacy, null, 'GET', 401);
    const t = await ticket(node, true),
      pending = '/bindings/device/pending';
    const candidate = await send(go, pending, null, { ticket: t, agentDeviceId: secret() });
    await compare(pending + '/list', mini, { ticket: t });
    const path = pending + '/' + candidate.requestId;
    await send(node, path + '/confirm', mini, {});
    const device = await send(go, path + '/redeem', null, { claimSecret: candidate.claimSecret });
    same(device, await send(node, path + '/redeem', null, { claimSecret: candidate.claimSecret }));
    await send(node, '/me', second, null, 'GET', 401);
    await compare('/me', device);
    await compare('/me', mini);
    await compare('/me/bindings', mini);
    await compare('/bindings/device/ble-key', mini, {});
    console.log('shared Redis, legacy and secure QR roundtrip, reissue, BLE, profile passed');
    const game = '/games/' + GAME_ID;
    const metrics = {
      score: 14,
      attempted: 12,
      cleared: 12,
      bossCleared: 1,
      maxCombo: 12,
      perfects: 2,
      durationMs: 250,
    };
    for (const [opener, settler] of [
      [node, go],
      [go, node],
    ]) {
      const { runId } = await send(opener, game + '/runs', device, {});
      const result = await send(settler, '/runs/' + runId + '/result', device, metrics);
      assert.equal(result.score, 14);
      await compare('/runs/' + runId + '/result', device, metrics);
    }
    await send(go, game + '/minigames/endless-flight/record', device, { score: 0 }, 'PUT');
    await send(node, game + '/campaign-record', device, { maxCleared: 12, maxStageReached: 13 }, 'PUT');
    // The first read unlocks achievements. Compare subsequent reads after
    // confirming that Go persisted the same achievement identifiers Node expects.
    const discovery = await send(go, game + '/growth', mini);
    assert.deepEqual(discovery.newlyUnlocked.sort(), ['combo', 'debut']);
    for (const suffix of ['/runs', '/campaign-record', '/minigames', '/cartridges', '/growth'])
      await compare(game + suffix, mini);
    for (const period of ['week', 'all'])
      for (const metric of ['score', 'invites', 'likes'])
        await compare('/leaderboard?metric=' + metric + '&period=' + period, mini);
    console.log('signed score submissions and retries, leaderboard, collection, growth passed');
    for (const suffix of ['/session', '/overview', '/statistics', '/users', '/runs'])
      await compare('/admin' + suffix, { cookie });
    console.log('admin reports, lists, session passed');
    const gb = '/games/pocket-gb',
      writePlay = gb + '/gb/play-sessions',
      readPlay = '/admin/gb/play-sessions';
    const qr = await send(go, gb + '/bindings', mini, { secure: true });
    const pairing = await send(node, gb + pending, null, {
      ticket: new URL(qr.qrText).searchParams.get('ticket'),
      agentDeviceId: secret(),
    });
    const pairPath = gb + pending + '/' + pairing.requestId;
    await send(go, pairPath + '/confirm', mini, {});
    const pocket = await send(node, pairPath + '/redeem', null, { claimSecret: pairing.claimSecret });
    // Exercise all five rating routes against the same MySQL rows. Each implementation
    // is also the reader for writes made by the other one.
    const [rated] = await db.query('SELECT sha FROM gb_nintendo_life ORDER BY sha LIMIT 2');
    assert.equal(rated.length, 2);
    const sha = rated[0].sha, hack = modifiedFC[0], pkg = 'aix_' + secret();
    const shared = [sha, rated[1].sha, hack, ...Array.from({length:130}, (_,i)=>hash('test-'+i))];
    await db.execute('INSERT INTO gb_package(appid,owner_id,token_hash) VALUES (?,?,?)', [appId,admin,hash(pkg)]);
    for (const [table,owner,ids] of [
      ['gb_cartridge', admin, shared],
      ['gb_personal_cartridge', admin, shared.slice(0,4)],
      ['gb_personal_cartridge', miniId, shared.slice(0,4)]
    ]) {
      const rows = ids.map(id => [appId,owner,id,'同名卡带',32768]);
      await db.query('INSERT INTO '+table+'(appid,owner_id,sha,name,byte_size) VALUES ?', [rows]);
    }
    // The original ce24fcc baseline predates the phone search extension.
    const controller = gb + '/gb/controller';
    if (routes.includes('GET /api/v1' + controller)) {
      const catalog = await compare(controller, mini);
      assert.equal(catalog.games.length, shared.length);
      assert.equal(catalog.games.filter(game => game.personal).length, 4);
      console.log('controller catalog, personal precedence and full shared list passed');
    }
    const rank = '/admin/gb/rating', url = '/gb/games?systems=gb-gbc-fc-v1&sort=nintendoLife';
    const old = await compare('/gb/games', pkg);
    const checkRatings = async () => {
      await compare('/admin/gb/library', { cookie });
      await compare('/admin/gb/personal/library', { cookie });
      await compare(gb + '/gb/games?sort=nintendoLife', pocket);
      const first = await compare(url, pkg);
      const last = await compare(url + '&page=2&covers=mono2', pkg);
      assert.equal(new Set([...first.games, ...last.games].map(g => g.sha)).size, shared.length);
      assert.equal(last.games.at(-1).romHack, true);
      return first;
    };
    const original = await checkRatings();
    for (const [body,status,actor] of [
      [{sha,rating:8},401,pkg], [{sha,rating:0},422], [{sha,rating:7.12},422],
      [{sha,rating:'9'},422], [{sha,rating:true},422], [{sha,rating:9,owner_id:admin},422],
      [{sha,other:null},422], [{sha:hack,rating:10},422], [{sha:hash('absent'),rating:9},404]
    ]) {
      const request = base => send(base, rank, actor ?? { cookie }, body, 'POST', status);
      same(await request(node), await request(go));
    }
    await send(go, rank, { cookie }, {sha,rating:10});
    const edited = await checkRatings();
    assert.equal(edited.games[0].adminRating, 10);
    await compare(rank, { cookie }, {sha,rating:9.9});
    same(old, await compare('/gb/games', pkg));
    same(old, await compare('/gb/games?sort=nintendoLife&sort=nintendoLife', pkg));
    await send(node, rank, { cookie }, {sha,rating:null});
    same(original, await checkRatings());
    // Both implementations share the per-owner counter and reject the next write.
    const used = Number(await tickets.client.get('leqi:rate:gb-rating:' + admin));
    assert.ok(used > 0 && used < 60);
    for (let i = used; i < 60; i++) {
      await send(i % 2 ? go : node, rank, { cookie }, { sha, rating: null });
    }
    const limited = base => send(base, rank, { cookie }, { sha, rating: 8 }, 'POST', 429);
    same(await limited(go), await limited(node));
    same(original, await compare(url, pkg));
    console.log('five GB rating routes, shared rate limit, overrides, legacy order and pagination passed');
    const start = Date.now() - 600_000;
    const snapshot = {
      sessionId: secret().slice(0, 32), gameId: 'cart-01_fc', gameName: '卡带🎮', system: 'FC',
      source: 'personal', startedAt: start, lastSeenAt: start + 60_000, activeMs: 59_999,
      state: 'paused', endedAt: null, reason: null,
    };
    await send(go, writePlay, pocket.accessToken, snapshot, 'POST', 403);
    await send(go, writePlay + '?userId=1', pocket, snapshot, 'POST', 422);
    await send(go, readPlay, { cookie: mini }, null, 'GET', 401);
    await send(node, writePlay, pocket, snapshot);
    const stale = await compare(readPlay, { cookie });
    assert.equal(stale.items[0].state, 'stale');
    const close = { ...snapshot, state: 'ended', endedAt: snapshot.lastSeenAt, reason: 'return' };
    await send(go, writePlay, pocket, close);
    await send(node, writePlay, pocket, { ...snapshot, lastSeenAt: start + 90_000 });
    await send(go, writePlay, pocket, { ...snapshot, gameId: 'other' }, 'POST', 409);
    const newer = { ...snapshot, sessionId: secret().slice(0, 32), startedAt: start + 1 };
    await send(go, writePlay, pocket, newer);
    await send(node, writePlay, pocket, { ...newer, lastSeenAt: Date.now(), state: 'playing' });
    const prefix = readPlay + '?userId=' + miniId + '&limit=1';
    const first = await compare(prefix, { cookie });
    assert.equal(first.items[0].state, 'playing');
    assert.ok(first.nextBefore);
    const last = await compare(prefix + '&before=' + first.nextBefore, { cookie });
    assert.equal(last.items[0].state, 'ended');
    assert.equal(last.items[0].reason, 'return');
    assert.equal(last.nextBefore, null);
    await send(go, readPlay + '?before=' + first.nextBefore, { cookie }, null, 'GET', 422);
    console.log('signed Pocket GB play history, out-of-order updates and shared pagination passed');
    await send(
      go,
      '/bindings/device?bindingId=' + device.bindingId + '&scope=device',
      device,
      null,
      'DELETE',
    );
    await send(node, '/me', device, null, 'GET', 401);
    console.log('Go unlink, Node session invalidation passed. total HTTP requests', count);
  } finally {
    server.close();
    server.closeAllConnections();
    await tickets.client.close();
    for (const table of ['gb_package', 'gb_cartridge', 'gb_personal_cartridge'])
      await db.execute('DELETE FROM ' + table + ' WHERE appid=?', [appId]);
    await db.execute('DELETE FROM game_admin_authority WHERE appid=?', [appId]);
    for (const uid of users) {
      for (const table of [
        'gb_play_session',
        'game_best',
        'game_run',
        'game_session',
        'game_device_binding',
        'game_invite_code',
        'game_campaign_record',
        'game_minigame_record',
      ])
        await db.execute('DELETE FROM ' + table + ' WHERE user_id=?', [uid]);
      await db.execute('DELETE FROM game_user WHERE id=? AND appid=?', [uid, appId]);
    }
    await db.end();
  }
}
interop().catch(() => {
  console.log('Stopped at ' + phase);
  process.exitCode = 1;
});

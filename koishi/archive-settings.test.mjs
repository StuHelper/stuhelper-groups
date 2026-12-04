import assert from 'node:assert/strict';
import { fork } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { mkdtemp, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';

test('TestArchiveSettingsReachIndependentWorkerAndFailClosed', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'stuhelper-archive-settings-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const credential = randomBytes(32).toString('hex');
  const fixedTime = Date.parse('2026-01-01T00:00:00Z');
  const policy = revision => ({
    revision,
    automatic_enrollment: { enabled: true, platforms: ['qq'], until: '2026-02-01T00:00:00Z' },
    retention_days: 1,
  });
  let mode = 200;
  let acknowledgmentStatus = 204;
  let active = policy(1);
  let authorizedReads = 0;
  const acknowledgments = [];
  const server = createServer(async (req, res) => {
    if (req.url !== '/api/v1/groups/operations/archive-settings/worker' || req.headers.authorization !== 'Bearer ' + credential) {
      res.writeHead(401).end();
      return;
    }
    if (req.method === 'POST') {
      let body = '';
      for await (const chunk of req) body += chunk;
      acknowledgments.push(JSON.parse(body).revision);
      res.writeHead(acknowledgmentStatus).end();
      return;
    }
    authorizedReads++;
    res.writeHead(mode, { 'Content-Type': 'application/json' }).end(JSON.stringify(active));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => server.close());
  const endpoint = `http://127.0.0.1:${server.address().port}`;
  const openWorker = () => {
    const child = fork(new URL('./archive-settings.worker-fixture.mjs', import.meta.url), [], {
      env: { ...process.env, STUHELPER_TEST_ARCHIVE_DIR: directory, STUHELPER_TEST_ARCHIVE_ENDPOINT: endpoint,
        STUHELPER_TEST_ARCHIVE_CREDENTIAL: credential, STUHELPER_TEST_ARCHIVE_NOW: String(fixedTime) },
      stdio: ['ignore', 'ignore', 'inherit', 'ipc'],
    });
    t.after(() => child.kill());
    return command => new Promise((resolve, reject) => {
      const fail = code => reject(new Error('archive worker exit: ' + code));
      child.once('exit', fail);
      child.once('message', value => {
        child.off('exit', fail);
        if (value.error) reject(new Error(value.error));
        else resolve(value);
      });
      child.send(command);
    });
  };
  const command = openWorker();
  assert.equal((await command({ type: 'join', index: 1 })).allowed, false);
  assert.deepEqual(await command({ type: 'pull' }), { applied: true, status: { state: 'active', revision: 1 } });
  assert.equal((await command({ type: 'join', index: 2 })).allowed, true);
  assert.equal((await command({ type: 'join', index: 3, platform: 'onebot' })).allowed, false);
  assert.equal((await command({ type: 'seed' })).messages, 1);

  mode = 503;
  assert.deepEqual(await command({ type: 'pull' }), { applied: false, status: { state: 'paused', revision: null } });
  assert.equal((await command({ type: 'join', index: 4 })).allowed, false);
  assert.equal((await command({ type: 'seed', index: 1 })).messages, 2);
  assert.equal((await command({ type: 'prune', days: 2 })).messages, 2);
  mode = 200;
  active = { ...policy(1), retention_days: 9 };
  assert.equal((await command({ type: 'pull' })).applied, false);
  active = policy(2);
  acknowledgmentStatus = 409;
  assert.equal((await command({ type: 'pull' })).applied, false);
  assert.equal((await command({ type: 'join', index: 7 })).allowed, false);
  acknowledgmentStatus = 204;
  assert.equal((await command({ type: 'pull' })).applied, true);
  assert.equal((await command({ type: 'prune' })).messages, 0);
  assert.equal((await command({ type: 'close' })).closed, true);

  const restarted = openWorker();
  active = policy(1);
  assert.equal((await restarted({ type: 'pull' })).applied, false);
  assert.equal((await restarted({ type: 'join', index: 5 })).allowed, false);
  active = { ...policy(3), automatic_enrollment: { enabled: true, platforms: ['qq'], until: '2025-12-31T23:59:00Z' } };
  assert.equal((await restarted({ type: 'pull' })).applied, true);
  assert.equal((await restarted({ type: 'join', index: 6 })).allowed, false);
  assert.equal((await restarted({ type: 'seed' })).messages, 1);
  assert.equal((await restarted({ type: 'close' })).closed, true);
  assert.equal(authorizedReads, 7);
  assert.deepEqual(acknowledgments, [1, 2, 2, 3]);
});

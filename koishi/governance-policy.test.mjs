import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import { mkdtemp, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { onebotEvent } from './adapters.mjs';
import { createGovernancePolicyWorker } from './governance-policy.mjs';
import { createGroupRuntime } from './index.mjs';

test('TestGovernancePolicyAppliesOnlyAfterConfirmationAndFailsClosed', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'stuhelper-governance-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const credential = randomBytes(32).toString('hex');
  const target = { platform: 'onebot', bot: '12345', group: '23456' };
  const other = { ...target, group: '34567' };
  const calls = [];
  const receipts = [];
  const now = Date.now();
  const source = JSON.stringify({
    seeds: [target, other],
    defaults: { nicknameAds: true, messageAds: true, recall: true, warning: '群治理提示' },
  });
  let snapshot = { target, desired: null };
  let post = 204;
  let get = 200;
  const server = createServer(async (req, res) => {
    if (req.url !== '/api/v1/groups/operations/governance-policy/worker' || req.headers.authorization !== 'Bearer ' + credential) {
      res.writeHead(401).end();
      return;
    }
    if (req.method === 'POST') {
      let body = '';
      for await (const chunk of req) body += chunk;
      receipts.push(JSON.parse(body));
      res.writeHead(post).end();
      return;
    }
    res.writeHead(get, { 'Content-Type': 'application/json' }).end(JSON.stringify(snapshot));
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => server.close());
  const open = () => {
    const runtime = createGroupRuntime({ directory, readConfig: () => source, textElement: text => text, now: () => now, governanceTarget: target });
    const worker = createGovernancePolicyWorker({
      endpoint: `http://127.0.0.1:${server.address().port}`, credential: () => credential, runtime,
    });
    return { runtime, worker, async close() { await worker.close(); await runtime.close(); } };
  };
  let instance = open();
  t.after(() => instance.close());
  const bot = {
    platform: 'onebot', selfId: target.bot,
    internal: { deleteMsg: id => { calls.push(['recall', id]); } },
    sendMessage: room => { calls.push(['warning', room]); },
  };
  const violation = (id, group = target.group) => onebotEvent({
    platform: 'onebot', bot, onebot: {
      self_id: target.bot, group_id: group, user_id: String(45678 + id), time: Math.floor(now / 1000),
      post_type: 'message', message_type: 'group', message_id: String(id),
      message: [{ type: 'face', data: { id: 15 } }, { type: 'face', data: { id: 16 } }],
      sender: { role: 'member', card: '代充 GPT 给价', nickname: '组员' },
    },
  });
  const incoming = (id, group) => instance.runtime.incoming(violation(id, group).event);
  await incoming(10);
  assert.deepEqual(calls, []);
  assert.equal(instance.runtime.store.summary().messages, 1);
  assert.equal(await instance.worker.refresh(), true);
  assert.deepEqual(receipts[0], { revision: 0, local: { nickname_ads: true, message_ads: true, recall: true, clear_card: false } });
  await incoming(11);
  assert.deepEqual(calls.splice(0), [['recall', '11'], ['warning', target.group]]);

  snapshot = { target, desired: { revision: 1, nickname_ads: true, message_ads: true, recall: false, clear_card: false } };
  post = 409;
  assert.equal(await instance.worker.refresh(), false);
  await incoming(12);
  assert.deepEqual(calls, []);
  post = 204;
  assert.equal(await instance.worker.refresh(), true);
  await incoming(13);
  assert.deepEqual(calls.splice(0), [['warning', target.group]]);
  get = 503;
  assert.equal(await instance.worker.refresh(), false);
  await incoming(14);
  await incoming(15, other.group);
  assert.deepEqual(calls.splice(0), [['recall', '15'], ['warning', other.group]]);

  await instance.close();
  instance = open();
  get = 200;
  snapshot = { target, desired: null };
  assert.equal(await instance.worker.refresh(), false);
  await incoming(16);
  assert.deepEqual(calls, []);
  assert.equal(instance.runtime.store.summary().messages, 7);
});

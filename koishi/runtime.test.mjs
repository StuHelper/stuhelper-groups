import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { officialApplication, officialMessage, officialRoom, onebotEvent } from './adapters.mjs';
import { createGroupRuntime } from './index.mjs';
import { classifyReview, evaluate, fingerprint } from './moderation.mjs';

const instant = Date.now();
const time = Math.floor(instant / 1000);
const appId = '12345';
const officialGroup = 'A'.repeat(32);
const newGroup = 'B'.repeat(32);
const admin = 'C'.repeat(32);
const member = 'D'.repeat(32);
const exempt = 'E'.repeat(32);
const oneBot = '1234567';
const oneGroup = '9876543';
const oneMember = '2345678';
const providerId = 'wx-' + 'x'.repeat(155);

function fixture(t, initial = {}, options = {}) {
  const directory = mkdtempSync(join(tmpdir(), 'stuhelper-groups-test-'));
  let input = {
    seeds: [{ platform: 'qq', bot: appId, group: officialGroup, name: 'fixture' }, { platform: 'onebot', bot: oneBot, group: oneGroup }],
    admins: [{ platform: 'qq', bot: appId, member: admin }],
    ...initial,
  };
  const errors = [];
  const runtimeOptions = {
    directory, readConfig: () => JSON.stringify(input), now: () => instant, sleep: async () => {},
    log: (...values) => errors.push(values), textElement: text => text, ...options,
  };
  const runtime = createGroupRuntime(runtimeOptions);
  t.after(async () => {
    await runtime.close();
    rmSync(directory, { recursive: true, force: true });
    assert.deepEqual(errors, []);
  });
  return {
    runtime, directory, runtimeOptions,
    change(next) {
      input = next;
      runtime.refresh();
    },
  };
}

function officialBot(internal = {}) {
  return { platform: 'qq', config: { id: appId }, selfId: '11111', selfOpenid: 'F'.repeat(32), internal };
}

function qqMessage(bot, fields = {}, author = {}) {
  return officialMessage({
    group_openid: officialGroup, id: providerId, timestamp: new Date(instant).toISOString(), content: '今天小组讨论',
    author: { member_openid: member, member_role: 'member', member_nickname: '组员', username: '原昵称', ...author },
    ...fields,
  }, bot);
}

function oneBotEvent(bot, fields) {
  return onebotEvent({ platform: 'onebot', bot, onebot: { self_id: oneBot, group_id: oneGroup, user_id: oneMember, time, ...fields } });
}

test('TestLocalArchiveWhitelistAndDeduplication', async t => {
  const { runtime, runtimeOptions } = fixture(t);
  const bot = officialBot({});
  const source = {
    message_scene: { ext: ['msg_idx=INDEX', 'ref_msg_idx=REFIDX', 'auth_token=provider-only'] },
    attachments: [{ filename: 'image.png', size: 250, content_type: 'image/png', url: 'https://example.invalid/private' }],
  };
  runtime.incoming(qqMessage(bot, source));
  runtime.incoming(qqMessage(bot, { ...source, id: 'duplicate-delivery-with-different-id' }));
  runtime.incoming(qqMessage(bot, { ...source, message_scene: undefined }));
  runtime.incoming(qqMessage(bot, { id: 'not-allowed', group_openid: newGroup, content: '测试勿归档' }));
  const stored = runtime.store.sql('SELECT * FROM messages').all();
  assert.equal(stored.length, 1);
  assert.equal(stored[0].external_id, providerId);
  assert.equal(stored[0].body, '今天小组讨论');
  assert.equal(stored[0].nickname, '组员');
  assert.equal(stored[0].account_name, '原昵称');
  assert.equal(JSON.parse(stored[0].metadata).referenced, 'REFIDX');
  assert.equal(JSON.parse(stored[0].metadata).attachments[0].size, 250);
  assert.doesNotMatch(stored[0].metadata, /provider-only|example\.invalid/);
  await runtime.close();
  const reopened = createGroupRuntime(runtimeOptions);
  try {
    const data = reopened.store.stats(qqMessage(bot).scope, instant);
    assert.equal(data.total, 1);
    assert.equal(data.speakers, 1);
    reopened.store.prune(instant + 48 * 3600000, 1);
    assert.equal(reopened.store.summary().messages, 0);
    assert.equal(reopened.store.stats(qqMessage(bot).scope, instant).total, 0);
  } finally {
    await reopened.close();
  }
});

test('TestLocalArchiveRetentionCanBePausedAndResumed', t => {
  t.mock.timers.enable({ apis: ['setInterval'] });
  let current = instant;
  const input = { seeds: [{ platform: 'qq', bot: appId, group: officialGroup }] };
  const { runtime, change } = fixture(t, input, { now: () => current });
  const oldMessage = qqMessage(officialBot());
  runtime.incoming(oldMessage);

  change({ ...input, retentionDays: null });
  current += 60 * 86400000;
  t.mock.timers.tick(60000);
  assert.equal(runtime.store.summary().messages, 1);
  assert.equal(runtime.store.stats(oldMessage.scope, instant).total, 1);

  change(input);
  t.mock.timers.tick(60000);
  assert.equal(runtime.store.summary().messages, 0);
  assert.equal(runtime.store.stats(oldMessage.scope, instant).total, 0);
});

test('TestLocalArchiveCapacityCanBeRemoved', t => {
  const config = { seeds: [{ platform: 'qq', bot: appId, group: officialGroup }] };
  const { runtime, change } = fixture(t, config);
  const maxPages = () => runtime.store.sql('PRAGMA max_page_count').get().max_page_count;
  const pageSize = runtime.store.sql('PRAGMA page_size').get().page_size;
  const defaultPages = maxPages();
  const bytes = 4096 * 1048576;
  assert.ok(defaultPages * pageSize > bytes);

  runtime.incoming(qqMessage(officialBot()));
  change({ ...config, capacityMiB: 4096 });
  assert.equal(maxPages() * pageSize, bytes);
  change({ ...config, capacityMiB: null });
  assert.equal(maxPages(), defaultPages);
  assert.equal(runtime.store.summary().messages, 1);
});

test('TestLocalGroupEnrollmentAndAdministratorCommands', async t => {
  const { runtime, change } = fixture(t);
  const sent = [];
  const bot = officialBot({
    sendMessage: async (_group, body) => { sent.push(body.content); },
    getBotGroupState: async () => ({ recv_msg_setting: 'only_mention' }),
  });
  const room = officialRoom({ group_openid: newGroup, timestamp: time }, bot);
  runtime.setMembership(room, true);
  assert.equal(runtime.store.room(room.scope).archive, 0);

  const policy = { admins: [{ platform: 'qq', bot: appId, member: admin }], automaticEnrollment: { enabled: true, platforms: ['qq'] } };
  change({ ...policy, automaticEnrollment: { ...policy.automaticEnrollment, until: '2001-01-01T00:00:00Z' } });
  runtime.setMembership({ ...room, sentAt: instant + 1000 }, false);
  runtime.setMembership({ ...room, sentAt: instant + 2000 }, true);
  assert.equal(runtime.store.room(room.scope).archive, 0);

  change(policy);
  runtime.setMembership({ ...room, sentAt: instant + 3000 }, false);
  runtime.setMembership({ ...room, sentAt: instant }, true);
  assert.equal(runtime.store.room(room.scope).present, 0);
  runtime.setMembership({ ...room, sentAt: instant + 4000 }, true);
  assert.equal(runtime.store.room(room.scope).archive, 1);
  runtime.setMembership(room, true);
  assert.equal(runtime.store.sql("SELECT count(*) AS n FROM audit WHERE kind='auto-enroll'").get().n, 1);

  const another = '1'.repeat(32);
  const command = (id, content, author = admin, extra = {}) => qqMessage(bot,
    { id, content, group_openid: another, ...extra }, { member_openid: author, member_role: author === admin ? 'member' : 'owner' });
  await runtime.incoming(command('denied', '/加白', member));
  await runtime.incoming(command('other-at', '<@' + member + '> /加白'));
  assert.equal(runtime.store.summary().rooms.some(group => group.scope.endsWith(another)), false);
  change({ ...policy, automaticEnrollment: { enabled: false } });
  const enable = command('enable', '<@' + bot.selfOpenid + '> /加白');
  await runtime.incoming(enable);
  await runtime.incoming(enable);
  await runtime.incoming(command('stats', '/群统计'));
  await runtime.incoming(command('disable', '/移白'));
  await runtime.incoming(enable);
  assert.match(sent[0], /已开启.*全量接收/);
  assert.match(sent[1], /2 条群消息/);
  assert.match(sent[2], /已关闭/);
  assert.equal(sent.length, 3);
  assert.equal(runtime.store.room(enable.scope).archive, 0);
});

test('TestLocalAdvertisingAndChannelActions', async t => {
  const { runtime } = fixture(t, { defaults: {
    recall: true, clearCard: true, warning: '提醒：{type}', result: '{results}',
    nicknamePattern: '[0-9]{4}-.+', exempt: [exempt],
  } });
  const calls = [];
  const bot = officialBot({
    deleteMessage: async (group, id) => { calls.push(['recall', group, id]); },
    sendMessage: async (_group, payload) => { calls.push(['notice', payload.content]); },
  });
  for (const [id, author] of [
    ['owner', { member_role: 'owner' }], ['administrator', { member_role: 'admin' }],
    ['unknown-role', { member_role: undefined }], ['exempt', { member_openid: exempt }],
    ['bot-administrator', { member_openid: admin }],
  ]) {
    await runtime.incoming(qqMessage(bot, { id, content: 'imageimage' }, { member_nickname: '代充 GPT 给价', ...author }));
  }
  assert.deepEqual(calls, []);
  for (const id of [providerId, 'second-message', 'second-message']) {
    await runtime.incoming(qqMessage(bot, { id, content: 'imageimage' }, { member_nickname: '代充 GPT 给价' }));
  }
  assert.deepEqual(calls, [
    ['recall', officialGroup, providerId], ['notice', '提醒：群昵称广告'],
    ['notice', '撤回消息成功，清空群名片通道不支持'], ['recall', officialGroup, 'second-message'],
  ]);
  assert.deepEqual(runtime.store.sql('SELECT occurrences FROM violations').all().map(row => row.occurrences), [2]);
  assert.equal(runtime.store.sql('SELECT COUNT(*) AS n FROM messages WHERE recalled=1').get().n, 2);

  let card = '代充 GPT 给价';
  const sender = { role: 'member', card, nickname: '正常 QQ 昵称' };
  const ob = {
    platform: 'onebot', selfId: oneBot,
    sendMessage: async () => {},
    internal: {
      deleteMsg: async id => { calls.push(['onebot-recall', id]); },
      getGroupMemberInfo: async () => ({ card, role: 'member' }),
      setGroupCard: async (group, id, next) => { card = next; calls.push(['clear', group, id, next]); },
    },
  };
  const event = oneBotEvent(ob, {
    post_type: 'message', message_type: 'group', sender, message_id: 7654,
    message: [{ type: 'face', data: { id: 15 } }, { type: 'face', data: { id: 16 } }],
  });
  await runtime.incoming(event.event);
  assert.deepEqual(calls.slice(-2), [['onebot-recall', '7654'], ['clear', oneGroup, oneMember, '']]);
  assert.equal(runtime.store.sql('SELECT body FROM messages WHERE external_id=?').get('7654').body, '[face:15][face:16]');
  assert.equal(runtime.store.sql("SELECT COUNT(*) AS n FROM actions WHERE kind='clear-card' AND status='done'").get().n, 1);
  const normal = oneBotEvent(ob, {
    post_type: 'message', message_type: 'group', sender: { ...sender, card: '2026-测试' },
    message_id: 7655, message: [{ type: 'image', data: { file_name: 'photo.png', url: 'https://example.invalid/token' } }],
  });
  runtime.incoming(normal.event);
  assert.doesNotMatch(runtime.store.sql('SELECT metadata FROM messages WHERE external_id=?').get('7655').metadata, /token/);
});

test('TestLocalAdmissionUsesListIdentityAndReconcilesMemberJoin', async t => {
  const joinRule = { answerSha256: fingerprint('答案'), question: '测试问题', onMismatch: 'decline' };
  const { runtime } = fixture(t, { defaults: { join: joinRule } });
  const calls = [];
  let at;
  const verify = answer => ({ method: 'admin_review_qa', review_qa_list: [{ question: '测试问题', answer }] });
  const bot = officialBot({
    getJoinRequestList: async () => ({ list: [
      { member_openid: '0'.repeat(32), join_request_id: 'ignore', apply_at: at, verify_info: verify('答案') },
      { member_openid: member, join_request_id: 'request-in-list', apply_at: at, verify_info: verify('答案') },
    ] }),
    approveJoinRequest: async (group, id, body) => {
      calls.push([group, id, body]);
      if (body.op === 'approve') runtime.arrived(officialRoom({ group_openid: group, member_openid: id }, bot));
    },
  });
  at = new Date(instant).toISOString();
  const application = (id, answer, when = at, group = officialGroup) => officialApplication({
    group_openid: group, member_openid: member, join_request_id: id, apply_at: when, verify_info: verify(answer),
  }, bot);
  const first = application('push-id', '　答案　');
  await runtime.admission(first);
  await runtime.admission(application('different-push-id', '答案'));
  assert.deepEqual(calls, [[officialGroup, member, { op: 'approve', join_request_id: 'request-in-list' }]]);
  assert.equal(runtime.store.sql('SELECT state FROM admissions WHERE id=?').get(first.id).state, 'joined');
  const blank = application('no-answer', '', new Date(instant + 1000).toISOString());
  await runtime.admission(blank);
  assert.equal(runtime.store.sql('SELECT state FROM admissions WHERE id=?').get(blank.id).state, 'review');
  const failure = application('unknown-list-id', '错误答案', new Date(instant + 2000).toISOString());
  await runtime.admission(failure);
  assert.equal(runtime.store.sql('SELECT state FROM admissions WHERE id=?').get(failure.id).state, 'unknown');
  await runtime.admission(application('excluded', '答案', at, newGroup));
  assert.equal(runtime.store.sql('SELECT COUNT(*) AS n FROM admissions').get().n, 3);
});

test('TestLocalAdvertisingSamplesAndReview', async () => {
  const policy = { messageAds: true, nicknameAds: true };
  const ads = [
    '北京家教QQ群987654321有想做家教的小伙伴 冲冲冲',
    '985博士团队 ✅专研本科、专升本毕业论文，承接毕业设计和研究生小论文 👉微信号①：98765432100',
    '本校线上超丨市 全场1折起 送到宿舍楼下 便宜还多 快递群内通知 🎓点一下：987654321',
    '双十一优惠多多，直接到寝，关键偶尔免单，大家可以进来看看987654321',
    '有没有同学帮忙抠图 去水印 一单20～80 可在家做 无押金 可开实习证明 有兴趣+Q群：987654321',
    '✅毕设 毕论 盲审硕博 ✅SCI CCFA EI会议 专利 软著 本校（承诺包过）',
    '找兼值 15O 日结 工作简单 在家在寝室都能做 有意➕Q裙：987654321',
    '双❶❶后招线上临时工9名，180一天，可按小时节 在家寝室都可以 有兴趣+QQ群:987654321',
  ];
  for (const body of ads) {
    const result = evaluate({ nickname: '普通群名片', body }, policy);
    assert.equal(result?.category, 'message-ad', body);
    assert.equal(result?.recall, true, body);
  }
  for (const body of ['➕ 喔 🤝', '✍🏻 ⭐', 'imageimage']) {
    assert.equal(evaluate({ nickname: '@阿亮学长1⃣️刷课2⃣️论文💯', body }, policy)?.recall, true);
    assert.equal(evaluate({ nickname: '普通群名片', body }, policy), null);
  }
  for (const body of ['今天去超市看看', '这份毕设还有哪些论文需要引用', '论文辅导有推荐吗']) {
    assert.equal(evaluate({ nickname: '普通群名片', body }, policy), null, body);
  }
  const review = evaluate({ nickname: '普通群名片', body: '看我头像就知道我是做什么的' }, policy);
  assert.equal(review?.state, 'review');
  const result = await classifyReview({ endpoint: 'http://127.0.0.1:1234', name: 'example' }, {
    nickname: '普通群名片', body: '看我头像 13812345678',
  }, ['近期 13987654321'], async (_url, request) => {
    assert.doesNotMatch(request.body, /13812345678|13987654321/);
    return new Response(JSON.stringify({ choices: [{ message: { content: '{"decision":"review","category":"unknown"}' } }] }));
  });
  assert.deepEqual(result, { decision: 'review', category: 'unknown' });
});

import { timingSafeEqual } from 'node:crypto';
import { setTimeout as pause } from 'node:timers/promises';
import { onebotEvent, officialApplication, officialMessage, officialRoom, parseAnswers } from './adapters.mjs';
import { canonicalMember, parseGroupConfig, scopeKey } from './config.mjs';
import { governanceReceipt, governanceScope } from './governance-policy.mjs';
import { evaluate, classifyReview, fingerprint } from './moderation.mjs';
import { GroupStore } from './store.mjs';

export const name = 'stuhelper-local-groups';
const management = new Set(['/加白', '/移白', '/群统计']);
const actionTitles = { recall: '撤回消息', 'clear-card': '清空群名片', warning: '警告', result: '结果通知', admission: '入群审批' };
const statuses = { done: '成功', unsupported: '通道不支持', expired: '超出时限', failed: '失败', unknown: '结果待核对', busy: '待人工处理', skipped: '已跳过' };
const safeLabel = value => value.replace(/[\r\n<>\[\]]/gu, ' ').trim().slice(0, 42);
const answerText = value => value.normalize('NFKC').toLowerCase().replace(/\s+/gu, ' ').trim();

function codeOf(error) {
  const code = error?.response?.data?.code ?? error?.data?.code ?? error?.retcode ?? error?.code;
  if (Number.isSafeInteger(code)) return String(code);
  return typeof code === 'string' && /^[A-Z0-9_]{1,25}$/.test(code) ? code : null;
}

function template(text, event, finding, actions = []) {
  const category = { 'nickname-ad': '群昵称广告', 'nickname-format': '群昵称格式', 'message-ad': '群发言广告' };
  const summary = actions.map(action => actionTitles[action.kind] + statuses[action.status]).join('，');
  return text.replace(/\{(type|results|member)\}/gu, (_tag, key) => ({
    type: category[finding.category], results: summary, member: safeLabel(event.nickname || event.accountName) || '群成员',
  })[key]);
}

function correctAnswer(answers, policy) {
  const expected = Buffer.from(policy.answerSha256, 'hex');
  return answers.some(candidate => {
    if (policy.question && answerText(candidate.question) !== answerText(policy.question)) return false;
    const value = answerText(candidate.answer);
    return !!value && timingSafeEqual(expected, Buffer.from(fingerprint(value), 'hex'));
  });
}

function identicalApplication(row, event) {
  if (canonicalMember('qq', row?.member_openid) !== event.memberId) return false;
  if (row.join_request_id === event.externalId) return true;
  if (!event.appliedAt || Date.parse(row.apply_at) !== Date.parse(event.appliedAt)) return false;
  const observed = parseAnswers(row.verify_info);
  return observed.length === event.answers.length && event.answers.every((entry, index) => {
    const match = observed[index];
    return answerText(match.question) === answerText(entry.question) && answerText(match.answer) === answerText(entry.answer);
  });
}

export function createGroupRuntime(options) {
  const { directory, readConfig, textElement } = options;
  const log = options.log ?? (() => {});
  const now = options.now ?? Date.now;
  const propagate = options.sleep ?? pause;
  let source = options.initialConfig ?? readConfig();
  let config = parseGroupConfig(source);
  let remoteSettings;
  let remoteGovernance;
  const governedScope = options.governanceTarget && governanceScope(options.governanceTarget);
  const store = new GroupStore(directory, config.capacityMiB);
  let stopped = false;
  let activeActions = 0;
  let activeModel = 0;
  let configRejected = false;
  const tasks = new Set();

  function seed(current) {
    store.transaction(() => {
      for (const [key, details] of current.seeds) store.seed(key, details);
    });
  }
  try { seed(config); } catch (error) {
    store.close();
    throw error;
  }

  function refresh() {
    const next = readConfig();
    if (next === source) return;
    const parsed = parseGroupConfig(next);
    store.configureCapacity(parsed.capacityMiB);
    seed(parsed);
    config = parsed;
    source = next;
    configRejected = false;
  }

  function job(operation) {
    if (stopped) return;
    const pending = Promise.resolve().then(operation).catch(error => {
      log('group operation failed', codeOf(error) ?? 'unknown');
    }).finally(() => tasks.delete(pending));
    tasks.add(pending);
    return pending;
  }

  const policyFor = scope => config.policies.get(scope) ?? config.defaults;
  function governanceFor(scope) {
    const base = policyFor(scope);
    if (scope !== governedScope) return { base, policy: base, revision: 0, ready: true };
    const remote = remoteGovernance;
    const policy = remote?.flags ? { ...base, ...remote.flags } : base;
    return { base, policy, policyId: remote?.policyId, revision: remote?.revision, ready: !!remote && performance.now() < remote.expires };
  }
  function canCheck(event, policy) {
    return !stopped && activeRoom(event.scope) && event.role === 'member' && !event.automated
      && !isAdmin(event) && !policy.exempt.has(event.memberId.toUpperCase());
  }
  function canModerate(event, decided) {
    const current = governanceFor(event.scope);
    return current.ready && decided.ready && current.policyId === decided.policyId && current.revision === decided.revision
      && current.base === decided.base && canCheck(event, current.policy);
  }
  const archiveSettings = () => {
    if (!options.managedArchiveSettings) return config;
    return remoteSettings && performance.now() < remoteSettings.expires ? remoteSettings : undefined;
  };
  const isAdmin = event => config.admins.has(scopeKey(event.platform, event.botId, event.memberId));
  function activeRoom(scope) {
    const room = store.room(scope);
    return !!room?.archive && !!room.present;
  }

  function setMembership(event, joined) {
    if (!event || stopped) return;
    const policy = archiveSettings()?.enrollment;
    const auto = !!policy?.enabled && policy.platforms.has(event.platform) && now() <= policy.until;
    store.membership(event, joined, auto, now());
  }

  function send(event, content, seq) {
    if (event.platform === 'qq') return event.bot.internal.sendMessage(event.groupId, {
      msg_type: 0, msg_id: event.externalId, msg_seq: seq, content,
    });
    return event.bot.sendMessage(event.groupId, [textElement(content)]);
  }

  function command(event) {
    const archived = activeRoom(event.scope);
    if (archived) store.capture(event, null, now());
    const stat = event.commandText === '/群统计';
    const enabled = event.commandText === '/加白';
    if (!stat && !store.setArchive(event, enabled, now())) return;
    if (enabled && !archived) store.capture(event, null, now());
    return job(() => action(event, null, 'command-reply', event.id, async signal => {
      if (stat) {
        if (!activeRoom(event.scope)) return send(event, '当前群的归档已关闭。', 1);
        const data = store.stats(event.scope, now());
        const names = data.rows.map((member, index) => (index + 1) + '. ' + (safeLabel(member.nickname) || '群成员') + ' ' + member.n + ' 条');
        return send(event, ['今天收到 ' + data.total + ' 条群消息，' + data.speakers + ' 位发送者。', ...names].join('\n'), 1);
      }
      if (!enabled) return send(event, '群归档已关闭。', 1);
      let note = '';
      if (event.platform === 'qq') {
        try {
          const state = await event.bot.internal.getBotGroupState(event.groupId);
          if (state.recv_msg_setting !== 'all') note = ' 群主可在 QQ 内开启全量接收以归档普通发言。';
        } catch {
          note = ' 全量消息权限待核对。';
        }
      }
      if (signal.aborted || !isAdmin(event) || !activeRoom(event.scope)) return 'skipped';
      return send(event, '群归档已开启。' + note, 1);
    }));
  }

  async function action(event, caseId, kind, reference, work, update) {
    if (stopped) return { kind, status: 'busy' };
    const id = fingerprint(JSON.stringify([event.scope, kind, reference]));
    if (!store.startAction(id, event.scope, caseId, kind, now())) return { kind, status: 'unknown' };
    let result = 'done';
    let code = null;
    if (activeActions >= 8) {
      result = 'busy';
    } else {
      let timer;
      const controller = new AbortController();
      activeActions++;
      try {
        const deadline = new Promise(resolve => {
          timer = setTimeout(() => {
            resolve({ status: 'unknown' });
            controller.abort();
          }, 6000);
        });
        const operation = Promise.resolve().then(() => work(controller.signal)).then(status => ({
          status: typeof status === 'string' ? status : 'done',
        }), error => {
          const errorCode = codeOf(error);
          if (kind === 'recall' && ['40064009', '40064010'].includes(errorCode)) return { status: 'done', code: errorCode };
          if (kind === 'recall' && errorCode === '40064004') return { status: 'expired', code: errorCode };
          return { status: errorCode && /^\d+$/.test(errorCode) ? 'failed' : 'unknown', code: errorCode };
        }).finally(() => { activeActions--; });
        const value = await Promise.race([operation, deadline]);
        result = value.status;
        code = value.code ?? null;
      } finally {
        clearTimeout(timer);
      }
    }
    store.finishAction(id, result, code, update);
    return { kind, status: result };
  }

  async function moderate(event, decided, finding, saved) {
    const { policy } = decided;
    const completed = [];
    if (policy.recall && finding.recall) {
      const result = await action(event, saved.caseId, 'recall', event.id, async signal => {
        if (signal.aborted || !canModerate(event, decided)) return 'skipped';
        if (event.platform === 'qq') {
          if (now() - event.sentAt >= 120000) return 'expired';
          await event.bot.internal.deleteMessage(event.groupId, event.externalId);
        } else {
          await event.bot.internal.deleteMsg(event.externalId);
        }
        return 'done';
      }, status => {
        if (status === 'done') store.recalled(event.scope, event.externalId);
      });
      completed.push(result);
    }
    if (policy.clearCard && finding.clearCard && saved.first) {
      const result = await action(event, saved.caseId, 'clear-card', saved.caseId, async signal => {
        if (signal.aborted || !canModerate(event, decided)) return 'skipped';
        if (event.platform !== 'onebot') return 'unsupported';
        const current = await event.bot.internal.getGroupMemberInfo(event.groupId, event.memberId, true);
        if (signal.aborted || !canModerate(event, decided)) return 'skipped';
        if (current?.card !== event.nickname || current?.role !== 'member') return 'skipped';
        await event.bot.internal.setGroupCard(event.groupId, event.memberId, '');
        if (signal.aborted || stopped) return 'unknown';
        const observed = await event.bot.internal.getGroupMemberInfo(event.groupId, event.memberId, true);
        return observed?.card === '' ? 'done' : 'unknown';
      });
      completed.push(result);
    }
    if (!canModerate(event, decided)) return;
    if (saved.first && policy.warning) {
      await action(event, saved.caseId, 'warning', saved.caseId, signal =>
        signal.aborted || !canModerate(event, decided) ? 'skipped' : send(event, template(policy.warning, event, finding), 2));
    }
    if (saved.first && policy.result) {
      await action(event, saved.caseId, 'result', saved.caseId, signal =>
        signal.aborted || !canModerate(event, decided) ? 'skipped' : send(event, template(policy.result, event, finding, completed), 3));
    }
  }

  function incoming(event) {
    if (!event || stopped) return;
    if (management.has(event.commandText) && isAdmin(event) && !event.automated) return command(event);
    if (!activeRoom(event.scope)) return;

    const decided = governanceFor(event.scope);
    const { policy } = decided;
    const view = { ...event, body: event.analysisBody };
    const finding = canCheck(event, policy) ? evaluate(view, policy) : null;
    const saved = store.capture(event, finding, now());
    if (!saved?.caseId || !finding) return;
    if (finding.state === 'violation') return job(() => {
      if (canModerate(event, decided)) return moderate(event, decided, finding, saved);
    });
    if (!config.model || activeModel >= 2) return;
    const recent = store.recent(event.scope, event.memberId, event.id);
    const selected = config.model;
    activeModel++;
    return job(async () => {
      try {
        if (!canCheck(event, policyFor(event.scope))) return;
        const decision = await classifyReview(selected, view, recent, options.fetcher);
        if (decision) store.modelDecision(saved.caseId, decision);
      } finally {
        activeModel--;
      }
    });
  }

  async function resolveQQRequest(event, signal) {
    for (const delay of [0, 450, 1150]) {
      if (delay) await propagate(delay, undefined, { signal });
      if (stopped || signal.aborted) return null;
      const response = await event.bot.internal.getJoinRequestList(event.groupId, { limit: 30 });
      const matches = Array.isArray(response?.list) ? response.list.filter(row => identicalApplication(row, event)) : [];
      if (matches.length === 1 && typeof matches[0].join_request_id === 'string' && matches[0].join_request_id) return matches[0].join_request_id;
      if (matches.length > 1) return null;
    }
    return null;
  }

  function admission(event) {
    if (!event || stopped) return;
    const policy = policyFor(event.scope);
    if (!activeRoom(event.scope)) return;
    const answer = !!policy.join && correctAnswer(event.answers, policy.join);
    let intent = 'review';
    const submitted = event.answers.some(entry => answerText(entry.answer));
    const reason = event.autoApproved ? 'provider-auto-approved' : !policy.join ? 'rule-unconfigured'
      : answer ? 'answer-accepted' : submitted ? 'answer-mismatch' : 'answer-missing';
    if (event.autoApproved) intent = 'approved';
    else if (answer) intent = 'approve';
    else if (submitted && policy.join?.onMismatch === 'decline') intent = 'decline';
    if (!store.saveAdmission(event, intent === 'approve' || intent === 'decline' ? 'checking' : intent, reason, now())) return;
    if (intent !== 'approve' && intent !== 'decline') return;

    return job(async () => {
      await action(event, null, 'admission', event.id, async signal => {
        if (!activeRoom(event.scope) || policyFor(event.scope).join !== policy.join) return 'skipped';
        if (event.platform === 'qq') {
          const id = await resolveQQRequest(event, signal);
          if (signal.aborted || stopped || !activeRoom(event.scope) || policyFor(event.scope).join !== policy.join) return 'skipped';
          if (!id) return 'unknown';
          await event.bot.internal.approveJoinRequest(event.groupId, event.memberId, { op: intent, join_request_id: id });
        } else {
          await event.bot.handleGuildMemberRequest(event.externalId, intent === 'approve');
        }
        return 'done';
      }, status => store.admissionState(event.id, status === 'done' ? (intent === 'approve' ? 'approved' : 'declined') : status));
    });
  }

  const reload = setInterval(() => {
    try { refresh(); } catch {
      if (!configRejected) log('group configuration rejected', 'invalid');
      configRejected = true;
    }
  }, 5000).unref();
  function pruneArchive() {
    const days = archiveSettings()?.retentionDays;
    if (days == null || stopped) return;
    try { store.prune(now(), days); } catch (error) {
      log('archive retention failed', codeOf(error) ?? 'unknown');
    }
  }
  const cleanup = setInterval(pruneArchive, 60000).unref();

  return {
    store, refresh, incoming, admission, pruneArchive,
    prepareArchiveSettings(policy) {
      if (!options.managedArchiveSettings || stopped) return;
      if (!store.acceptArchiveSettings(policy.revision, fingerprint(JSON.stringify(policy)))) return;
      if (remoteSettings?.revision !== policy.revision) remoteSettings = undefined;
      return leaseMs => {
        if (stopped) return false;
        remoteSettings = {
          revision: policy.revision,
          retentionDays: policy.retentionDays,
          enrollment: { ...policy.enrollment, platforms: new Set(policy.enrollment.platforms) },
          expires: performance.now() + leaseMs,
        };
        return true;
      };
    },
    pauseArchiveSettings() { remoteSettings = undefined; },
    prepareGovernancePolicy(snapshot) {
      if (!governedScope || stopped || snapshot.scope !== governedScope
        || !store.acceptGovernanceRevision(snapshot.policyId, snapshot.revision, fingerprint(JSON.stringify(snapshot.flags ?? null)))) return;
      if (remoteGovernance?.policyId !== snapshot.policyId || remoteGovernance?.revision !== snapshot.revision) {
        remoteGovernance = undefined;
      }
      const local = !snapshot.revision && governanceReceipt(policyFor(governedScope), options.governanceTarget.platform);
      const receipt = { policy_id: snapshot.policyId, revision: snapshot.revision, ...(local ? { local } : {}) };
      return {
        receipt,
        apply(leaseMs) {
          if (stopped) return false;
          remoteGovernance = { ...snapshot, expires: performance.now() + leaseMs };
          return true;
        },
      };
    },
    pauseGovernancePolicy() { remoteGovernance = undefined; },
    governancePolicyStatus() {
      const current = governanceFor(governedScope);
      if (!governedScope) return { state: 'local', revision: null };
      if (!current.ready) return { state: 'paused', revision: null };
      return { state: current.revision ? 'active' : 'local', revision: current.revision };
    },
    archiveSettingsStatus() {
      if (!options.managedArchiveSettings) return { state: 'local', revision: null };
      const current = archiveSettings();
      if (!current?.revision) return { state: 'paused', revision: null };
      return { state: 'active', revision: current.revision };
    },
    setMembership: (event, joined) => setMembership(event, joined),
    arrived: event => { if (event?.memberId && !stopped) store.memberJoined(event.scope, event.memberId); },
    recall: event => { if (event?.externalId && !stopped) store.recalled(event.scope, event.externalId); },
    async close() {
      if (stopped) return;
      stopped = true;
      clearInterval(reload);
      clearInterval(cleanup);
      await Promise.allSettled(tasks);
      store.close();
    },
  };
}

export function apply(ctx, options) {
  const service = options.runtime;
  const allowed = (event, receiver) => {
    try { return receiver(event()); } catch (error) {
      options.log?.('group event rejected', codeOf(error) ?? 'unknown');
    }
  };
  for (const type of ['qq/group-message-create', 'qq/group-at-message-create']) {
    ctx.on(type, (data, bot) => allowed(() => officialMessage(data, bot), service.incoming));
  }
  ctx.on('qq/group-join-request', (data, bot) => allowed(() => officialApplication(data, bot), service.admission));
  ctx.on('qq/group-add-robot', (data, bot) => allowed(() => officialRoom(data, bot), event => service.setMembership(event, true)));
  ctx.on('qq/group-del-robot', (data, bot) => allowed(() => officialRoom(data, bot), event => service.setMembership(event, false)));
  ctx.on('qq/group-member-add', (data, bot) => allowed(() => officialRoom(data, bot), service.arrived));
  const onebotHandlers = {
    message: service.incoming, request: service.admission, recalled: service.recall, 'member-joined': service.arrived,
    'robot-joined': event => service.setMembership(event, true), 'robot-left': event => service.setMembership(event, false),
  };
  ctx.on('internal/session', session => allowed(() => onebotEvent(session), converted => converted && onebotHandlers[converted.type](converted.event)));
  ctx.on('dispose', () => service.close());
}

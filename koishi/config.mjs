import { Buffer } from 'node:buffer';

export const validBot = value => typeof value === 'string' && /^[1-9][0-9]{4,31}$/.test(value);
export const validGroup = (platform, value) => typeof value === 'string' &&
  (platform === 'qq' ? /^[a-f0-9]{32}$/i : platform === 'onebot' && /^[1-9][0-9]{4,19}$/.test(value));
export const scopeKey = (platform, bot, group) => [platform, bot, platform === 'qq' ? group.toUpperCase() : group].join(':');
export const canonicalMember = (platform, member) => platform === 'qq' && typeof member === 'string' ? member.toUpperCase() : member;
export const ttlMs = days => days * 86400000;

function object(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Error('invalid group configuration');
  return value;
}

function list(value, max) {
  if (!Array.isArray(value) || value.length > max) throw Error('invalid group configuration list');
  return value;
}

function text(value, max) {
  if (typeof value !== 'string' || !value.trim() || value.length > max || value.includes('\0')) throw Error('invalid group configuration text');
  return value;
}

function integer(value, min, max) {
  if (!Number.isSafeInteger(value) || value < min || value > max) throw Error('invalid group configuration number');
  return value;
}

function boolean(value) {
  if (typeof value !== 'boolean') throw Error('invalid group configuration flag');
  return value;
}

function scoped(value, key) {
  const { platform, bot } = object(value);
  const id = value[key];
  if (!validBot(bot) || !validGroup(platform, id)) throw Error('invalid group identity');
  return scopeKey(platform, bot, id);
}

function policy(input = {}, base = {}) {
  const value = object(input);
  const flag = (name, fallback) => value[name] === undefined ? base[name] ?? fallback : boolean(value[name]);
  const pattern = value.nicknamePattern === undefined ? base.nicknamePattern : value.nicknamePattern === null
    ? null : text(value.nicknamePattern, 120);
  const warning = value.warning === undefined ? base.warning : value.warning === null ? null : text(value.warning, 400);
  const result = value.result === undefined ? base.result : value.result === null ? null : text(value.result, 400);
  const exemptions = value.exempt === undefined ? base.exempt ?? [] : list(value.exempt, 300).map(id => text(id, 128).toUpperCase());
  let join = base.join;
  if (value.join === null) join = null;
  else if (value.join !== undefined) {
    const configured = object(value.join);
    const answerSha256 = text(configured.answerSha256, 64);
    if (!/^[a-f0-9]{64}$/.test(answerSha256)) throw Error('invalid admission answer digest');
    join = {
      answerSha256,
      question: configured.question === undefined ? null : text(configured.question, 500),
      onMismatch: configured.onMismatch ?? 'review',
    };
    if (!['review', 'decline'].includes(join.onMismatch)) throw Error('invalid admission decision');
  }
  return {
    nicknamePattern: pattern ?? null,
    nicknameRegex: pattern ? new RegExp('^(?:' + pattern + ')$', 'u') : null,
    messageAds: flag('messageAds', true),
    nicknameAds: flag('nicknameAds', true),
    recall: flag('recall', false),
    clearCard: flag('clearCard', false),
    warning: warning ?? null,
    result: result ?? null,
    exempt: new Set(exemptions),
    join: join ?? null,
  };
}

export function parseGroupConfig(raw) {
  if (typeof raw !== 'string' || Buffer.byteLength(raw) > 65536) throw Error('invalid group configuration');
  const config = object(JSON.parse(raw));
  const seeds = new Map();
  for (const seed of list(config.seeds ?? [], 500)) {
    const key = scoped(seed, 'group');
    if (seeds.has(key)) throw Error('duplicate group seed');
    seeds.set(key, { platform: seed.platform, bot: seed.bot, group: seed.group, name: seed.name === undefined ? null : text(seed.name, 180) });
  }
  const admins = new Set(list(config.admins ?? [], 40).map(entry => scoped(entry, 'member')));
  const enrollment = object(config.automaticEnrollment ?? {});
  const enabled = boolean(enrollment.enabled ?? false);
  const platforms = list(enrollment.platforms ?? [], 2);
  if (platforms.some(value => value !== 'qq' && value !== 'onebot')) throw Error('invalid enrollment platform');
  const until = enrollment.until === undefined ? Infinity : Date.parse(text(enrollment.until, 40));
  if (enrollment.until !== undefined && !Number.isFinite(until)) throw Error('invalid enrollment deadline');
  const defaults = policy(config.defaults);
  const policies = new Map();
  for (const group of list(config.groups ?? [], 500)) {
    const key = scoped(group, 'group');
    if (policies.has(key)) throw Error('duplicate group policy');
    policies.set(key, policy(group.policy, defaults));
  }
  let model = null;
  if (config.model !== undefined) {
    const entry = object(config.model);
    const endpoint = new URL(text(entry.endpoint, 255));
    if (!['http:', 'https:'].includes(endpoint.protocol) || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) {
      throw Error('invalid model endpoint');
    }
    model = { endpoint: endpoint.href, name: text(entry.name, 80) };
  }
  const capacityMiB = config.capacityMiB ?? null;
  return {
    admins, seeds, policies, defaults, model,
    enrollment: { enabled, platforms: new Set(platforms), until },
    retentionDays: config.retentionDays === null ? null : integer(config.retentionDays ?? 30, 1, 365),
    capacityMiB: capacityMiB === null ? null : integer(capacityMiB, 64, 65536),
  };
}

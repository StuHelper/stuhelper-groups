import { canonicalMember, scopeKey, validBot, validGroup } from './config.mjs';
import { fingerprint } from './moderation.mjs';

function string(value, limit) {
  return typeof value === 'string' ? value.slice(0, limit) : '';
}

function numericOrString(value) {
  return Number.isSafeInteger(value) ? String(value) : typeof value === 'string' ? value : '';
}

function context(platform, bot, group) {
  const id = numericOrString(platform === 'qq' ? bot.config?.id : bot.selfId);
  const room = numericOrString(group);
  if (!validBot(id) || !validGroup(platform, room)) return;
  return { platform, bot, botId: id, groupId: room, scope: scopeKey(platform, id, room) };
}

export function timestamp(value, now = Date.now()) {
  const valueMs = Number.isSafeInteger(value) ? value * 1000 : Date.parse(value);
  return Number.isFinite(valueMs) && valueMs > 0 && valueMs < now + 600000 ? valueMs : now;
}

function message(base, info) {
  if (!base || !validGroup(base.platform, info.memberId) || !info.externalId || info.externalId.length > 2048) return;
  return { ...base, ...info, id: fingerprint(JSON.stringify([base.scope, info.metadata.providerIndex || info.externalId])) };
}

function attachments(list) {
  if (!Array.isArray(list)) return [];
  return list.slice(0, 20).map(attachment => ({
    type: string(attachment?.content_type ?? attachment?.type, 80),
    name: string(attachment?.filename, 180) || null,
    size: Number.isSafeInteger(attachment?.size) && attachment.size >= 0 ? attachment.size : null,
    width: Number.isSafeInteger(attachment?.width) && attachment.width > 0 ? attachment.width : null,
    height: Number.isSafeInteger(attachment?.height) && attachment.height > 0 ? attachment.height : null,
  }));
}

function roleOf(value) {
  return ['owner', 'admin', 'member'].includes(value) ? value : null;
}

export function officialMessage(data, bot) {
  if (bot?.platform !== 'qq' || !data?.author) return;
  const base = context('qq', bot, data.group_openid);
  const body = string(data.content, 32768);
  const analysisBody = body.replace(/<@(?:[a-f0-9]{32}|all|!\d+)>/giu, ' ').trim();
  const scene = Array.isArray(data.message_scene?.ext) ? data.message_scene.ext : [];
  const lookup = key => string(scene.find(item => typeof item === 'string' && item.startsWith(key))?.slice(key.length), 1024) || null;
  const mentions = Array.isArray(data.mentions) ? data.mentions.slice(0, 30).map(item => ({
    id: string(item?.member_openid ?? item?.id, 128), isBot: item?.is_you === true, scope: item?.scope === 'all' ? 'all' : 'single',
  })) : [];
  const media = attachments(data.attachments);
  const addressed = new Set([bot.selfId, bot.selfOpenid, ...mentions.filter(item => item.isBot).map(item => item.id)]
    .filter(id => typeof id === 'string').map(id => id.toUpperCase()));
  const commandText = body.replace(/<@([a-f0-9]{32}|!\d+)>/giu, (tag, id) => addressed.has(id.toUpperCase()) ? '' : tag).trim();
  return message(base, {
    memberId: canonicalMember('qq', data.author.member_openid),
    externalId: string(data.id, 2049),
    nickname: string(data.author.member_nickname, 200),
    nicknameKnown: typeof data.author.member_nickname === 'string',
    accountName: string(data.author.username, 200),
    role: roleOf(data.author.member_role),
    automated: data.author.bot === true,
    sentAt: timestamp(data.timestamp),
    body, analysisBody, commandText: media.length || data.ark_data || lookup('ref_msg_idx=') ? '' : commandText,
    kind: numericOrString(data.message_type) || '0',
    metadata: {
      attachments: media, referenced: lookup('ref_msg_idx='), providerIndex: lookup('msg_idx='), mentions,
      cardType: string(data.ark_data?.ark_type, 32) || null,
    },
  });
}

function localApplication(base, memberId, requestId, applyAt, answers, autoApproved) {
  if (!base || !validGroup(base.platform, memberId) || !requestId || requestId.length > 2048) return;
  const appliedAt = Date.parse(applyAt);
  return {
    ...base, memberId, externalId: requestId, appliedAt: Number.isFinite(appliedAt) ? new Date(appliedAt).toISOString() : null, answers, autoApproved,
    id: fingerprint(JSON.stringify([base.scope, memberId, Number.isFinite(appliedAt) ? appliedAt : requestId])),
  };
}

export function officialApplication(data, bot) {
  if (bot?.platform !== 'qq' || !data) return;
  return localApplication(context('qq', bot, data.group_openid), canonicalMember('qq', data.member_openid), string(data.join_request_id, 2049),
    data.apply_at, parseAnswers(data.verify_info), !!data.auto_approved);
}

export function officialRoom(data, bot) {
  if (bot?.platform !== 'qq' || !data) return;
  const base = context('qq', bot, data.group_openid);
  return base && { ...base, memberId: canonicalMember('qq', data.member_openid), sentAt: timestamp(data.timestamp) };
}

export function parseAnswers(verify) {
  if (!verify || typeof verify !== 'object') return [];
  if (verify.method === 'verify_message') return [{ question: '', answer: string(verify.verify_message, 2000) }];
  if (verify.method !== 'admin_review_qa' || !Array.isArray(verify.review_qa_list)) return [];
  return verify.review_qa_list.slice(0, 20).map(pair => ({
    question: string(pair?.question, 500), answer: string(pair?.answer, 2000),
  }));
}

function onebotMessage(data, base) {
  const segments = Array.isArray(data.message) ? data.message.slice(0, 128) : [];
  const text = segments.map(segment => segment?.type === 'text' ? string(segment.data?.text, 8192)
    : ['face', 'image', 'mface'].includes(segment?.type) ? ' image ' : ' ').join('').slice(0, 32768);
  const raw = string(data.message ?? data.raw_message, 32768);
  const withoutCQ = raw.replace(/\[CQ:[^\]]+\]/gu, segment => /\[CQ:(?:face|image|mface)[,\]]/.test(segment) ? ' image ' : ' ');
  const commandText = segments.length && segments.every(segment => segment?.type === 'text'
    || segment?.type === 'at' && numericOrString(segment.data?.qq) === base.botId) ? text.trim()
    : !segments.length && !raw.includes('[CQ:') ? raw.trim() : '';
  // Keep chronological text and segment types without transient attachment URLs or file credentials.
  const body = segments.length ? segments.map(segment => segment?.type === 'text'
    ? string(segment.data?.text, 32768)
    : '[' + string(segment?.type, 40) + (segment?.type === 'face' ? ':' + numericOrString(segment.data?.id).slice(0, 16) : '') + ']').join('').slice(0, 32768) : withoutCQ;
  const sender = data.sender ?? {};
  return message(base, {
    memberId: numericOrString(data.user_id),
    externalId: numericOrString(data.message_id),
    nickname: string(sender.card, 200),
    nicknameKnown: typeof sender.card === 'string',
    accountName: string(sender.nickname, 200),
    role: roleOf(sender.role),
    automated: numericOrString(data.user_id) === base.botId,
    sentAt: timestamp(data.time),
    body, commandText,
    analysisBody: segments.length ? text.trim() : withoutCQ.trim(),
    kind: 'onebot',
    metadata: {
      attachments: attachments(segments.filter(segment => ['image', 'file', 'record', 'video'].includes(segment?.type))
        .map(segment => ({ type: segment.type, filename: segment.data?.file_name, size: segment.data?.file_size }))),
      referenced: numericOrString(segments.find(segment => segment?.type === 'reply')?.data?.id) || null,
      mentions: segments.filter(segment => segment?.type === 'at').slice(0, 30).map(segment => {
        const id = numericOrString(segment.data?.qq);
        return { id, isBot: id === base.botId, scope: id === 'all' ? 'all' : 'single' };
      }),
    },
  });
}

function onebotAnswers(comment) {
  const input = string(comment, 2500);
  const answers = [];
  const pattern = /(?:^|\n)\s*问题[：:]\s*(.+?)\s*\n?\s*答案[：:]\s*([^\r\n]*)/gu;
  for (const match of input.matchAll(pattern)) answers.push({ question: match[1], answer: match[2] });
  return answers.length ? answers : input.trim() ? [{ question: '', answer: input }] : [];
}

export function onebotEvent(session) {
  const bot = session?.bot;
  const data = session?.onebot;
  if (session?.platform !== 'onebot' || bot?.platform !== 'onebot' || !data || data.self_tiny_id) return;
  const base = context('onebot', bot, data.group_id);
  if (!base || numericOrString(data.self_id) !== base.botId) return;
  if (data.post_type === 'message' && data.message_type === 'group') {
    return { type: 'message', event: onebotMessage(data, base) };
  }
  const memberId = numericOrString(data.user_id);
  if (data.post_type === 'request' && data.request_type === 'group' && data.sub_type === 'add') {
    const event = localApplication(base, memberId, string(data.flag, 2049), '', onebotAnswers(data.comment), false);
    return { type: 'request', event };
  }
  if (data.post_type !== 'notice') return;
  const event = { ...base, memberId, externalId: numericOrString(data.message_id), sentAt: timestamp(data.time) };
  if (data.notice_type === 'group_increase') return { type: memberId === base.botId ? 'robot-joined' : 'member-joined', event };
  if (data.notice_type === 'group_decrease' && memberId === base.botId) return { type: 'robot-left', event };
  if (data.notice_type === 'group_recall' && event.externalId) return { type: 'recalled', event };
}

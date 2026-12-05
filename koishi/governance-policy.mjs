import { scopeKey, validBot, validGroup } from './config.mjs';
import { createSettingsWorker } from './settings-worker.mjs';

const flagNames = { nickname_ads: 'nicknameAds', message_ads: 'messageAds', recall: 'recall', clear_card: 'clearCard' };

export function governanceScope(target) {
  if (typeof target !== 'object' || target === null || Object.keys(target).length !== 3
    || !validBot(target.bot) || !validGroup(target.platform, target.group)) {
    throw new Error('invalid governance scope');
  }
  return scopeKey(target.platform, target.bot, target.group);
}

export function governanceReceipt(policy, platform) {
  return {
    nickname_ads: policy.nicknameAds, message_ads: policy.messageAds, recall: policy.recall,
    clear_card: platform === 'onebot' && policy.clearCard,
  };
}

function parseSnapshot(value) {
  if (typeof value !== 'object' || value === null || Object.keys(value).length !== 2) throw new Error('invalid governance policy');
  const scope = governanceScope(value.target);
  const desired = value.desired;
  if (desired === null) return { scope, revision: 0 };
  if (typeof desired !== 'object' || !desired || Object.keys(desired).length !== 5
    || !Number.isSafeInteger(desired.revision) || desired.revision < 1
    || Object.keys(flagNames).some(key => typeof desired[key] !== 'boolean')
    || value.target.platform !== 'onebot' && desired.clear_card) {
    throw new Error('invalid governance revision');
  }
  const flags = Object.fromEntries(Object.entries(flagNames).map(([key, name]) => [name, desired[key]]));
  return { scope, revision: desired.revision, flags };
}

export function createGovernancePolicyWorker({ endpoint, credential, runtime, log }) {
  return createSettingsWorker({
    endpoint, credential, log, path: '/api/v1/groups/operations/governance-policy/worker',
    label: 'group governance',
    prepare: value => runtime.prepareGovernancePolicy(parseSnapshot(value)),
    pause: () => runtime.pauseGovernancePolicy(),
  });
}

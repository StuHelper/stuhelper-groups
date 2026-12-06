import { createSettingsWorker } from './settings-worker.mjs';

function readPolicy(value) {
  const enrollment = value?.automatic_enrollment;
  const days = value?.retention_days;
  if (typeof value !== 'object' || value === null || Object.keys(value).length !== 3
    || !Number.isSafeInteger(value.revision) || value.revision < 0
    || (days !== null && (!Number.isInteger(days) || days < 1 || days > 365))
    || typeof enrollment !== 'object' || enrollment === null || Object.keys(enrollment).length !== 3
    || typeof enrollment.enabled !== 'boolean' || !Array.isArray(enrollment.platforms)
    || enrollment.platforms.length !== new Set(enrollment.platforms).size
    || enrollment.platforms.some(platform => platform !== 'qq' && platform !== 'onebot')) {
    throw new Error('invalid archive settings');
  }
  const until = enrollment.until === null ? null : Date.parse(enrollment.until);
  if (until !== null && (!Number.isFinite(until) || typeof enrollment.until !== 'string')
    || enrollment.enabled && (until === null || enrollment.platforms.length === 0)
    || value.revision === 0 && (enrollment.enabled || days !== null)) {
    throw new Error('invalid archive settings');
  }
  return {
    revision: value.revision, retentionDays: days,
    enrollment: { enabled: enrollment.enabled, platforms: [...enrollment.platforms].sort(), until },
  };
}

export function createArchiveSettingsWorker({ endpoint, credential, runtime, log }) {
  return createSettingsWorker({
    endpoint, credential, log, path: '/api/v1/groups/operations/archive-settings/worker',
    label: 'archive settings',
    prepare(value) {
      const policy = readPolicy(value);
      const apply = runtime.prepareArchiveSettings(policy);
      return apply ? { receipt: { revision: policy.revision }, apply } : undefined;
    },
    pause: () => runtime.pauseArchiveSettings(),
  });
}

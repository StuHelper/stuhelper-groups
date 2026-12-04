const refreshMs = 5000;
const timeoutMs = 4000;
const maximumBody = 4096;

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

async function readJSON(response) {
  if (!response.ok || !response.body) {
    await response.body?.cancel();
    throw new Error('archive settings unavailable');
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let length = 0;
  let body = '';
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return JSON.parse(body + decoder.decode());
      length += value.length;
      if (length > maximumBody) throw new Error('invalid archive settings size');
      body += decoder.decode(value, { stream: true });
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

export function createArchiveSettingsWorker({ endpoint, credential, runtime, log = () => {} }) {
  const source = new URL(endpoint);
  const loopback = ['127.0.0.1', '[::1]', 'localhost'].includes(source.hostname);
  if (source.protocol !== 'https:' && !(source.protocol === 'http:' && loopback)
    || source.username || source.password || source.search || source.hash) {
    throw new Error('invalid archive settings origin');
  }
  const url = new URL('/api/v1/groups/operations/archive-settings/worker', source);
  let request;
  let controller;
  let timer;
  let failed = false;
  let stopped = false;

  function refresh() {
    if (stopped) return Promise.resolve(false);
    if (request) return request;
    controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(timeoutMs)]);
    request = Promise.resolve().then(async () => {
      try {
        const value = await credential();
        if (typeof value !== 'string' || !/^[A-Za-z0-9_-]{32,128}$/.test(value)) throw new Error('invalid archive settings credential');
        const headers = { Accept: 'application/json', Authorization: 'Bearer ' + value };
        const options = { signal, redirect: 'error', cache: 'no-store' };
        const reply = await fetch(url, { ...options, headers });
        const policy = readPolicy(await readJSON(reply));
        const apply = !stopped && runtime.prepareArchiveSettings(policy);
        if (!apply) throw new Error('stale archive settings');
        const confirmed = await fetch(url, { ...options, method: 'POST', headers: { ...headers, 'Content-Type': 'application/json' },
          body: JSON.stringify({ revision: policy.revision }) });
        if (confirmed.status !== 204 || !apply(refreshMs * 2 + timeoutMs)) {
          await confirmed.body?.cancel();
          throw new Error('archive settings unconfirmed');
        }
        failed = false;
        return true;
      } catch {
        runtime.pauseArchiveSettings();
        if (!stopped && !failed) log('archive settings unavailable', 'paused');
        failed = true;
        return false;
      } finally {
        request = undefined;
        controller = undefined;
      }
    });
    return request;
  }

  return {
    refresh,
    start() {
      if (timer || stopped) return;
      timer = setInterval(refresh, refreshMs).unref();
      void refresh();
    },
    async close() {
      stopped = true;
      clearInterval(timer);
      controller?.abort();
      runtime.pauseArchiveSettings();
      await request;
    },
  };
}

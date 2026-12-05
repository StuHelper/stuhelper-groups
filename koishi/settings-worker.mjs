const refreshMs = 5000;
const timeoutMs = 4000;
const maximumBody = 4096;

async function readJSON(response) {
  if (!response.ok || !response.body) {
    await response.body?.cancel();
    throw new Error('settings unavailable');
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
      if (length > maximumBody) throw new Error('invalid settings size');
      body += decoder.decode(value, { stream: true });
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

export function createSettingsWorker({
  endpoint, path, credential, prepare, pause, log = () => {}, label,
}) {
  const source = new URL(endpoint);
  const loopback = ['127.0.0.1', '[::1]', 'localhost'].includes(source.hostname);
  if (source.protocol !== 'https:' && !(source.protocol === 'http:' && loopback)
    || source.username || source.password || source.search || source.hash) {
    throw new Error('invalid settings origin');
  }
  const url = new URL(path, source);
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
        if (typeof value !== 'string' || !/^[A-Za-z0-9_-]{32,128}$/.test(value)) throw new Error('invalid settings credential');
        const headers = { Accept: 'application/json', Authorization: 'Bearer ' + value };
        const options = { signal, redirect: 'error', cache: 'no-store' };
        const reply = await fetch(url, { ...options, headers });
        const snapshot = await readJSON(reply);
        const prepared = !stopped && prepare(snapshot);
        if (!prepared) throw new Error('stale settings');
        const confirmed = await fetch(url, { ...options, method: 'POST', headers: { ...headers, 'Content-Type': 'application/json' },
          body: JSON.stringify(prepared.receipt) });
        if (confirmed.status !== 204 || !prepared.apply(refreshMs * 2 + timeoutMs)) {
          await confirmed.body?.cancel();
          throw new Error('settings unconfirmed');
        }
        failed = false;
        return true;
      } catch {
        pause();
        if (!stopped && !failed) log(label + ' unavailable', 'paused');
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
      pause();
      await request;
    },
  };
}

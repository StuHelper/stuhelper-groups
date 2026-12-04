import { officialMessage } from './adapters.mjs';
import { createArchiveSettingsWorker } from './archive-settings.mjs';
import { createGroupRuntime } from './index.mjs';

const { STUHELPER_TEST_ARCHIVE_DIR, STUHELPER_TEST_ARCHIVE_ENDPOINT, STUHELPER_TEST_ARCHIVE_CREDENTIAL } = process.env;
let now = Number(process.env.STUHELPER_TEST_ARCHIVE_NOW);
const seed = 'A'.repeat(32);
const bot = { platform: 'qq', config: { id: '12345' }, selfId: '11111', selfOpenid: 'F'.repeat(32), internal: {} };
const runtime = createGroupRuntime({
  directory: STUHELPER_TEST_ARCHIVE_DIR, managedArchiveSettings: true, now: () => now,
  readConfig: () => JSON.stringify({
    seeds: [{ platform: 'qq', bot: '12345', group: seed }],
    retentionDays: 1, automaticEnrollment: { enabled: true, platforms: ['qq', 'onebot'] },
  }),
});
const worker = createArchiveSettingsWorker({
  endpoint: STUHELPER_TEST_ARCHIVE_ENDPOINT,
  credential: () => STUHELPER_TEST_ARCHIVE_CREDENTIAL,
  runtime,
});
process.on('message', async ({ type, index, days, platform = 'qq' }) => {
  try {
    switch (type) {
      case 'pull':
        process.send({ applied: await worker.refresh(), status: runtime.archiveSettingsStatus() });
        break;
      case 'join': {
        const groupId = platform === 'qq' ? String(index).repeat(32) : String(index).repeat(8);
        const botId = platform === 'qq' ? '12345' : '1234567';
        const scope = [platform, botId, groupId].join(':');
        runtime.setMembership({ scope, platform, botId, groupId, sentAt: now }, true);
        process.send({ allowed: runtime.store.room(scope).archive === 1 });
        break;
      }
      case 'seed':
        runtime.incoming(officialMessage({
          group_openid: seed, id: 'fixture-' + (index ?? 0), timestamp: new Date(now).toISOString(), content: 'fixture',
          author: { member_openid: 'C'.repeat(32), member_role: 'member', member_nickname: 'fixture' },
        }, bot));
        process.send({ messages: runtime.store.summary().messages });
        break;
      case 'prune':
        if (days) now += days * 86400000;
        runtime.pruneArchive();
        process.send({ messages: runtime.store.summary().messages });
        break;
      case 'close':
        await worker.close();
        await runtime.close();
        process.send({ closed: true }, () => process.disconnect());
        break;
    }
  } catch (error) {
    process.send({ error: error.name });
  }
});

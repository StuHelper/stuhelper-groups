import { closeSync, constants, fstatSync, openSync } from 'node:fs';
import { randomUUID } from 'node:crypto';
import { DatabaseSync } from 'node:sqlite';
import { join } from 'node:path';
import { ttlMs } from './config.mjs';

const schema = [
  'CREATE TABLE IF NOT EXISTS rooms (scope TEXT PRIMARY KEY, platform TEXT NOT NULL, bot TEXT NOT NULL, group_id TEXT NOT NULL, name TEXT, archive INTEGER NOT NULL, present INTEGER NOT NULL, manual INTEGER NOT NULL DEFAULT 0, membership_at INTEGER NOT NULL DEFAULT 0)',
  'CREATE TABLE IF NOT EXISTS messages (id TEXT PRIMARY KEY, scope TEXT NOT NULL, external_id TEXT NOT NULL, member TEXT NOT NULL, nickname TEXT NOT NULL, account_name TEXT NOT NULL, role TEXT, said_at INTEGER NOT NULL, received_at INTEGER NOT NULL, day TEXT NOT NULL, body TEXT NOT NULL, kind TEXT NOT NULL, metadata TEXT NOT NULL, recalled INTEGER NOT NULL DEFAULT 0, UNIQUE(scope,external_id))',
  'CREATE INDEX IF NOT EXISTS messages_scope_time ON messages(scope, received_at)',
  'CREATE INDEX IF NOT EXISTS messages_ttl ON messages(received_at)',
  'CREATE INDEX IF NOT EXISTS messages_member_time ON messages(scope,member,received_at DESC)',
  'CREATE TABLE IF NOT EXISTS daily (scope TEXT NOT NULL, day TEXT NOT NULL, member TEXT NOT NULL, n INTEGER NOT NULL, last_at INTEGER NOT NULL, nickname TEXT NOT NULL, PRIMARY KEY(scope,day,member))',
  'CREATE TABLE IF NOT EXISTS violations (id TEXT PRIMARY KEY, scope TEXT NOT NULL, member TEXT NOT NULL, category TEXT NOT NULL, state TEXT NOT NULL, signature TEXT NOT NULL, evidence TEXT NOT NULL, first_message TEXT NOT NULL, started_at INTEGER NOT NULL, last_at INTEGER NOT NULL, occurrences INTEGER NOT NULL)',
  'CREATE INDEX IF NOT EXISTS violations_episode ON violations(scope,member,category,signature,last_at)',
  'CREATE INDEX IF NOT EXISTS violations_expiry ON violations(last_at)',
  'CREATE TABLE IF NOT EXISTS actions (id TEXT PRIMARY KEY, scope TEXT NOT NULL, case_id TEXT, kind TEXT NOT NULL, status TEXT NOT NULL, code TEXT, time INTEGER NOT NULL)',
  'CREATE INDEX IF NOT EXISTS actions_expiry ON actions(time)',
  'CREATE TABLE IF NOT EXISTS admissions (id TEXT PRIMARY KEY, scope TEXT NOT NULL, member TEXT NOT NULL, request_id TEXT NOT NULL, applied_at TEXT, state TEXT NOT NULL, reason TEXT NOT NULL, time INTEGER NOT NULL)',
  'CREATE INDEX IF NOT EXISTS admissions_expiry ON admissions(time)',
  'CREATE INDEX IF NOT EXISTS admissions_member ON admissions(scope,member,time DESC)',
  'CREATE TABLE IF NOT EXISTS audit (id INTEGER PRIMARY KEY, scope TEXT NOT NULL, actor TEXT NOT NULL, kind TEXT NOT NULL, time INTEGER NOT NULL, event_id TEXT UNIQUE)',
  'CREATE INDEX IF NOT EXISTS audit_expiry ON audit(time)',
  'CREATE TABLE IF NOT EXISTS governance_revisions (policy_id TEXT PRIMARY KEY, revision INTEGER NOT NULL, digest TEXT NOT NULL)',
  'CREATE TABLE IF NOT EXISTS archive_settings_revision (id INTEGER PRIMARY KEY CHECK(id = 1), revision INTEGER NOT NULL, digest TEXT NOT NULL)',
];

function openArchive(directory) {
  const path = join(directory, 'archive.db');
  const fd = openSync(path, constants.O_CREAT | constants.O_RDWR | constants.O_NOFOLLOW | constants.O_NONBLOCK, 0o600);
  try {
    const stat = fstatSync(fd);
    if (!stat.isFile() || stat.mode & 0o077 || stat.uid !== process.getuid()) throw Error('invalid local archive file permission');
  } finally {
    closeSync(fd);
  }
  return new DatabaseSync(path);
}

const chinaDay = new Intl.DateTimeFormat('sv-SE', { timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit' });
const dayFor = value => chinaDay.format(value);

export class GroupStore {
  constructor(directory, initialCapacity) {
    this.db = openArchive(directory);
    this.statements = new Map();
    try {
      this.db.exec('PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=250; PRAGMA journal_size_limit=16777216; PRAGMA secure_delete=ON');
      this.defaultMaxPageCount = this.db.prepare('PRAGMA max_page_count').get().max_page_count;
      const version = this.db.prepare('PRAGMA user_version').get().user_version;
      if (version > 1) throw Error('unsupported local group archive schema');
      this.transaction(() => {
        for (const statement of schema) this.db.exec(statement);
        this.db.exec('PRAGMA user_version=1');
        this.db.exec("UPDATE actions SET status='unknown' WHERE status='running'");
        this.db.exec("UPDATE admissions SET state='unknown' WHERE state='checking'");
      });
      this.configureCapacity(initialCapacity);
    } catch (error) {
      this.db.close();
      throw error;
    }
  }

  configureCapacity(mib) {
    let pages = this.defaultMaxPageCount;
    if (mib !== null) {
      const size = this.db.prepare('PRAGMA page_size').get().page_size;
      pages = Math.floor(mib * 1048576 / size);
    }
    if (!Number.isSafeInteger(pages) || pages < 1) throw Error('invalid local group archive capacity');
    this.db.exec('PRAGMA max_page_count=' + pages);
  }

  close() { this.db.close(); }

  sql(query) {
    let stmt = this.statements.get(query);
    if (!stmt) {
      stmt = this.db.prepare(query);
      this.statements.set(query, stmt);
    }
    return stmt;
  }

  acceptArchiveSettings(revision, digest) {
    return this.transaction(() => {
      const prior = this.sql('SELECT revision,digest FROM archive_settings_revision WHERE id=1').get();
      if (prior && revision <= prior.revision) return revision === prior.revision && digest === prior.digest;
      this.sql('INSERT INTO archive_settings_revision VALUES (1,?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,digest=excluded.digest')
        .run(revision, digest);
      return true;
    });
  }

  acceptGovernanceRevision(policyId, revision, digest) {
    return this.transaction(() => {
      const prior = this.sql('SELECT revision,digest FROM governance_revisions WHERE policy_id=?').get(policyId);
      if (prior && revision <= prior.revision) return revision === prior.revision && digest === prior.digest;
      if (revision > 0) {
        this.sql('INSERT INTO governance_revisions VALUES (?,?,?) ON CONFLICT(policy_id) DO UPDATE SET revision=excluded.revision,digest=excluded.digest')
          .run(policyId, revision, digest);
      }
      return true;
    });
  }

  transaction(callback) {
    this.db.exec('BEGIN IMMEDIATE');
    try {
      const value = callback();
      this.db.exec('COMMIT');
      return value;
    } catch (error) {
      if (this.db.isTransaction) this.db.exec('ROLLBACK');
      throw error;
    }
  }

  room(scope) {
    return this.sql('SELECT * FROM rooms WHERE scope=?').get(scope);
  }

  seed(scope, group) {
    this.sql(`INSERT INTO rooms(scope,platform,bot,group_id,name,archive,present) VALUES(?,?,?,?,?,1,1)
      ON CONFLICT(scope) DO UPDATE SET name=COALESCE(excluded.name,rooms.name),
      archive=CASE WHEN rooms.manual=0 AND rooms.present=1 THEN 1 ELSE rooms.archive END`)
      .run(scope, group.platform, group.bot, group.group, group.name);
  }

  membership(event, joined, enroll, now) {
    this.transaction(() => {
      const before = this.room(event.scope);
      if (before && (before.membership_at > event.sentAt || before.membership_at === event.sentAt && joined)) return;
      if (joined) {
        this.sql(`INSERT INTO rooms(scope,platform,bot,group_id,archive,present,membership_at) VALUES(?,?,?,?,?,1,?)
         ON CONFLICT(scope) DO UPDATE SET present=1, archive=CASE WHEN rooms.manual=0 AND rooms.present=0
         THEN MAX(rooms.archive,excluded.archive) ELSE rooms.archive END,membership_at=excluded.membership_at`)
          .run(event.scope, event.platform, event.botId, event.groupId, Number(enroll), event.sentAt);
        const after = this.room(event.scope);
        if (after.archive && !before?.archive) this.audit(event.scope, 'gateway', 'auto-enroll', now);
      } else {
        this.sql(`INSERT INTO rooms(scope,platform,bot,group_id,archive,present,membership_at) VALUES(?,?,?,?,0,0,?)
          ON CONFLICT(scope) DO UPDATE SET present=0,membership_at=excluded.membership_at`)
          .run(event.scope, event.platform, event.botId, event.groupId, event.sentAt);
      }
    });
  }

  setArchive(event, enabled, now) {
    return this.transaction(() => {
      if (this.room(event.scope)?.membership_at > event.sentAt) return false;
      if (!this.audit(event.scope, event.memberId, enabled ? 'enable-archive' : 'disable-archive', now, event.id)) return false;
      this.sql(`INSERT INTO rooms(scope,platform,bot,group_id,archive,present,manual,membership_at) VALUES(?,?,?,?,?,1,1,?)
        ON CONFLICT(scope) DO UPDATE SET archive=excluded.archive,manual=1,present=1,membership_at=excluded.membership_at`)
        .run(event.scope, event.platform, event.botId, event.groupId, Number(enabled), event.sentAt);
      return true;
    });
  }

  audit(scope, member, kind, now, eventId = null) {
    return !!this.sql('INSERT OR IGNORE INTO audit(scope,actor,kind,time,event_id) VALUES(?,?,?,?,?)').run(scope, member, kind, now, eventId).changes;
  }

  capture(message, finding, received) {
    return this.transaction(() => {
      const day = dayFor(message.sentAt);
      const added = this.sql(`INSERT OR IGNORE INTO messages
        (id,scope,external_id,member,nickname,account_name,role,said_at,received_at,day,body,kind,metadata) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`)
        .run(message.id, message.scope, message.externalId, message.memberId, message.nickname, message.accountName, message.role, message.sentAt,
          received, day, message.body, message.kind, JSON.stringify(message.metadata));
      if (!added.changes) return null;
      this.sql(`INSERT INTO daily(scope,day,member,n,last_at,nickname) VALUES(?,?,?,1,?,?)
        ON CONFLICT(scope,day,member) DO UPDATE SET n=n+1, nickname=CASE WHEN excluded.last_at>=last_at
        THEN excluded.nickname ELSE nickname END,last_at=MAX(last_at,excluded.last_at)`)
        .run(message.scope, day, message.memberId, message.sentAt, message.nickname || message.accountName);
      if (!finding) return { caseId: null };
      const recurring = finding.category.startsWith('nickname-')
        ? this.sql('SELECT id FROM violations WHERE scope=? AND member=? AND category=? AND signature=? AND last_at>=? ORDER BY last_at DESC LIMIT 1')
          .get(message.scope, message.memberId, finding.category, finding.signature, received - 15 * 60000)
        : null;
      if (recurring) {
        this.sql('UPDATE violations SET occurrences=occurrences+1,last_at=? WHERE id=?').run(received, recurring.id);
        return { caseId: recurring.id, first: false };
      }
      const id = randomUUID();
      this.sql('INSERT INTO violations VALUES(?,?,?,?,?,?,?,?,?,?,1)')
        .run(id, message.scope, message.memberId, finding.category, finding.state, finding.signature, finding.evidence,
          message.id, received, received);
      return { caseId: id, first: true };
    });
  }

  recent(scope, member, id) {
    return this.sql('SELECT body FROM messages WHERE scope=? AND member=? AND id<>? ORDER BY received_at DESC LIMIT 3')
      .all(scope, member, id).map(row => row.body);
  }

  modelDecision(id, decision) {
    this.sql('UPDATE violations SET state=?,evidence=? WHERE id=? AND state=?')
      .run(decision.decision === 'ad' ? 'model-ad' : decision.decision, decision.category, id, 'review');
  }

  startAction(id, scope, caseId, kind, now) {
    return !!this.sql("INSERT OR IGNORE INTO actions VALUES(?,?,?,?, 'running',NULL,?)").run(id, scope, caseId, kind, now).changes;
  }

  finishAction(id, status, code, update) {
    this.transaction(() => {
      this.sql('UPDATE actions SET status=?,code=? WHERE id=?').run(status, code, id);
      update?.(status);
    });
  }

  recalled(scope, externalId) {
    this.sql('UPDATE messages SET recalled=1 WHERE scope=? AND external_id=?').run(scope, externalId);
  }

  saveAdmission(event, state, reason, now) {
    return !!this.sql('INSERT OR IGNORE INTO admissions VALUES(?,?,?,?,?,?,?,?)')
      .run(event.id, event.scope, event.memberId, event.externalId, event.appliedAt, state, reason, now).changes;
  }

  admissionState(id, state) {
    this.sql("UPDATE admissions SET state=? WHERE id=? AND state<>'joined'").run(state, id);
  }

  memberJoined(scope, member) {
    this.sql("UPDATE admissions SET state='joined' WHERE id=(SELECT id FROM admissions WHERE scope=? AND member=? AND state<>'declined' ORDER BY time DESC LIMIT 1)")
      .run(scope, member);
  }

  stats(scope, now) {
    const rows = this.sql('SELECT member,n,nickname FROM daily WHERE scope=? AND day=? ORDER BY n DESC, member LIMIT 5')
      .all(scope, dayFor(now));
    const totals = this.sql('SELECT COALESCE(SUM(n),0) AS total,count(*) AS speakers FROM daily WHERE scope=? AND day=?')
      .get(scope, dayFor(now));
    return { ...totals, rows };
  }

  summary() {
    return {
      rooms: this.sql('SELECT scope,name,platform,archive,present FROM rooms ORDER BY scope').all(),
      messages: Number(this.sql('SELECT count(*) AS n FROM messages').get().n),
      violations: Number(this.sql("SELECT count(*) AS n FROM violations WHERE state IN ('violation','model-ad')").get().n),
    };
  }

  prune(now, days) {
    const cutoff = now - ttlMs(days);
    const prune = {
      'DELETE FROM messages WHERE id IN (SELECT id FROM messages WHERE received_at<? ORDER BY received_at LIMIT 500)': cutoff,
      'DELETE FROM violations WHERE id IN (SELECT id FROM violations WHERE last_at<? ORDER BY last_at LIMIT 500)': cutoff,
      'DELETE FROM actions WHERE id IN (SELECT id FROM actions WHERE time<? ORDER BY time LIMIT 500)': cutoff,
      'DELETE FROM admissions WHERE id IN (SELECT id FROM admissions WHERE time<? ORDER BY time LIMIT 500)': cutoff,
      'DELETE FROM audit WHERE id IN (SELECT id FROM audit WHERE time<? ORDER BY time LIMIT 500)': cutoff,
    };
    for (const [statement, maximum] of Object.entries(prune)) this.sql(statement).run(maximum);
    this.sql('DELETE FROM daily WHERE rowid IN (SELECT rowid FROM daily WHERE day<? LIMIT 500)').run(dayFor(cutoff));
    this.db.exec('PRAGMA incremental_vacuum(64)');
  }
}

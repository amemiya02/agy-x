-- agy-x schema v1

CREATE TABLE IF NOT EXISTS kv (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS workspaces (
  root           TEXT PRIMARY KEY,
  active_profile TEXT,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS conversations (
  id              TEXT PRIMARY KEY,
  workspace_root  TEXT NOT NULL DEFAULT '',
  transcript_path TEXT NOT NULL DEFAULT '',
  model           TEXT NOT NULL DEFAULT '',
  worktree        TEXT NOT NULL DEFAULT '',
  turn_index      INTEGER NOT NULL DEFAULT 0,
  last_user_input TEXT NOT NULL DEFAULT '',
  started_at      INTEGER NOT NULL,
  last_seen_at    INTEGER NOT NULL,
  last_event      TEXT NOT NULL DEFAULT '',
  finalized_at    INTEGER
);
CREATE INDEX IF NOT EXISTS conversations_workspace ON conversations(workspace_root, last_seen_at);

CREATE TABLE IF NOT EXISTS hook_events (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL DEFAULT '',
  event           TEXT NOT NULL,
  tool_name       TEXT NOT NULL DEFAULT '',
  decision        TEXT NOT NULL DEFAULT '',
  latency_us      INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS hook_events_time ON hook_events(created_at);

CREATE TABLE IF NOT EXISTS policy_audit (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL DEFAULT '',
  workspace_root  TEXT NOT NULL DEFAULT '',
  tool_call_id    TEXT NOT NULL DEFAULT '',
  tool_name       TEXT NOT NULL,
  subject         TEXT NOT NULL DEFAULT '',
  decision        TEXT NOT NULL,
  rule_id         TEXT NOT NULL DEFAULT '',
  reason          TEXT NOT NULL DEFAULT '',
  profile         TEXT NOT NULL DEFAULT '',
  sandbox_mode    TEXT NOT NULL DEFAULT '',
  wrapped         INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS policy_audit_conv ON policy_audit(conversation_id, created_at);

CREATE TABLE IF NOT EXISTS escalations (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL,
  workspace_root  TEXT NOT NULL DEFAULT '',
  command_hash    TEXT NOT NULL,
  command         TEXT NOT NULL,
  kind            TEXT NOT NULL,
  detail          TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL, -- failed | requested | consumed | expired
  tool_call_id    TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS escalations_lookup ON escalations(conversation_id, command_hash, state);

CREATE TABLE IF NOT EXISTS checkpoints (
  id              TEXT PRIMARY KEY,
  workspace_root  TEXT NOT NULL,
  conversation_id TEXT NOT NULL DEFAULT '',
  turn_index      INTEGER NOT NULL DEFAULT 0,
  kind            TEXT NOT NULL, -- turn | patch | tool | manual | rewind-safety | stop
  label           TEXT NOT NULL DEFAULT '',
  tree_oid        TEXT NOT NULL,
  commit_oid      TEXT NOT NULL,
  parent_id       TEXT NOT NULL DEFAULT '',
  files_changed   INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS checkpoints_ws ON checkpoints(workspace_root, created_at);
CREATE INDEX IF NOT EXISTS checkpoints_conv ON checkpoints(conversation_id, created_at);

CREATE TABLE IF NOT EXISTS checkpoint_blobs (
  checkpoint_id TEXT NOT NULL,
  path          TEXT NOT NULL,
  blob_oid      TEXT NOT NULL,
  mode          TEXT NOT NULL DEFAULT '100644',
  reason        TEXT NOT NULL DEFAULT '', -- delete | pre-write | ignored
  created_at    INTEGER NOT NULL,
  PRIMARY KEY (checkpoint_id, path)
);

CREATE TABLE IF NOT EXISTS transcript_cursors (
  path            TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL DEFAULT '',
  inode           TEXT NOT NULL DEFAULT '',
  offset          INTEGER NOT NULL DEFAULT 0,
  size            INTEGER NOT NULL DEFAULT 0,
  last_step       INTEGER NOT NULL DEFAULT -1,
  updated_at      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS transcript_steps (
  conversation_id   TEXT NOT NULL,
  step_index        INTEGER NOT NULL,
  turn_index        INTEGER NOT NULL DEFAULT 0,
  type              TEXT NOT NULL,
  source            TEXT NOT NULL DEFAULT '',
  status            TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL DEFAULT 0,
  model             TEXT NOT NULL DEFAULT '',
  input_tokens      INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens     INTEGER NOT NULL DEFAULT 0,
  content_bytes     INTEGER NOT NULL DEFAULT 0,
  tool_name         TEXT NOT NULL DEFAULT '',
  tool_target       TEXT NOT NULL DEFAULT '',
  tool_server       TEXT NOT NULL DEFAULT '',
  exit_code         INTEGER,
  error             TEXT NOT NULL DEFAULT '',
  truncated         INTEGER NOT NULL DEFAULT 0,
  summary           TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (conversation_id, step_index)
);
CREATE INDEX IF NOT EXISTS transcript_steps_turn ON transcript_steps(conversation_id, turn_index);

CREATE TABLE IF NOT EXISTS turns (
  conversation_id   TEXT NOT NULL,
  turn_index        INTEGER NOT NULL,
  started_at        INTEGER NOT NULL DEFAULT 0,
  ended_at          INTEGER NOT NULL DEFAULT 0,
  user_input        TEXT NOT NULL DEFAULT '',
  input_tokens      INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens     INTEGER NOT NULL DEFAULT 0,
  steps             INTEGER NOT NULL DEFAULT 0,
  tool_calls        INTEGER NOT NULL DEFAULT 0,
  extracted_at      INTEGER,
  PRIMARY KEY (conversation_id, turn_index)
);

CREATE TABLE IF NOT EXISTS memory_staging (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL DEFAULT '',
  workspace_root  TEXT NOT NULL DEFAULT '',
  kind            TEXT NOT NULL,
  content         TEXT NOT NULL,
  scope_path      TEXT NOT NULL DEFAULT '',
  evidence_json   TEXT NOT NULL DEFAULT '{}',
  fingerprint     TEXT NOT NULL,
  confidence      REAL NOT NULL DEFAULT 0.5,
  created_at      INTEGER NOT NULL,
  processed_at    INTEGER
);
CREATE INDEX IF NOT EXISTS memory_staging_pending ON memory_staging(processed_at);

CREATE TABLE IF NOT EXISTS memories (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  workspace_root TEXT NOT NULL DEFAULT '',
  kind           TEXT NOT NULL,
  content        TEXT NOT NULL,
  scope_path     TEXT NOT NULL DEFAULT '',
  fingerprint    TEXT NOT NULL,
  evidence_json  TEXT NOT NULL DEFAULT '{}',
  status         TEXT NOT NULL DEFAULT 'active', -- pending | active | pinned | stale | archived
  utility        REAL NOT NULL DEFAULT 0.5,
  hits           INTEGER NOT NULL DEFAULT 1,
  injections     INTEGER NOT NULL DEFAULT 0,
  stale_reason   TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  last_used_at   INTEGER,
  UNIQUE (workspace_root, fingerprint)
);
CREATE INDEX IF NOT EXISTS memories_status ON memories(workspace_root, status);

CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
  content, kind, scope_path,
  content='memories', content_rowid='id', tokenize='porter unicode61'
);
CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
  INSERT INTO memories_fts(rowid, content, kind, scope_path) VALUES (new.id, new.content, new.kind, new.scope_path);
END;
CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, content, kind, scope_path) VALUES ('delete', old.id, old.content, old.kind, old.scope_path);
END;
CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE OF content, kind, scope_path ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, content, kind, scope_path) VALUES ('delete', old.id, old.content, old.kind, old.scope_path);
  INSERT INTO memories_fts(rowid, content, kind, scope_path) VALUES (new.id, new.content, new.kind, new.scope_path);
END;

CREATE TABLE IF NOT EXISTS memory_audit (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  memory_id  INTEGER NOT NULL,
  action     TEXT NOT NULL,
  actor      TEXT NOT NULL DEFAULT 'system',
  detail     TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_audit_mem ON memory_audit(memory_id, created_at);

CREATE TABLE IF NOT EXISTS injections (
  conversation_id TEXT NOT NULL,
  kind            TEXT NOT NULL,
  fingerprint     TEXT NOT NULL,
  created_at      INTEGER NOT NULL,
  PRIMARY KEY (conversation_id, kind, fingerprint)
);

CREATE TABLE IF NOT EXISTS gate_runs (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL,
  workspace_root  TEXT NOT NULL DEFAULT '',
  attempt         INTEGER NOT NULL,
  status          TEXT NOT NULL, -- pass | fail | skipped | released | error
  error_hash      TEXT NOT NULL DEFAULT '',
  summary         TEXT NOT NULL DEFAULT '',
  report          TEXT NOT NULL DEFAULT '',
  checks_json     TEXT NOT NULL DEFAULT '[]',
  files_json      TEXT NOT NULL DEFAULT '[]',
  duration_ms     INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS gate_runs_conv ON gate_runs(conversation_id, created_at);

CREATE TABLE IF NOT EXISTS circuit_state (
  conversation_id TEXT PRIMARY KEY,
  attempts        INTEGER NOT NULL DEFAULT 0,
  last_hash       TEXT NOT NULL DEFAULT '',
  repeat_count    INTEGER NOT NULL DEFAULT 0,
  state           TEXT NOT NULL DEFAULT 'closed', -- closed | open | released
  blocker_report  TEXT NOT NULL DEFAULT '',
  updated_at      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS worktrees (
  workspace_root  TEXT NOT NULL,
  name            TEXT NOT NULL,
  path            TEXT NOT NULL,
  branch          TEXT NOT NULL,
  base_ref        TEXT NOT NULL,
  base_oid        TEXT NOT NULL,
  task            TEXT NOT NULL DEFAULT '',
  status          TEXT NOT NULL, -- active | verified | merged | conflict | abandoned | removed
  conversation_id TEXT NOT NULL DEFAULT '',
  last_verify     TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  PRIMARY KEY (workspace_root, name)
);

CREATE TABLE IF NOT EXISTS compactions (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  conversation_id TEXT NOT NULL,
  intent          TEXT NOT NULL DEFAULT '',
  brief           TEXT NOT NULL,
  created_at      INTEGER NOT NULL,
  injected_at     INTEGER
);
CREATE INDEX IF NOT EXISTS compactions_conv ON compactions(conversation_id, created_at);

CREATE TABLE IF NOT EXISTS ui_state (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sandbox_acl_cache (
  root       TEXT PRIMARY KEY,
  sid        TEXT NOT NULL,
  mode       TEXT NOT NULL,
  applied_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS mcp_probe_cache (
  server      TEXT PRIMARY KEY,
  config_hash TEXT NOT NULL,
  tools       INTEGER NOT NULL DEFAULT 0,
  schema_bytes INTEGER NOT NULL DEFAULT 0,
  detail_json TEXT NOT NULL DEFAULT '{}',
  probed_at   INTEGER NOT NULL
);

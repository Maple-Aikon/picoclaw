package seahorse

import (
	"database/sql"
	"fmt"

	"github.com/sipeed/picoclaw/pkg/logger"
)

// SQL statements for FTS5 tables with trigram tokenizer.
const (
	sqlCreateSummariesFTS = `CREATE VIRTUAL TABLE IF NOT EXISTS summaries_fts USING fts5(
		summary_id,
		content,
		tokenize="trigram"
	)`
	sqlCreateMessagesFTS = `CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
		message_id,
		content,
		tokenize="trigram"
	)`
	// sqlCreateMessagePartsFTS indexes the RAW tool-call arguments of every
	// message part.
	//
	// PR1 (decision (iii)): tool arguments are removed from
	// `messages.content` (the provider-facing text), so the only place a
	// full-text search can still find them is `message_parts.arguments`.
	// This virtual table is that index.
	//
	// The FTS rowid IS `message_parts.part_id`, so a part can be re-indexed
	// or removed without a second key column. The triggers in runSchema keep
	// it in sync.
	sqlCreateMessagePartsFTS = `CREATE VIRTUAL TABLE IF NOT EXISTS message_parts_fts USING fts5(
		arguments,
		tokenize="trigram"
	)`
	sqlCheckFTS5Available    = `CREATE VIRTUAL TABLE IF NOT EXISTS _fts5_check USING fts5(content)`
	sqlCheckTrigramAvailable = `CREATE VIRTUAL TABLE IF NOT EXISTS _trigram_check USING fts5(content, tokenize="trigram")`
	sqlDropFTS5Check         = `DROP TABLE IF EXISTS _fts5_check`
	sqlDropTrigramCheck      = `DROP TABLE IF EXISTS _trigram_check`
)

// runSchema creates or upgrades the database schema.
// All schemas are idempotent (safe to run multiple times).
func runSchema(db *sql.DB) error {
	// Check FTS5 support before creating tables
	if err := checkFTS5Support(db); err != nil {
		return fmt.Errorf("FTS5 check: %w", err)
	}

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS conversations (
			conversation_id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key     TEXT NOT NULL UNIQUE,
			created_at      TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
		)`,

		`CREATE TABLE IF NOT EXISTS messages (
			message_id      INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id INTEGER NOT NULL REFERENCES conversations(conversation_id),
			role            TEXT NOT NULL,
			content         TEXT NOT NULL DEFAULT '',
			model_name      TEXT NOT NULL DEFAULT '',
			reasoning_content TEXT NOT NULL DEFAULT '',
			token_count     INTEGER NOT NULL DEFAULT 0,
			created_at      TEXT NOT NULL DEFAULT (datetime('now'))
		)`,

		`CREATE TABLE IF NOT EXISTS message_parts (
			part_id     INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id  INTEGER NOT NULL REFERENCES messages(message_id),
			type        TEXT NOT NULL,
			text        TEXT,
			name        TEXT,
			arguments   TEXT,
			tool_call_id TEXT,
			media_uri   TEXT,
			mime_type   TEXT,
			ordinal     INTEGER NOT NULL DEFAULT 0
		)`,

		`CREATE TABLE IF NOT EXISTS summaries (
			summary_id                TEXT PRIMARY KEY,
			conversation_id           INTEGER NOT NULL REFERENCES conversations(conversation_id),
			kind                      TEXT NOT NULL,
			depth                     INTEGER NOT NULL DEFAULT 0,
			content                   TEXT NOT NULL,
			token_count               INTEGER NOT NULL DEFAULT 0,
			earliest_at               TEXT,
			latest_at                 TEXT,
			descendant_count          INTEGER NOT NULL DEFAULT 0,
			descendant_token_count    INTEGER NOT NULL DEFAULT 0,
			source_message_token_count INTEGER NOT NULL DEFAULT 0,
			model                     TEXT,
			created_at                TEXT NOT NULL DEFAULT (datetime('now'))
		)`,

		`CREATE TABLE IF NOT EXISTS summary_parents (
			summary_id        TEXT NOT NULL,
			parent_summary_id TEXT NOT NULL,
			PRIMARY KEY (summary_id, parent_summary_id)
		)`,

		`CREATE TABLE IF NOT EXISTS summary_messages (
			summary_id TEXT NOT NULL,
			message_id INTEGER NOT NULL,
			ordinal    INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (summary_id, message_id)
		)`,

		`CREATE TABLE IF NOT EXISTS context_items (
			conversation_id INTEGER NOT NULL,
			ordinal         INTEGER NOT NULL,
			item_type       TEXT NOT NULL,
			summary_id      TEXT,
			message_id      INTEGER,
			token_count     INTEGER NOT NULL DEFAULT 0,
			created_at      TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (conversation_id, ordinal)
		)`,

		// FTS5 virtual table with trigram tokenizer for CJK support
		sqlCreateSummariesFTS,

		// FTS5 virtual table for message search with trigram tokenizer
		sqlCreateMessagesFTS,

		// PR1 — FTS5 index over the RAW tool-call arguments of message parts.
		// Rowid == message_parts.part_id.
		sqlCreateMessagePartsFTS,

		// Indexes for common query patterns
		`CREATE INDEX IF NOT EXISTS idx_messages_conversation ON messages(conversation_id)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_created ON messages(conversation_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_summaries_conversation ON summaries(conversation_id)`,
		`CREATE INDEX IF NOT EXISTS idx_summaries_kind_depth ON summaries(conversation_id, kind, depth)`,
		`CREATE INDEX IF NOT EXISTS idx_summary_parents_parent ON summary_parents(parent_summary_id)`,
		`CREATE INDEX IF NOT EXISTS idx_summary_messages_message ON summary_messages(message_id)`,
		`CREATE INDEX IF NOT EXISTS idx_context_items_conv ON context_items(conversation_id, ordinal)`,

		// PR3 — indexes on message_parts (decision Q1, Maple 2026-12-02).
		//
		// Baseline measured on the live DB (plan §R.4):
		//
		//	EXPLAIN QUERY PLAN SELECT part_id FROM message_parts WHERE message_id = 23;
		//	  → SCAN message_parts          ← full scan, no index
		//
		// and a correlated NOT EXISTS over a 2 000-row sample took 9.63 s.
		//
		// `message_parts` had NO index on `message_id`, so loadMessageParts
		// (one query per message, called for the whole history by GetMessages)
		// was an N+1 over a full scan. That index is not an optimization —
		// it is the difference between O(messages × parts) and an index
		// lookup.
		//
		// Both are CREATE INDEX IF NOT EXISTS, so they are idempotent and
		// need no data backfill: "no data migration", not "no schema change".
		`CREATE INDEX IF NOT EXISTS idx_message_parts_message ON message_parts(message_id, ordinal)`,
		`CREATE INDEX IF NOT EXISTS idx_message_parts_type ON message_parts(type)`,

		// PR3 §R.22.5 (F105) — partial index on the tool_result side of
		// the phase-boundary join.
		//
		// Measured on a writable copy of the live DB (plan §R.22.5), the
		// 498-conversation loop took:
		//
		//	without this index : 27.56 s
		//	with this index    :  5.96 s   (~4.6x)
		//	build time         :  0.055 s
		//
		// Without it SQLite builds a TRANSIENT AUTOMATIC PARTIAL COVERING
		// INDEX for every single query (EXPLAIN QUERY PLAN shows
		// "SEARCH tr USING AUTOMATIC PARTIAL COVERING INDEX"), which is
		// the real cost — not a full table scan.
		//
		// Partial (WHERE type='tool_result') because only the result
		// side is joined by tool_call_id; the tool_use side is matched by
		// message_id, which idx_message_parts_message already covers.
		//
		// CREATE INDEX IF NOT EXISTS ⇒ idempotent, created by runSchema on
		// the first open after deploy, no data backfill (an index does not
		// change a column).
		`CREATE INDEX IF NOT EXISTS idx_mp_tool_call_id_result ON message_parts(tool_call_id) WHERE type = 'tool_result'`,

		// Drop old triggers before creating new ones so existing DBs get updated bodies.
		// (CREATE TRIGGER IF NOT EXISTS does NOT replace an existing trigger body.)
		`DROP TRIGGER IF EXISTS summaries_ai`,
		`DROP TRIGGER IF EXISTS summaries_ad`,
		`DROP TRIGGER IF EXISTS summaries_au`,
		`DROP TRIGGER IF EXISTS messages_ai`,
		`DROP TRIGGER IF EXISTS messages_ad`,
		`DROP TRIGGER IF EXISTS messages_au`,
		`DROP TRIGGER IF EXISTS message_parts_ai`,
		`DROP TRIGGER IF EXISTS message_parts_ad`,
		`DROP TRIGGER IF EXISTS message_parts_au`,

		// FTS5 triggers to keep summaries_fts in sync with summaries table
		`CREATE TRIGGER summaries_ai AFTER INSERT ON summaries BEGIN
			INSERT INTO summaries_fts (summary_id, content) VALUES (new.summary_id, new.content);
		END`,
		`CREATE TRIGGER summaries_ad AFTER DELETE ON summaries BEGIN
			DELETE FROM summaries_fts WHERE summary_id = old.summary_id;
		END`,
		`CREATE TRIGGER summaries_au AFTER UPDATE ON summaries BEGIN
			DELETE FROM summaries_fts WHERE summary_id = old.summary_id;
			INSERT INTO summaries_fts (summary_id, content) VALUES (new.summary_id, new.content);
		END`,

		// FTS5 triggers to keep messages_fts in sync with messages table
		`CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts (message_id, content) VALUES (new.message_id, new.content);
		END`,
		`CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
			DELETE FROM messages_fts WHERE message_id = old.message_id;
		END`,
		`CREATE TRIGGER messages_au AFTER UPDATE ON messages BEGIN
			DELETE FROM messages_fts WHERE message_id = old.message_id;
			INSERT INTO messages_fts (message_id, content) VALUES (new.message_id, new.content);
		END`,

		// PR1 — FTS5 triggers to keep message_parts_fts in sync with message_parts.
		//
		// The FTS rowid IS message_parts.part_id, so the delete side is a
		// rowid delete and the insert side names the rowid explicitly.
		//
		// Rows whose `arguments` is NULL or empty are NOT indexed: an empty
		// FTS document would otherwise occupy a rowid and be matched by
		// `MATCH ''`-style queries.
		//
		// OR IGNORE / OR REPLACE rather than plain INSERT: the same part_id
		// may already be present when a trigger body is re-created on an
		// existing database, and a plain INSERT would fail with a
		// constraint error and abort the surrounding transaction.
		`CREATE TRIGGER message_parts_ai AFTER INSERT ON message_parts BEGIN
			INSERT OR REPLACE INTO message_parts_fts (rowid, arguments)
				SELECT new.part_id, new.arguments
				WHERE new.arguments IS NOT NULL AND new.arguments <> '';
		END`,
		`CREATE TRIGGER message_parts_ad AFTER DELETE ON message_parts BEGIN
			DELETE FROM message_parts_fts WHERE rowid = old.part_id;
		END`,
		`CREATE TRIGGER message_parts_au AFTER UPDATE ON message_parts BEGIN
			DELETE FROM message_parts_fts WHERE rowid = old.part_id;
			INSERT OR REPLACE INTO message_parts_fts (rowid, arguments)
				SELECT new.part_id, new.arguments
				WHERE new.arguments IS NOT NULL AND new.arguments <> '';
		END`,
	}

	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}

	if err := ensureMessagesReasoningContentColumn(db); err != nil {
		return err
	}
	if err := ensureMessagesModelNameColumn(db); err != nil {
		return err
	}
	if err := populateMessagePartsFTS(db); err != nil {
		return err
	}
	return nil
}

// populateMessagePartsFTS indexes the tool arguments of parts that were
// written BEFORE the message_parts_fts table existed.
//
// This is an INDEX BUILD, not a data backfill: `messages` and `message_parts`
// are never written to. The rows that predate PR1 still carry their raw tool
// arguments in `message_parts.arguments`, and that is the only place a
// full-text search can find them once the arguments are removed from
// `messages.content` (decision (iii)).
//
// The statement is idempotent and incremental: a part whose rowid is already
// present in the FTS table is skipped, so a normal startup does no work once
// the index is populated.
func populateMessagePartsFTS(db *sql.DB) error {
	res, err := db.Exec(`INSERT OR REPLACE INTO message_parts_fts (rowid, arguments)
		SELECT p.part_id, p.arguments
		FROM message_parts p
		WHERE p.arguments IS NOT NULL
		  AND p.arguments <> ''
		  AND p.part_id NOT IN (SELECT rowid FROM message_parts_fts)`)
	if err != nil {
		return fmt.Errorf("populate message_parts_fts: %w", err)
	}
	if affected, aErr := res.RowsAffected(); aErr == nil && affected > 0 {
		logger.InfoCF("seahorse", "indexed message part arguments", map[string]any{
			"rows": affected,
		})
	}
	return nil
}

func ensureMessagesReasoningContentColumn(db *sql.DB) error {
	hasColumn, err := tableHasColumn(db, "messages", "reasoning_content")
	if err != nil {
		return fmt.Errorf("check messages.reasoning_content: %w", err)
	}
	if hasColumn {
		return nil
	}

	if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN reasoning_content TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add messages.reasoning_content: %w", err)
	}
	return nil
}

func ensureMessagesModelNameColumn(db *sql.DB) error {
	hasColumn, err := tableHasColumn(db, "messages", "model_name")
	if err != nil {
		return fmt.Errorf("check messages.model_name: %w", err)
	}
	if hasColumn {
		return nil
	}

	if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN model_name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add messages.model_name: %w", err)
	}
	return nil
}

func tableHasColumn(db *sql.DB, tableName, columnName string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, tableName))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name       string
			columnType string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultVal, &pk); err != nil {
			return false, err
		}
		if name == columnName {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// checkFTS5Support verifies that SQLite has FTS5 with trigram tokenizer enabled.
// This is required for full-text search with CJK (Chinese, Japanese, Korean) support.
func checkFTS5Support(db *sql.DB) error {
	// Check if FTS5 is compiled in
	var fts5Enabled int
	err := db.QueryRow(`SELECT sqlite_compileoption_used('ENABLE_FTS5')`).Scan(&fts5Enabled)
	if err != nil {
		// sqlite_compileoption_used might not exist in older SQLite
		// Try a different approach: create a test FTS5 table
		_, testErr := db.Exec(sqlCheckFTS5Available)
		if testErr != nil {
			return fmt.Errorf("SQLite FTS5 not available: %w (required for full-text search)", testErr)
		}
		db.Exec(sqlDropFTS5Check)
	} else if fts5Enabled == 0 {
		return fmt.Errorf("SQLite was compiled without FTS5 support (required for full-text search)")
	}

	// Check if trigram tokenizer is available by trying to create a test table
	// Not all SQLite builds include the trigram tokenizer
	_, err = db.Exec(sqlCheckTrigramAvailable)
	if err != nil {
		logger.WarnCF("seahorse", "SQLite trigram tokenizer not available, CJK search may be limited",
			map[string]any{"error": err.Error()})
		// Trigram is not strictly required, just better for CJK
		// Don't return error, just log warning
	} else {
		db.Exec(sqlDropTrigramCheck)
	}

	return nil
}

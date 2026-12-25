CREATE TABLE file_ids (id INTEGER PRIMARY KEY AUTOINCREMENT);
INSERT INTO file_ids(id) SELECT m FROM (SELECT max(COALESCE((SELECT max(id) FROM files),0),COALESCE((SELECT max(file_id) FROM schedules),0)) AS m) WHERE m>0;
ALTER TABLE reminders ADD COLUMN occurrence_at TEXT;
ALTER TABLE reminders ADD COLUMN next_due_at TEXT;
ALTER TABLE reminders ADD COLUMN anchor_day INTEGER;
ALTER TABLE reminders ADD COLUMN file_id INTEGER;
ALTER TABLE schedules ADD COLUMN occurrence_at TEXT;
ALTER TABLE schedules ADD COLUMN anchor_day INTEGER;
ALTER TABLE schedules ADD COLUMN origin_inbox_id INTEGER;
ALTER TABLE jobs ADD COLUMN next_attempt_at TEXT;
ALTER TABLE inbox ADD COLUMN update_id INTEGER;
ALTER TABLE inbox ADD COLUMN started_at TEXT;
CREATE UNIQUE INDEX inbox_update_idx ON inbox(update_id) WHERE update_id IS NOT NULL;
ALTER TABLE chat_history ADD COLUMN web INTEGER NOT NULL DEFAULT 0;
ALTER TABLE files ADD COLUMN expires_at TEXT;
CREATE TABLE expenses (
  id INTEGER PRIMARY KEY AUTOINCREMENT, created_at TEXT NOT NULL, spent_on TEXT NOT NULL,
  amount_paise INTEGER NOT NULL, category TEXT NOT NULL DEFAULT 'other', note TEXT NOT NULL DEFAULT '', origin_inbox_id INTEGER
);
CREATE INDEX expenses_day_idx ON expenses(spent_on);
CREATE TABLE list_items (
  id INTEGER PRIMARY KEY AUTOINCREMENT, list TEXT NOT NULL, body TEXT NOT NULL,
  done INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, origin_inbox_id INTEGER
);
CREATE INDEX list_items_list_idx ON list_items(list,done);
CREATE TABLE habits (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, remind_at TEXT NOT NULL DEFAULT '',
  next_at TEXT, active INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL, origin_inbox_id INTEGER
);
CREATE TABLE habit_log (
  habit_id INTEGER NOT NULL REFERENCES habits(id) ON DELETE CASCADE, day TEXT NOT NULL,
  status TEXT NOT NULL, PRIMARY KEY(habit_id,day)
);

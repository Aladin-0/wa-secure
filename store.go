package main

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// msgStore keeps chats and messages so they can be searched without asking
// WhatsApp again. File mode 0600, folder 0700 (see main.go).
type msgStore struct {
	db *sql.DB
}

type chatRow struct {
	JID         string    `json:"jid"`
	Name        string    `json:"name"`
	IsGroup     bool      `json:"is_group"`
	LastMessage time.Time `json:"last_message_time"`
	LastText    string    `json:"last_message,omitempty"`
}

type msgRow struct {
	ID        string    `json:"id"`
	ChatJID   string    `json:"chat_jid"`
	ChatName  string    `json:"chat_name,omitempty"`
	Sender    string    `json:"sender"`
	FromMe    bool      `json:"from_me"`
	Time      time.Time `json:"time"`
	Text      string    `json:"text,omitempty"`
	MediaType string    `json:"media_type,omitempty"`
	FileName  string    `json:"file_name,omitempty"`
}

func openStore(path string, readOnly bool) (*msgStore, error) {
	mode := "rwc"
	if readOnly {
		mode = "ro"
	}
	db, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?mode=%s&_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on", path, mode))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &msgStore{db: db}
	if !readOnly {
		if err := s.migrate(); err != nil {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *msgStore) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS chats (
  jid TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  is_group INTEGER NOT NULL DEFAULT 0,
  last_ts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages (
  id TEXT NOT NULL,
  chat_jid TEXT NOT NULL,
  sender TEXT NOT NULL DEFAULT '',
  sender_name TEXT NOT NULL DEFAULT '',
  from_me INTEGER NOT NULL DEFAULT 0,
  ts INTEGER NOT NULL,
  text TEXT NOT NULL DEFAULT '',
  media_type TEXT NOT NULL DEFAULT '',
  file_name TEXT NOT NULL DEFAULT '',
  media_proto BLOB,
  PRIMARY KEY (chat_jid, id)
);
CREATE INDEX IF NOT EXISTS messages_ts ON messages(chat_jid, ts);
CREATE INDEX IF NOT EXISTS messages_time ON messages(ts);
`)
	return err
}

func (s *msgStore) close() { s.db.Close() }

// upsertChat records a chat; a non-empty name replaces an empty one, and the
// newest timestamp wins.
func (s *msgStore) upsertChat(jid, name string, isGroup bool, ts time.Time) error {
	_, err := s.db.Exec(`
INSERT INTO chats(jid, name, is_group, last_ts) VALUES(?,?,?,?)
ON CONFLICT(jid) DO UPDATE SET
  name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE chats.name END,
  is_group = excluded.is_group,
  last_ts = MAX(chats.last_ts, excluded.last_ts)`,
		jid, name, boolInt(isGroup), ts.Unix())
	return err
}

func (s *msgStore) chatName(jid string) string {
	var n string
	s.db.QueryRow(`SELECT name FROM chats WHERE jid=?`, jid).Scan(&n)
	return n
}

func (s *msgStore) addMessage(m msgRow, senderName string, mediaProto []byte) error {
	_, err := s.db.Exec(`
INSERT INTO messages(id, chat_jid, sender, sender_name, from_me, ts, text, media_type, file_name, media_proto)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(chat_jid, id) DO UPDATE SET
  text = CASE WHEN excluded.text <> '' THEN excluded.text ELSE messages.text END,
  sender_name = CASE WHEN excluded.sender_name <> '' THEN excluded.sender_name ELSE messages.sender_name END`,
		m.ID, m.ChatJID, m.Sender, senderName, boolInt(m.FromMe), m.Time.Unix(), m.Text, m.MediaType, m.FileName, mediaProto)
	return err
}

func (s *msgStore) listChats(query string, limit int) ([]chatRow, error) {
	q := `SELECT c.jid, c.name, c.is_group, c.last_ts,
  COALESCE((SELECT CASE WHEN m.text <> '' THEN m.text ELSE '['||m.media_type||']' END
            FROM messages m WHERE m.chat_jid=c.jid ORDER BY m.ts DESC LIMIT 1), '')
FROM chats c`
	args := []any{}
	if query != "" {
		q += ` WHERE LOWER(c.name) LIKE ? OR c.jid LIKE ?`
		like := "%" + strings.ToLower(query) + "%"
		args = append(args, like, like)
	}
	q += ` ORDER BY c.last_ts DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chatRow
	for rows.Next() {
		var c chatRow
		var ts int64
		var g int
		if err := rows.Scan(&c.JID, &c.Name, &g, &ts, &c.LastText); err != nil {
			return nil, err
		}
		c.IsGroup, c.LastMessage = g == 1, time.Unix(ts, 0)
		if c.Name == "" && strings.HasSuffix(c.JID, "@s.whatsapp.net") {
			c.Name = "+" + strings.TrimSuffix(c.JID, "@s.whatsapp.net") // unsaved number
		}
		c.LastText = clip(c.LastText, 120)
		out = append(out, c)
	}
	return out, rows.Err()
}

// listMessages returns messages, newest first. chat and query are optional.
func (s *msgStore) listMessages(chat, query string, before time.Time, limit int) ([]msgRow, error) {
	q := `SELECT m.id, m.chat_jid, COALESCE(c.name,''), CASE WHEN m.sender_name <> '' THEN m.sender_name ELSE m.sender END,
  m.from_me, m.ts, m.text, m.media_type, m.file_name
FROM messages m LEFT JOIN chats c ON c.jid = m.chat_jid WHERE 1=1`
	args := []any{}
	if chat != "" {
		q += ` AND m.chat_jid = ?`
		args = append(args, chat)
	}
	if query != "" {
		q += ` AND LOWER(m.text) LIKE ?`
		args = append(args, "%"+strings.ToLower(query)+"%")
	}
	if !before.IsZero() {
		q += ` AND m.ts < ?`
		args = append(args, before.Unix())
	}
	q += ` ORDER BY m.ts DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []msgRow
	for rows.Next() {
		var m msgRow
		var ts int64
		var me int
		if err := rows.Scan(&m.ID, &m.ChatJID, &m.ChatName, &m.Sender, &me, &ts, &m.Text, &m.MediaType, &m.FileName); err != nil {
			return nil, err
		}
		m.FromMe, m.Time = me == 1, time.Unix(ts, 0)
		if m.FromMe {
			m.Sender = "me"
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *msgStore) mediaProto(chat, id string) ([]byte, string, string, error) {
	var b []byte
	var mt, fn string
	err := s.db.QueryRow(`SELECT media_proto, media_type, file_name FROM messages WHERE chat_jid=? AND id=?`, chat, id).Scan(&b, &mt, &fn)
	if err == sql.ErrNoRows {
		return nil, "", "", fmt.Errorf("message not found")
	}
	if err == nil && len(b) == 0 {
		err = fmt.Errorf("this message has no photo, video, audio or document")
	}
	return b, mt, fn, err
}

// unnamed returns person chats (not groups) that have no name yet, and the
// senders of messages that have no sender name yet.
func (s *msgStore) unnamed() (chats []string, senders []string) {
	rows, err := s.db.Query(`SELECT jid FROM chats WHERE name='' AND jid NOT LIKE '%@g.us'`)
	if err == nil {
		for rows.Next() {
			var j string
			rows.Scan(&j)
			chats = append(chats, j)
		}
		rows.Close()
	}
	rows, err = s.db.Query(`SELECT DISTINCT sender FROM messages WHERE sender_name='' AND from_me=0 AND sender<>''`)
	if err == nil {
		for rows.Next() {
			var u string
			rows.Scan(&u)
			senders = append(senders, u)
		}
		rows.Close()
	}
	return
}

func (s *msgStore) setChatName(jid, name string) {
	s.db.Exec(`UPDATE chats SET name=? WHERE jid=? AND name=''`, name, jid)
}

func (s *msgStore) setSenderName(user, name string) {
	s.db.Exec(`UPDATE messages SET sender_name=? WHERE sender=? AND sender_name='' AND from_me=0`, name, user)
}

func (s *msgStore) counts() (chats, msgs int) {
	s.db.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&chats)
	s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgs)
	return
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

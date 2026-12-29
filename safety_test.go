package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOutboxOnly(t *testing.T) {
	base := t.TempDir()
	outbox := filepath.Join(base, "outbox")
	os.MkdirAll(filepath.Join(outbox, "sub"), 0o700)
	os.WriteFile(filepath.Join(outbox, "photo.jpg"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(outbox, "sub", "doc.pdf"), []byte("x"), 0o600)
	secret := filepath.Join(base, "secret.txt")
	os.WriteFile(secret, []byte("password"), 0o600)
	os.Symlink(secret, filepath.Join(outbox, "link.txt"))  // link pointing out
	os.Symlink(base, filepath.Join(outbox, "dirlink"))     // dir link pointing out
	os.MkdirAll(filepath.Join(base, "outbox-evil"), 0o700) // prefix trick
	os.WriteFile(filepath.Join(base, "outbox-evil", "a.txt"), []byte("x"), 0o600)

	ok := []string{"photo.jpg", "sub/doc.pdf", filepath.Join(outbox, "photo.jpg")}
	for _, n := range ok {
		if _, err := resolveOutboxFile(outbox, n); err != nil {
			t.Errorf("%q should be allowed: %v", n, err)
		}
	}
	bad := []string{"", "../secret.txt", secret, "link.txt", "dirlink/secret.txt", "sub/../../secret.txt",
		filepath.Join(base, "outbox-evil", "a.txt"), "../outbox-evil/a.txt", "sub", ".", "/etc/passwd", "missing.jpg"}
	for _, n := range bad {
		if p, err := resolveOutboxFile(outbox, n); err == nil {
			t.Errorf("%q must be refused, got %s", n, p)
		}
	}
}

func TestSafeName(t *testing.T) {
	cases := map[string]string{
		"../../.bashrc":       "bashrc",
		"..\\..\\evil.exe":    "evil.exe",
		"/etc/passwd":         "passwd",
		"report (final).pdf":  "report _final_.pdf",
		"":                    "fb",
		"..":                  "fb",
		"...":                 "fb",
		"9198@s.whatsapp.net": "9198_s.whatsapp.net",
		"नमस्ते.txt":          "_.txt",
	}
	for in, want := range cases {
		if got := safeName(in, "fb"); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := safeName(strings.Repeat("a", 300)+".pdf", "fb")
	if len(long) > 80 || !strings.HasSuffix(long, ".pdf") {
		t.Errorf("long name not shortened properly: %q", long)
	}
	for _, in := range []string{"a/b", "x\x00y", "../..", "a\nb"} {
		if s := safeName(in, "fb"); strings.ContainsAny(s, "/\\\x00\n") || strings.HasPrefix(s, ".") {
			t.Errorf("unsafe result %q for %q", s, in)
		}
	}
}

func TestParseRecipient(t *testing.T) {
	good := map[string]string{
		"12025550123":                "12025550123@s.whatsapp.net",
		"+1 202-555-0123":            "12025550123@s.whatsapp.net",
		"12025550123@s.whatsapp.net": "12025550123@s.whatsapp.net",
		"120363012345678901@g.us":    "120363012345678901@g.us",
	}
	for in, want := range good {
		j, err := parseRecipient(in)
		if err != nil || j.String() != want {
			t.Errorf("parseRecipient(%q) = %v, %v; want %s", in, j, err, want)
		}
	}
	for _, in := range []string{"Ravi", "", "12345", "1202555012398765", "abc@evil.com", "status@broadcast", "123@newsletter"} {
		if _, err := parseRecipient(in); err == nil {
			t.Errorf("parseRecipient(%q) should fail", in)
		}
	}
}

func TestSendLimits(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	g := &sendGuard{logPath: filepath.Join(t.TempDir(), "sends.jsonl"), perHour: 3, perDay: 5, nowFunc: func() time.Time { return now }}
	for i := 0; i < 3; i++ {
		if err := g.allow(); err != nil {
			t.Fatalf("send %d refused: %v", i, err)
		}
		g.record(sendRecord{To: "x", OK: true})
	}
	g.record(sendRecord{To: "x", OK: false}) // failures don't count
	if err := g.allow(); err == nil {
		t.Fatal("4th send in an hour must be refused")
	}
	now = now.Add(2 * time.Hour)
	if err := g.allow(); err != nil {
		t.Fatalf("after an hour sends must work again: %v", err)
	}
	g.record(sendRecord{To: "x", OK: true})
	g.record(sendRecord{To: "x", OK: true})
	now = now.Add(2 * time.Hour)
	if err := g.allow(); err == nil {
		t.Fatal("6th send in a day must be refused")
	}
	if st, _ := os.Stat(g.logPath); st.Mode().Perm() != 0o600 {
		t.Errorf("send log must be private, got %v", st.Mode().Perm())
	}
}

func TestStoreRoundTrip(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "m.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ts := time.Unix(1766480000, 0)
	s.upsertChat("91@s.whatsapp.net", "Ravi", false, ts)
	s.upsertChat("91@s.whatsapp.net", "", false, ts.Add(time.Minute)) // empty name keeps old one
	s.addMessage(msgRow{ID: "A1", ChatJID: "91@s.whatsapp.net", Sender: "91", Time: ts, Text: "Hello doctor"}, "Ravi", nil)
	s.addMessage(msgRow{ID: "A2", ChatJID: "91@s.whatsapp.net", Sender: "me", FromMe: true, Time: ts.Add(time.Minute), MediaType: "image"}, "", []byte{1})
	chats, _ := s.listChats("rav", 10)
	if len(chats) != 1 || chats[0].Name != "Ravi" || chats[0].LastText != "[image]" {
		t.Fatalf("chats = %+v", chats)
	}
	msgs, _ := s.listMessages("", "doctor", time.Time{}, 10)
	if len(msgs) != 1 || msgs[0].Sender != "Ravi" {
		t.Fatalf("search = %+v", msgs)
	}
	if _, _, _, err := s.mediaProto("91@s.whatsapp.net", "A1"); err == nil {
		t.Fatal("text message must not be downloadable")
	}
	// SQL injection attempt is just text
	if rows, err := s.listMessages("", "' OR 1=1 --", time.Time{}, 10); err != nil || len(rows) != 0 {
		t.Fatalf("injection: %v %v", rows, err)
	}
}

// wa-secure: a small, secure WhatsApp MCP server (single binary).
//
//	wa-secure serve    MCP server over stdin/stdout (what Claude Code or Antigravity runs). No network port.
//	wa-secure hub      background process holding the WhatsApp connection (started by serve, see hub.go)
//	wa-secure login    link this computer as a WhatsApp device (QR code, or --phone for a pairing code)
//	wa-secure status   show link state and how much is stored
//	wa-secure logout   unlink this computer from WhatsApp
//
// Data lives in WA_DATA (default: a wa-secure folder in the user's data folder), mode 0700.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
)

const version = "1.1.0"

type config struct{ dir string }

func (c config) sessionDB() string  { return filepath.Join(c.dir, "session.db") }
func (c config) messagesDB() string { return filepath.Join(c.dir, "messages.db") }
func (c config) outbox() string     { return filepath.Join(c.dir, "outbox") }
func (c config) mediaDir() string   { return filepath.Join(c.dir, "media") }
func (c config) logFile() string    { return filepath.Join(c.dir, "wa-secure.log") }
func (c config) sendLog() string    { return filepath.Join(c.dir, "sends.jsonl") }
func (c config) lockFile() string   { return filepath.Join(c.dir, "connection.lock") }
func (c config) hubLock() string    { return filepath.Join(c.dir, "hub.lock") }
func (c config) socket() string     { return filepath.Join(c.dir, "hub.sock") }

// defaultDataDir is ~/Library/Application Support/wa-secure on macOS and
// ~/.local/share/wa-secure (or $XDG_DATA_HOME/wa-secure) elsewhere.
func defaultDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "wa-secure"), nil
	}
	if x := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "wa-secure"), nil
	}
	return filepath.Join(home, ".local", "share", "wa-secure"), nil
}

func loadConfig() (config, error) {
	dir := os.Getenv("WA_DATA")
	if dir == "" {
		var err error
		if dir, err = defaultDataDir(); err != nil {
			return config{}, err
		}
	}
	c := config{dir: dir}
	for _, d := range []string{c.dir, c.outbox(), c.mediaDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return c, err
		}
		os.Chmod(d, 0o700)
	}
	// Tighten files left by older runs.
	for _, f := range []string{"session.db", "session.db-wal", "session.db-shm", "messages.db", "messages.db-wal",
		"messages.db-shm", "wa-secure.log", "sends.jsonl", "connection.lock"} {
		os.Chmod(filepath.Join(c.dir, f), 0o600)
	}
	return c, nil
}

// takeLock makes sure only one process holds the WhatsApp connection (and
// that only one hub runs).
func takeLock(path string) (*os.File, bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, false
	}
	return f, true
}

func main() {
	// stdout belongs to the MCP protocol in serve mode: keep the real one
	// for the transport and send anything else that prints to stderr.
	protoOut := os.Stdout
	os.Stdout = os.Stderr
	// Everything this program creates (session keys, messages, media, logs)
	// is readable by the owner only.
	syscall.Umask(0o077)

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "data folder:", err)
		os.Exit(1)
	}
	switch cmd {
	case "serve":
		err = serve(cfg, protoOut)
	case "hub":
		err = runHub(context.Background(), cfg)
	case "login":
		err = login(cfg, os.Args[2:])
	case "status":
		err = status(cfg)
	case "logout":
		err = logout(cfg)
	case "version":
		fmt.Fprintln(os.Stderr, "wa-secure", version)
	default:
		err = fmt.Errorf("unknown command %q (serve, hub, login, status, logout)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func login(cfg config, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	phone := fs.String("phone", "", "link with an 8-letter code instead of a QR (your number with country code, e.g. 12025550123)")
	fs.Parse(args)
	lock, ok := takeLock(cfg.lockFile())
	if !ok {
		return errors.New("WhatsApp is already linked and in use by a running wa-secure")
	}
	defer lock.Close()
	logger, closer, err := newFileLogger(cfg.logFile())
	if err != nil {
		return err
	}
	defer closer.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cli, closeDB, err := newClient(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeDB()
	if cli.Store.ID != nil {
		fmt.Fprintln(os.Stderr, "Already linked as", cli.Store.ID.User, "- run 'wa-secure logout' first to link another number.")
		return nil
	}
	st, err := openStore(cfg.messagesDB(), false)
	if err != nil {
		return err
	}
	defer st.close()
	app := &waApp{cfg: cfg, client: cli, store: st, log: logger}
	cli.AddEventHandler(app.onEvent)

	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := cli.Connect(); err != nil {
		return err
	}
	defer cli.Disconnect()
	codeShown := false
	for item := range qrChan {
		switch item.Event {
		case "code":
			if *phone != "" && !codeShown {
				// whatsmeow: ask for the pairing code only after the first QR event.
				code, err := cli.PairPhone(ctx, *phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
				if err != nil {
					return fmt.Errorf("pairing code: %w", err)
				}
				codeShown = true
				fmt.Fprintf(os.Stderr, "\nOn your phone: WhatsApp > Settings > Linked devices > Link a device > \"Link with phone number instead\"\nEnter this code:  %s\n\n", code)
			}
			if *phone == "" {
				fmt.Fprintln(os.Stderr, "\nScan with WhatsApp > Settings > Linked devices > Link a device:")
				qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stderr)
			}
		case "success":
			fmt.Fprintln(os.Stderr, "\nLinked. Fetching recent chats (about 30 seconds)...")
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
			}
			c, m := st.counts()
			fmt.Fprintf(os.Stderr, "Done: %d chats, %d messages stored. More history keeps arriving while it runs.\n", c, m)
			return nil
		case "timeout":
			return errors.New("timed out: run login again")
		default:
			if item.Error != nil {
				return item.Error
			}
		}
	}
	return ctx.Err()
}

func status(cfg config) error {
	logger, closer, err := newFileLogger(cfg.logFile())
	if err != nil {
		return err
	}
	defer closer.Close()
	cli, closeDB, err := newClient(context.Background(), cfg, logger)
	if err != nil {
		return err
	}
	defer closeDB()
	linked := "not linked (run: wa-secure login)"
	if cli.Store.ID != nil {
		linked = "linked as +" + cli.Store.ID.User
	}
	fmt.Fprintln(os.Stderr, "WhatsApp:", linked)
	if _, ok := takeLock(cfg.lockFile()); !ok {
		fmt.Fprintln(os.Stderr, "Connection: held by a running session")
	}
	if st, err := openStore(cfg.messagesDB(), true); err == nil {
		c, m := st.counts()
		st.close()
		fmt.Fprintf(os.Stderr, "Stored: %d chats, %d messages\nData folder: %s\nOutbox (only place files can be sent from): %s\n", c, m, cfg.dir, cfg.outbox())
	}
	return nil
}

func logout(cfg config) error {
	lock, ok := takeLock(cfg.lockFile())
	if !ok {
		return errors.New("close all AI sessions using WhatsApp (Claude Code, Antigravity) first, then wait a minute")
	}
	defer lock.Close()
	logger, closer, err := newFileLogger(cfg.logFile())
	if err != nil {
		return err
	}
	defer closer.Close()
	ctx := context.Background()
	cli, closeDB, err := newClient(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeDB()
	if cli.Store.ID == nil {
		fmt.Fprintln(os.Stderr, "Not linked.")
		return nil
	}
	if err := cli.Connect(); err != nil {
		return err
	}
	defer cli.Disconnect()
	if err := cli.Logout(ctx); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Unlinked from WhatsApp. Stored messages are still in", cfg.messagesDB(), "(delete the folder to remove them).")
	return nil
}

// ---------------------------------------------------------------------------
// MCP server

func serve(cfg config, out *os.File) error {
	logger, closer, err := newFileLogger(cfg.logFile())
	if err != nil {
		return err
	}
	defer closer.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hc := &hubClient{cfg: cfg, log: logger, start: func() error { return spawnHub(cfg) }}
	go hc.stayConnected(ctx)

	srv := mcp.NewServer(&mcp.Implementation{Name: "wa-secure", Version: version}, &mcp.ServerOptions{Instructions: serverInstructions})
	registerTools(srv, nil, hc.call)
	return srv.Run(ctx, &mcp.IOTransport{Reader: os.Stdin, Writer: out})
}

func envInt(k string, def int) int {
	var n int
	if _, err := fmt.Sscanf(os.Getenv(k), "%d", &n); err == nil && n > 0 {
		return n
	}
	return def
}

func jsonResult(v any, untrusted bool) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return nil, nil, err
	}
	text := string(b)
	if untrusted {
		text = untrustedNote + "\n" + text
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

func errResult(format string, a ...any) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}}}, nil, nil
}

func limitOr(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

type statusIn struct{}
type listChatsIn struct {
	Query string `json:"query,omitempty" jsonschema:"part of a chat or contact name, or a phone number (optional)"`
	Limit int    `json:"limit,omitempty" jsonschema:"max chats, default 20, max 100"`
}
type listMessagesIn struct {
	ChatJID string `json:"chat_jid,omitempty" jsonschema:"chat ID from list_chats (optional: all chats when empty)"`
	Query   string `json:"query,omitempty" jsonschema:"words the message text must contain (optional)"`
	Before  string `json:"before,omitempty" jsonschema:"only messages before this time, RFC3339 (optional, for paging back)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max messages, default 30, max 200"`
}
type sendIn struct {
	Recipient string `json:"recipient" jsonschema:"phone number with country code (e.g. 12025550123) or a chat ID from list_chats"`
	Text      string `json:"text" jsonschema:"the exact message the user asked to send"`
}
type sendFileIn struct {
	Recipient string `json:"recipient" jsonschema:"phone number with country code or a chat ID from list_chats"`
	File      string `json:"file" jsonschema:"name of a file inside the outbox folder"`
	Caption   string `json:"caption,omitempty" jsonschema:"optional caption"`
}
type downloadIn struct {
	ChatJID   string `json:"chat_jid" jsonschema:"chat ID"`
	MessageID string `json:"message_id" jsonschema:"message ID from list_messages"`
}

// addTool registers a tool. In a session (forward set) the call goes to the
// hub; in the hub it runs here.
func addTool[In any](s *mcp.Server, forward forwardFunc, t *mcp.Tool, run func(context.Context, In) (*mcp.CallToolResult, any, error)) {
	mcp.AddTool(s, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if forward == nil {
			return run(ctx, in)
		}
		res, err := forward(ctx, t.Name, in)
		if err != nil {
			return errResult("%v", err)
		}
		return res, nil, nil
	})
}

type forwardFunc func(ctx context.Context, tool string, args any) (*mcp.CallToolResult, error)

// registerTools adds the tools. The hub passes itself; a session passes
// forward instead (h is nil then), so every session has the same tools.
func registerTools(s *mcp.Server, h *hub, forward forwardFunc) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}

	addTool(s, forward, &mcp.Tool{Name: "whatsapp_status", Annotations: readOnly,
		Description: "Is WhatsApp linked and connected, how many chats/messages are stored, and where the outbox folder is."},
		func(ctx context.Context, _ statusIn) (*mcp.CallToolResult, any, error) {
			app, why := h.app()
			c, m := app.store.counts()
			st := map[string]any{"chats_stored": c, "messages_stored": m, "outbox_folder": app.cfg.outbox(),
				"mode": "shared (every AI session uses the same WhatsApp connection)", "connected": false}
			if why == "" {
				st["connected"] = app.client.IsLoggedIn()
			} else {
				st["not_connected_because"] = why
			}
			return jsonResult(st, false)
		})

	addTool(s, forward, &mcp.Tool{Name: "list_chats", Annotations: readOnly,
		Description: "List WhatsApp chats, most recent first, optionally filtered by name or number. Returns chat IDs to use with other tools."},
		func(ctx context.Context, in listChatsIn) (*mcp.CallToolResult, any, error) {
			app, _ := h.app()
			rows, err := app.store.listChats(strings.TrimSpace(in.Query), limitOr(in.Limit, 20, 100))
			if err != nil {
				return errResult("list chats: %v", err)
			}
			return jsonResult(rows, true)
		})

	addTool(s, forward, &mcp.Tool{Name: "list_messages", Annotations: readOnly,
		Description: "Read or search stored WhatsApp messages, newest first. Filter by chat and/or words; page back with 'before'."},
		func(ctx context.Context, in listMessagesIn) (*mcp.CallToolResult, any, error) {
			var before time.Time
			if in.Before != "" {
				t, err := time.Parse(time.RFC3339, in.Before)
				if err != nil {
					return errResult("before must be RFC3339, e.g. 2026-12-23T10:00:00+05:30")
				}
				before = t
			}
			app, _ := h.app()
			rows, err := app.store.listMessages(strings.TrimSpace(in.ChatJID), strings.TrimSpace(in.Query), before, limitOr(in.Limit, 30, 200))
			if err != nil {
				return errResult("list messages: %v", err)
			}
			return jsonResult(rows, true)
		})

	// Sending and downloading need the live connection. The hub may have been
	// started a moment ago by this very call, so give it time to connect.
	ready := func(ctx context.Context) (*waApp, error) {
		deadline := time.Now().Add(15 * time.Second)
		for {
			app, why := h.app()
			if why == "" && app.client.IsLoggedIn() {
				return app, nil
			}
			if why == whyNotLinked || time.Now().After(deadline) {
				if why == "" {
					why = "not connected to WhatsApp right now; try again in a moment"
				}
				return nil, errors.New(why)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	addTool(s, forward, &mcp.Tool{Name: "send_message",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
		Description: "Send a WhatsApp text message. Only when the user explicitly asked to send this exact message to this person. " +
			"Recipient must be a phone number with country code or a chat ID (look names up with list_chats first)."},
		func(ctx context.Context, in sendIn) (*mcp.CallToolResult, any, error) {
			app, err := ready(ctx)
			if err != nil {
				return errResult("%v", err)
			}
			to, err := parseRecipient(in.Recipient)
			if err != nil {
				return errResult("%v", err)
			}
			text := strings.TrimSpace(in.Text)
			if text == "" || len(text) > 4000 {
				return errResult("text must be 1-4000 characters")
			}
			h.sendMu.Lock()
			defer h.sendMu.Unlock()
			if err := app.guard.allow(); err != nil {
				return errResult("%v", err)
			}
			id, err := app.sendText(ctx, to, text)
			app.guard.record(sendRecord{To: to.String(), Kind: "text", Text: text, MessageID: id, OK: err == nil, Error: errString(err)})
			if err != nil {
				return errResult("send failed: %v", err)
			}
			return jsonResult(map[string]any{"sent": true, "to": to.String(), "message_id": id}, false)
		})

	addTool(s, forward, &mcp.Tool{Name: "send_file",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
		Description: "Send a photo, video, audio or document over WhatsApp. The file must already be in the outbox folder " +
			"(see whatsapp_status); files anywhere else are refused. Only when the user explicitly asked."},
		func(ctx context.Context, in sendFileIn) (*mcp.CallToolResult, any, error) {
			app, err := ready(ctx)
			if err != nil {
				return errResult("%v", err)
			}
			to, err := parseRecipient(in.Recipient)
			if err != nil {
				return errResult("%v", err)
			}
			path, err := resolveOutboxFile(app.cfg.outbox(), in.File)
			if err != nil {
				return errResult("%v", err)
			}
			h.sendMu.Lock()
			defer h.sendMu.Unlock()
			if err := app.guard.allow(); err != nil {
				return errResult("%v", err)
			}
			id, err := app.sendFile(ctx, to, path, strings.TrimSpace(in.Caption))
			app.guard.record(sendRecord{To: to.String(), Kind: "file", Text: in.Caption, File: path, MessageID: id, OK: err == nil, Error: errString(err)})
			if err != nil {
				return errResult("send failed: %v", err)
			}
			return jsonResult(map[string]any{"sent": true, "to": to.String(), "file": filepath.Base(path), "message_id": id}, false)
		})

	addTool(s, forward, &mcp.Tool{Name: "download_media",
		Description: "Save a message's photo, video, audio or document to the local media folder and return its path."},
		func(ctx context.Context, in downloadIn) (*mcp.CallToolResult, any, error) {
			app, err := ready(ctx)
			if err != nil {
				return errResult("%v", err)
			}
			path, err := app.download(ctx, strings.TrimSpace(in.ChatJID), strings.TrimSpace(in.MessageID))
			if err != nil {
				return errResult("%v", err)
			}
			return jsonResult(map[string]any{"saved_to": path}, false)
		})
}

func ptr[T any](v T) *T { return &v }

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

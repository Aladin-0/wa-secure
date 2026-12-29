package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// fileLogger sends whatsmeow's logs to a file. Nothing may go to stdout in
// server mode, because stdout carries the MCP protocol.
type fileLogger struct {
	l      *log.Logger
	module string
	debug  bool
}

func (f *fileLogger) p(level, msg string, args ...any) {
	f.l.Printf("%s [%s] %s", level, f.module, fmt.Sprintf(msg, args...))
}
func (f *fileLogger) Warnf(m string, a ...any)  { f.p("WARN", m, a...) }
func (f *fileLogger) Errorf(m string, a ...any) { f.p("ERROR", m, a...) }
func (f *fileLogger) Infof(m string, a ...any)  { f.p("INFO", m, a...) }
func (f *fileLogger) Debugf(m string, a ...any) {
	if f.debug {
		f.p("DEBUG", m, a...)
	}
}
func (f *fileLogger) Sub(m string) waLog.Logger {
	return &fileLogger{l: f.l, module: f.module + "/" + m, debug: f.debug}
}

func newFileLogger(path string) (*fileLogger, io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	return &fileLogger{l: log.New(f, "", log.LstdFlags), module: "wa", debug: os.Getenv("WA_DEBUG") == "1"}, f, nil
}

// waApp ties the WhatsApp client to the local message store.
type waApp struct {
	cfg       config
	client    *whatsmeow.Client
	store     *msgStore
	log       *fileLogger
	guard     *sendGuard
	groups    sync.Map      // group JID -> name (cache, "" = lookup failed)
	loggedOut chan struct{} // closed if WhatsApp logs us out (nil during login)
	outOnce   sync.Once
}

// newClient opens the WhatsApp session. The returned function closes its database.
func newClient(ctx context.Context, cfg config, logger *fileLogger) (*whatsmeow.Client, func() error, error) {
	container, err := sqlstore.New(ctx, "sqlite3",
		fmt.Sprintf("file:%s?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000", cfg.sessionDB()), logger.Sub("db"))
	if err != nil {
		return nil, nil, err
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, nil, err
	}
	cli := whatsmeow.NewClient(device, logger.Sub("client"))
	cli.EnableAutoReconnect = true
	return cli, container.Close, nil
}

// normalize maps a hidden "@lid" user ID to the phone-number ID when known,
// so one contact never shows up as two chats.
func (a *waApp) normalize(ctx context.Context, j types.JID) types.JID {
	j = j.ToNonAD()
	if j.Server == types.HiddenUserServer && a.client != nil && a.client.Store != nil && a.client.Store.LIDs != nil {
		if pn, err := a.client.Store.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD()
		}
	}
	return j
}

func (a *waApp) contactName(ctx context.Context, j types.JID) string {
	if a.client == nil || a.client.Store == nil || a.client.Store.Contacts == nil {
		return ""
	}
	c, err := a.client.Store.Contacts.GetContact(ctx, j)
	if err != nil || !c.Found {
		return ""
	}
	for _, n := range []string{c.FullName, c.FirstName, c.BusinessName, c.PushName} {
		if strings.TrimSpace(n) != "" {
			return n
		}
	}
	return ""
}

func (a *waApp) groupName(ctx context.Context, j types.JID, live bool) string {
	if v, ok := a.groups.Load(j.String()); ok {
		return v.(string)
	}
	if n := a.store.chatName(j.String()); n != "" {
		a.groups.Store(j.String(), n)
		return n
	}
	// History sync brings names itself; only ask WhatsApp for live messages,
	// and remember failures, so linking never causes a burst of lookups.
	if !live || a.client == nil || !a.client.IsConnected() {
		return ""
	}
	a.groups.Store(j.String(), "")
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := a.client.GetGroupInfo(cctx, j)
	if err != nil || info == nil {
		return ""
	}
	a.groups.Store(j.String(), info.Name)
	return info.Name
}

// content pulls the readable text and any media out of a message.
func content(m *waE2E.Message) (text, mediaType, fileName string, media *waE2E.Message) {
	if m == nil {
		return
	}
	switch {
	case m.GetConversation() != "":
		text = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		text = m.GetExtendedTextMessage().GetText()
	case m.GetImageMessage() != nil:
		text, mediaType = m.GetImageMessage().GetCaption(), "image"
		media = &waE2E.Message{ImageMessage: m.GetImageMessage()}
	case m.GetVideoMessage() != nil:
		text, mediaType = m.GetVideoMessage().GetCaption(), "video"
		media = &waE2E.Message{VideoMessage: m.GetVideoMessage()}
	case m.GetAudioMessage() != nil:
		mediaType = "audio"
		media = &waE2E.Message{AudioMessage: m.GetAudioMessage()}
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		text, mediaType, fileName = d.GetCaption(), "document", d.GetFileName()
		media = &waE2E.Message{DocumentMessage: d}
	case m.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage() != nil:
		d := m.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage()
		text, mediaType, fileName = d.GetCaption(), "document", d.GetFileName()
		media = &waE2E.Message{DocumentMessage: d}
	case m.GetStickerMessage() != nil:
		mediaType = "sticker"
		media = &waE2E.Message{StickerMessage: m.GetStickerMessage()}
	case m.GetContactMessage() != nil:
		text = "[contact] " + m.GetContactMessage().GetDisplayName()
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		text = fmt.Sprintf("[location] %s %.5f,%.5f", l.GetName(), l.GetDegreesLatitude(), l.GetDegreesLongitude())
	}
	return
}

// save stores one received/sent/history message. Reactions, receipts and
// protocol messages (deletes, key changes) are skipped.
func (a *waApp) save(ctx context.Context, evt *events.Message, live bool) {
	text, mt, fn, media := content(evt.Message)
	if text == "" && mt == "" {
		return
	}
	info := evt.Info
	if info.Chat.Server == types.BroadcastServer {
		return // status updates
	}
	chat := a.normalize(ctx, info.Chat)
	sender := a.normalize(ctx, info.Sender)
	senderName := ""
	if !info.IsFromMe {
		if senderName = a.contactName(ctx, sender); senderName == "" {
			senderName = info.PushName
		}
	}
	chatName := ""
	if info.IsGroup {
		chatName = a.groupName(ctx, chat, live)
	} else if !info.IsFromMe {
		chatName = senderName
	} else {
		chatName = a.contactName(ctx, chat)
	}
	a.store.upsertChat(chat.String(), chatName, info.IsGroup, info.Timestamp)
	var blob []byte
	if media != nil {
		blob, _ = proto.Marshal(media)
	}
	err := a.store.addMessage(msgRow{ID: info.ID, ChatJID: chat.String(), Sender: sender.User, FromMe: info.IsFromMe,
		Time: info.Timestamp, Text: text, MediaType: mt, FileName: fn}, senderName, blob)
	if err != nil {
		a.log.Errorf("store message: %v", err)
	}
}

func (a *waApp) onEvent(evt any) {
	ctx := context.Background()
	switch e := evt.(type) {
	case *events.Message:
		a.save(ctx, e, true)
	case *events.HistorySync:
		n := 0
		// Profile names ("~Name") for numbers not in the address book.
		for _, pn := range e.Data.GetPushnames() {
			j, err := types.ParseJID(pn.GetID())
			if err != nil || pn.GetPushname() == "" {
				continue
			}
			j = a.normalize(ctx, j)
			a.store.setChatName(j.String(), "~"+pn.GetPushname())
			a.store.setSenderName(j.User, pn.GetPushname())
		}
		for _, conv := range e.Data.GetConversations() {
			chatJID, err := types.ParseJID(conv.GetID())
			if err != nil {
				continue
			}
			name := conv.GetName()
			if name == "" {
				name = conv.GetDisplayName()
			}
			if name != "" {
				a.store.upsertChat(a.normalize(ctx, chatJID).String(), name, chatJID.Server == types.GroupServer, time.Time{})
			}
			for _, hm := range conv.GetMessages() {
				if parsed, err := a.client.ParseWebMessage(chatJID, hm.GetMessage()); err == nil {
					a.save(ctx, parsed, false)
					n++
				}
			}
		}
		a.log.Infof("history sync: %d messages", n)
	case *events.Connected:
		a.log.Infof("connected")
		go a.fillNames(ctx)
	case *events.LoggedOut:
		a.log.Warnf("logged out by WhatsApp: run 'wa-secure login' again")
		if a.loggedOut != nil { // the hub lets go, so 'wa-secure login' can run
			a.outOnce.Do(func() { close(a.loggedOut) })
		}
	}
}

// fillNames gives names to chats and senders that arrived before the contact
// list did (WhatsApp sends contacts after the history). Local lookups only.
func (a *waApp) fillNames(ctx context.Context) {
	chats, senders := a.store.unnamed()
	named := 0
	for _, c := range chats {
		j, err := types.ParseJID(c)
		if err != nil {
			continue
		}
		if n := a.contactName(ctx, j); n != "" {
			a.store.setChatName(c, n)
			named++
		}
	}
	for _, u := range senders {
		for _, server := range []string{types.DefaultUserServer, types.HiddenUserServer} {
			if n := a.contactName(ctx, types.NewJID(u, server)); n != "" {
				a.store.setSenderName(u, n)
				break
			}
		}
	}
	a.log.Infof("names filled for %d of %d unnamed chats", named, len(chats))
}

// parseRecipient accepts a phone number with country code (digits, +, spaces
// or dashes) or a chat ID from list_chats. Names are refused on purpose:
// sending to the wrong "Ravi" is worse than one extra lookup.
func parseRecipient(r string) (types.JID, error) {
	r = strings.TrimSpace(r)
	if strings.Contains(r, "@") {
		j, err := types.ParseJID(r)
		if err != nil || j.User == "" {
			return types.JID{}, fmt.Errorf("invalid chat ID %q", r)
		}
		switch j.Server {
		case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
			return j.ToNonAD(), nil
		}
		return types.JID{}, fmt.Errorf("can't send to %q", r)
	}
	digits := strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' {
			return c
		}
		if c == '+' || c == ' ' || c == '-' || c == '(' || c == ')' {
			return -1
		}
		return 'x'
	}, r)
	if strings.Contains(digits, "x") || len(digits) < 8 || len(digits) > 15 {
		return types.JID{}, fmt.Errorf("recipient must be a phone number with country code (e.g. 12025550123) or a chat ID from list_chats")
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

func (a *waApp) sendText(ctx context.Context, to types.JID, text string) (string, error) {
	resp, err := a.client.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return "", err
	}
	a.save(ctx, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: to, Sender: a.ownJID(),
		IsFromMe: true, IsGroup: to.Server == types.GroupServer}, ID: resp.ID, Timestamp: resp.Timestamp},
		Message: &waE2E.Message{Conversation: proto.String(text)}}, false)
	return resp.ID, nil
}

func (a *waApp) ownJID() types.JID {
	if a.client.Store.ID != nil {
		return a.client.Store.ID.ToNonAD()
	}
	return types.JID{}
}

func (a *waApp) sendFile(ctx context.Context, to types.JID, path, caption string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if mt == "" {
		mt = http.DetectContentType(data)
	}
	mt = strings.Split(mt, ";")[0]
	kind := whatsmeow.MediaDocument
	switch {
	case strings.HasPrefix(mt, "image/") && mt != "image/svg+xml":
		kind = whatsmeow.MediaImage
	case strings.HasPrefix(mt, "video/"):
		kind = whatsmeow.MediaVideo
	case strings.HasPrefix(mt, "audio/"):
		kind = whatsmeow.MediaAudio
	}
	up, err := a.client.Upload(ctx, data, kind)
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	var msg *waE2E.Message
	cap := proto.String(caption)
	if caption == "" {
		cap = nil
	}
	switch kind {
	case whatsmeow.MediaImage:
		msg = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: cap, Mimetype: proto.String(mt), URL: &up.URL,
			DirectPath: &up.DirectPath, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: &up.FileLength}}
	case whatsmeow.MediaVideo:
		msg = &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: cap, Mimetype: proto.String(mt), URL: &up.URL,
			DirectPath: &up.DirectPath, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: &up.FileLength}}
	case whatsmeow.MediaAudio:
		msg = &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String(mt), URL: &up.URL,
			DirectPath: &up.DirectPath, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: &up.FileLength}}
	default:
		name := filepath.Base(path)
		msg = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: cap, Title: proto.String(name),
			FileName: proto.String(name), Mimetype: proto.String(mt), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength}}
	}
	resp, err := a.client.SendMessage(ctx, to, msg)
	if err != nil {
		return "", err
	}
	a.save(ctx, &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: to, Sender: a.ownJID(),
		IsFromMe: true, IsGroup: to.Server == types.GroupServer}, ID: resp.ID, Timestamp: resp.Timestamp}, Message: msg}, false)
	return resp.ID, nil
}

// download saves a message's photo/video/audio/document under media/<chat>/
// with a name built from the message ID (never the sender's raw file name).
func (a *waApp) download(ctx context.Context, chat, id string) (string, error) {
	blob, _, fn, err := a.store.mediaProto(chat, id)
	if err != nil {
		return "", err
	}
	var msg waE2E.Message
	if err := proto.Unmarshal(blob, &msg); err != nil {
		return "", err
	}
	data, err := a.client.DownloadAny(ctx, &msg)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	dir := filepath.Join(a.cfg.mediaDir(), safeName(chat, "chat"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	ext := filepath.Ext(safeName(fn, ""))
	if ext == "" {
		if exts, _ := mime.ExtensionsByType(http.DetectContentType(data)); len(exts) > 0 {
			ext = exts[0]
		}
	}
	name := safeName(id, "msg")
	if base := strings.TrimSuffix(safeName(fn, ""), ext); base != "" {
		name += "_" + base
	}
	path := filepath.Join(dir, safeName(name+ext, "file"))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

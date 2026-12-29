package main

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"
)

func testHub(t *testing.T) (config, *hubClient, func() *hubClient) {
	t.Helper()
	dir, err := os.MkdirTemp("", "wa") // short path: socket names are limited to 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{dir: dir}
	os.MkdirAll(cfg.outbox(), 0o700)
	st, err := openStore(cfg.messagesDB(), false)
	if err != nil {
		t.Fatal(err)
	}
	st.upsertChat("12025550123@s.whatsapp.net", "Test Person", false, time.Now())
	st.close()
	logger, closer, err := newFileLogger(cfg.logFile())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := func() error {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runHub(ctx, cfg); err != nil {
				t.Errorf("hub: %v", err)
			}
		}()
		return nil
	}
	t.Cleanup(func() { cancel(); wg.Wait(); closer.Close(); os.RemoveAll(dir) })
	mk := func() *hubClient { return &hubClient{cfg: cfg, log: logger, start: start} }
	return cfg, mk(), mk
}

func resultText(r *mcp.CallToolResult) string { return r.Content[0].(*mcp.TextContent).Text }

// Many sessions start at the same moment: one hub, and every one of them works.
func TestManySessionsShareOneHub(t *testing.T) {
	cfg, _, mk := testHub(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := mk().call(context.Background(), "list_chats", listChatsIn{Query: "test"})
			if err != nil || !strings.Contains(resultText(res), "Test Person") {
				t.Errorf("list_chats: %v %v", res, err)
			}
		}()
	}
	wg.Wait()
	if st, err := os.Stat(cfg.socket()); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("socket must be 0600: %v %v", st, err)
	}
	b, _ := os.ReadFile(cfg.logFile())
	if n := strings.Count(string(b), "hub: started"); n != 1 {
		t.Fatalf("%d hubs started, want 1", n)
	}
}

func TestSendRefusedWhenNotLinked(t *testing.T) {
	cfg, c, _ := testHub(t)
	res, err := c.call(context.Background(), "send_message", sendIn{Recipient: "12025550123", Text: "x"})
	if err != nil || !res.IsError || !strings.Contains(resultText(res), "not linked") {
		t.Fatalf("got %v %v", res, err)
	}
	if _, err := os.Stat(cfg.sendLog()); err == nil {
		t.Fatal("a refused send must not be logged as sent")
	}
}

// An older wa-secure still holds the connection: reading works, and the hub
// says why sending does not. (The device is fake and never connects.)
func TestWaitsForOldConnection(t *testing.T) {
	var lock *os.File
	t.Cleanup(func() { lock.Close() }) // runs after the hub has stopped, so the fake device never connects
	cfg, c, _ := testHub(t)
	logger, closer, _ := newFileLogger(cfg.logFile())
	defer closer.Close()
	cli, closeDB, err := newClient(context.Background(), cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	id := types.NewADJID("12025550123", 0, 1)
	cli.Store.ID = &id
	cli.Store.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignatureKey: make([]byte, 32),
		AccountSignature: make([]byte, 64), DeviceSignature: make([]byte, 64)}
	if err := cli.Store.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	closeDB()
	var ok bool
	if lock, ok = takeLock(cfg.lockFile()); !ok {
		t.Fatal("lock")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := c.call(context.Background(), "whatsapp_status", statusIn{})
		if err != nil {
			t.Fatal(err)
		}
		if s := resultText(res); strings.Contains(s, "still holds") && strings.Contains(s, `"connected": false`) {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(s)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

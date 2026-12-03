package whatsapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"watgbridge/database"
	"watgbridge/state"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type qrTestClient struct {
	calls   []qrTestCall
	editErr error
	nextID  int64
}

type qrTestCall struct {
	method    string
	chatID    int64
	messageID int64
}

func (c *qrTestClient) RequestWithContext(_ context.Context, _ string, method string, params map[string]any, _ *gotgbot.RequestOpts) (json.RawMessage, error) {
	call := qrTestCall{method: method, chatID: params["chat_id"].(int64)}
	if method == "editMessageMedia" {
		call.messageID = params["message_id"].(int64)
		c.calls = append(c.calls, call)
		if c.editErr != nil {
			return nil, c.editErr
		}
		return json.RawMessage(`true`), nil
	}
	if method != "sendPhoto" {
		return nil, fmt.Errorf("unexpected Telegram method %s", method)
	}
	c.calls = append(c.calls, call)
	c.nextID++
	return json.RawMessage(fmt.Sprintf(`{"message_id":%d}`, c.nextID)), nil
}

func (*qrTestClient) GetAPIURL(*gotgbot.RequestOpts) string { return "" }
func (*qrTestClient) FileURL(string, string, *gotgbot.RequestOpts) string {
	return ""
}

func TestLoginQRMessagePersistsAndRecovers(t *testing.T) {
	oldDB, oldMessages := state.State.Database, qrMessageIDs
	t.Cleanup(func() {
		state.State.Database = oldDB
		qrMessageIDs = oldMessages
	})
	dbPath := filepath.Join(t.TempDir(), "bridge.db")
	openDB := func() {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		state.State.Database = db
		if err := database.AutoMigrate(); err != nil {
			t.Fatal(err)
		}
	}
	closeDB := func() {
		t.Helper()
		sqlDB, err := state.State.Database.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
	}
	openDB()
	t.Cleanup(closeDB)
	qrMessageIDs = make(map[qrMessageKey]qrMessage)
	client := &qrTestClient{nextID: 100}
	bot := &gotgbot.Bot{User: gotgbot.User{Id: 1}, BotClient: client}
	send := func(owner int64) { sendLoginQRCode(bot, owner, []byte("qr"), zap.NewNop()) }

	send(11)
	send(22)
	send(11)
	closeDB()
	openDB()
	qrMessageIDs = make(map[qrMessageKey]qrMessage)
	send(11)
	send(22)

	expected := []qrTestCall{
		{"sendPhoto", 11, 0}, {"sendPhoto", 22, 0},
		{"editMessageMedia", 11, 101}, {"editMessageMedia", 11, 101},
		{"editMessageMedia", 22, 102},
	}
	for i, want := range expected {
		if len(client.calls) <= i || client.calls[i] != want {
			t.Fatalf("calls = %+v, want %+v", client.calls, expected)
		}
	}
	if len(client.calls) != len(expected) {
		t.Fatalf("calls = %+v, want %+v", client.calls, expected)
	}

	client.editErr = errors.New("temporary Telegram failure")
	send(11)
	if len(client.calls) != 6 || client.calls[5].method != "editMessageMedia" {
		t.Fatalf("temporary edit failure created a new message: %+v", client.calls)
	}

	client.editErr = &gotgbot.TelegramError{Code: 400, Description: "Bad Request: message to edit not found"}
	send(11)
	if len(client.calls) != 8 || client.calls[7].method != "sendPhoto" {
		t.Fatalf("deleted message was not replaced: %+v", client.calls)
	}
	client.editErr = nil
	qrMessageIDs = make(map[qrMessageKey]qrMessage)
	send(11)
	if call := client.calls[len(client.calls)-1]; call != (qrTestCall{"editMessageMedia", 11, 103}) {
		t.Fatalf("replacement was not persisted: %+v", call)
	}

	otherBot := &gotgbot.Bot{User: gotgbot.User{Id: 2}, BotClient: client}
	sendLoginQRCode(otherBot, 11, []byte("qr"), zap.NewNop())
	if call := client.calls[len(client.calls)-1]; call.method != "sendPhoto" {
		t.Fatalf("different bot reused another bot's message: %+v", call)
	}
}

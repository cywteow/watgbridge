package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"strings"
	"sync"

	"watgbridge/database"
	"watgbridge/state"

	"github.com/PaulSonOfLars/gotgbot/v2"
	_ "github.com/jackc/pgx/v5"
	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal/v3"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type whatsmeowLogger struct {
	logger *zap.SugaredLogger
}

func (wl whatsmeowLogger) Warnf(msg string, args ...interface{}) {
	wl.logger.Warnf(msg, args...)
	_ = wl.logger.Sync()
}
func (wl whatsmeowLogger) Errorf(msg string, args ...interface{}) {
	wl.logger.Errorf(msg, args...)
	_ = wl.logger.Sync()
}
func (wl whatsmeowLogger) Infof(msg string, args ...interface{}) {
	wl.logger.Infof(msg, args...)
	_ = wl.logger.Sync()
}
func (wl whatsmeowLogger) Debugf(msg string, args ...interface{}) {
	wl.logger.Debugf(msg, args...)
	_ = wl.logger.Sync()
}
func (wl whatsmeowLogger) Sub(module string) waLog.Logger {
	return whatsmeowLogger{logger: wl.logger.Named(module)}
}

func NewWhatsAppClient() error {

	var (
		cfg    = state.State.Config
		err    error
		logger *zap.Logger
	)

	if cfg.WhatsApp.WhatsmeowDebugMode {
		developmentConfig := zap.NewDevelopmentConfig()
		developmentConfig.OutputPaths = append(developmentConfig.OutputPaths, "whatsmeow_debug.log")
		logger, err = developmentConfig.Build()
		if err != nil {
			panic(fmt.Errorf("failed to initialize development loggers for WhatsMeow client: %s", err))
		}
	} else {
		productionConfig := zap.NewProductionConfig()
		logger, err = productionConfig.Build()
		if err != nil {
			panic(fmt.Errorf("failed to initialize production loggers for WhatsMeow client: %s", err))
		}
	}
	logger = logger.Named("WaTgBridge")
	defer logger.Sync()

	waDatabaseLogger := &whatsmeowLogger{logger: logger.Sugar().Named("WhatsMeow_Database")}
	waClientLogger := &whatsmeowLogger{logger: logger.Sugar().Named("WhatsMeow_Client")}

	store.DeviceProps.Os = proto.String(state.State.Config.WhatsApp.SessionName)
	store.DeviceProps.RequireFullSync = proto.Bool(false)
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	store.DeviceProps.HistorySyncConfig = &waCompanionReg.DeviceProps_HistorySyncConfig{
		FullSyncDaysLimit:              proto.Uint32(0),
		FullSyncSizeMbLimit:            proto.Uint32(0),
		StorageQuotaMb:                 proto.Uint32(0),
		RecentSyncDaysLimit:            proto.Uint32(0),
		SupportCallLogHistory:          proto.Bool(false),
		SupportBotUserAgentChatHistory: proto.Bool(false),
		SupportCagReactionsAndPolls:    proto.Bool(false),
	}

	container, err := sqlstore.New(context.Background(), state.State.Config.WhatsApp.LoginDatabase.Type,
		state.State.Config.WhatsApp.LoginDatabase.URL, waDatabaseLogger)
	if err != nil {
		return fmt.Errorf("could not initialize sqlstore for Whatsapp : %s", err)
	}

	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		return fmt.Errorf("could not initialize device store for Whatsapp : %s", err)
	}

	waContainer = container
	waClientLog = waClientLogger
	waLogger = logger

	client := whatsmeow.NewClient(deviceStore, waClientLogger)
	state.State.WhatsAppClient = client

	if client.Store.ID == nil {
		err = loginWithQR(client, logger)
		if err != nil {
			return err
		}
	} else {
		err = client.Connect()
		if err != nil {
			return fmt.Errorf("could not connect to Whatsapp : %s", err)
		}
	}

	logger.Info("successfully logged into WhatsApp",
		zap.String("push_name", client.Store.PushName),
		zap.String("jid", client.Store.ID.String()),
	)

	return nil
}

var (
	waContainer  *sqlstore.Container
	waClientLog  waLog.Logger
	waLogger     *zap.Logger
	reloginMu    sync.Mutex
	qrMessageMu  sync.Mutex
	qrMessageIDs = make(map[qrMessageKey]qrMessage)
)

type qrMessageKey struct {
	botID   int64
	ownerID int64
}

type qrMessage struct {
	id        int64
	persisted bool
}

// Relogin discards the logged-out session, creates a fresh device and
// client, and sends a new QR code to the owner for authentication.
func Relogin() {
	if !reloginMu.TryLock() {
		return
	}
	defer reloginMu.Unlock()

	if waContainer == nil {
		return
	}

	if old := state.State.WhatsAppClient; old != nil {
		old.Disconnect()
	}

	client := whatsmeow.NewClient(waContainer.NewDevice(), waClientLog)
	client.AddEventHandler(WhatsAppEventHandler)
	state.State.WhatsAppClient = client

	if err := loginWithQR(client, waLogger); err != nil {
		waLogger.Error("failed to re-authenticate WhatsApp", zap.Error(err))
		return
	}

	if client.Store.ID != nil {
		waLogger.Info("successfully re-logged into WhatsApp",
			zap.String("jid", client.Store.ID.String()),
		)
	}
}

func loginWithQR(client *whatsmeow.Client, logger *zap.Logger) error {
	{
		qrChan, _ := client.GetQRChannel(context.Background())
		err := client.Connect()
		if err != nil {
			return fmt.Errorf("could not connect to Whatsapp for login : %s", err)
		}
		for evt := range qrChan {
			if evt.Event == "code" {
				// var png []byte
				// png, _err := qrcode.Encode("aklsdfjasdfaklsdfjlasdfjaskldfjasldfjaklsdfjals", qrcode.Highest, 256)
				// if _err != nil {
				// 	panic(_err)
				// }

				if state.State.TelegramBot != nil {
					qrCodePNG, err := qrcode.Encode(evt.Code, qrcode.Highest, 512)
					for _, ownerID := range state.State.Config.Telegram.OwnerIDs {
						if err != nil {
							state.State.TelegramBot.SendMessage(
								ownerID,
								fmt.Sprintf(
									"Please check your terminal and scan the QR code to login to WhatsApp. Failed to encode to PNG and send here:\n<code>%s</code>",
									html.EscapeString(err.Error()),
								),
								&gotgbot.SendMessageOpts{},
							)
						} else {
							sendLoginQRCode(state.State.TelegramBot, ownerID, qrCodePNG, logger)
						}
					}
				}
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			} else {
				logger.Info("received WhatsApp login event",
					zap.Any("event", evt.Event),
				)
			}
		}
	}
	return nil
}

func sendLoginQRCode(bot *gotgbot.Bot, ownerID int64, qrCodePNG []byte, logger *zap.Logger) {
	qrMessageMu.Lock()
	defer qrMessageMu.Unlock()

	key := qrMessageKey{botID: bot.Id, ownerID: ownerID}
	message, cached := qrMessageIDs[key]
	if !cached {
		messageID, err := database.LoginQRMessageGet(bot.Id, ownerID)
		if err != nil {
			logger.Error("failed to load WhatsApp login QR message ID",
				zap.Int64("owner_id", ownerID), zap.Error(err))
			return
		}
		message = qrMessage{id: messageID, persisted: true}
	}

	media := gotgbot.InputMediaPhoto{
		Media:   gotgbot.InputFileByReader("qrcode.png", bytes.NewReader(qrCodePNG)),
		Caption: "Scan the above QR code to login to WhatsApp.",
	}
	if message.id != 0 {
		if !message.persisted {
			if err := database.LoginQRMessageSet(bot.Id, ownerID, message.id); err != nil {
				logger.Error("failed to save WhatsApp login QR message ID",
					zap.Int64("owner_id", ownerID), zap.Int64("message_id", message.id), zap.Error(err))
			} else {
				message.persisted = true
				qrMessageIDs[key] = message
			}
		}
		_, _, err := bot.EditMessageMedia(media, &gotgbot.EditMessageMediaOpts{
			ChatId:    ownerID,
			MessageId: message.id,
		})
		if err == nil {
			return
		}
		logger.Warn("failed to update WhatsApp login QR code in Telegram",
			zap.Int64("owner_id", ownerID),
			zap.Int64("message_id", message.id),
			zap.Error(err),
		)
		var telegramErr *gotgbot.TelegramError
		if !errors.As(err, &telegramErr) || telegramErr.Code != 400 ||
			!strings.Contains(strings.ToLower(telegramErr.Description), "message to edit not found") {
			return
		}
		media.Media = gotgbot.InputFileByReader("qrcode.png", bytes.NewReader(qrCodePNG))
	}

	sent, err := bot.SendPhoto(ownerID, media.Media, &gotgbot.SendPhotoOpts{Caption: media.Caption})
	if err != nil {
		logger.Error("failed to send WhatsApp login QR code to Telegram",
			zap.Int64("owner_id", ownerID),
			zap.Error(err),
		)
		return
	}
	if sent == nil || sent.MessageId == 0 {
		logger.Error("Telegram returned no WhatsApp login QR message ID", zap.Int64("owner_id", ownerID))
		return
	}
	message = qrMessage{id: sent.MessageId}
	qrMessageIDs[key] = message
	if err := database.LoginQRMessageSet(bot.Id, ownerID, message.id); err != nil {
		logger.Error("failed to save WhatsApp login QR message ID",
			zap.Int64("owner_id", ownerID), zap.Int64("message_id", message.id), zap.Error(err))
		return
	}
	message.persisted = true
	qrMessageIDs[key] = message
}

package tgadapter

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"tg/config"
	"tg/service"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"golang.org/x/net/proxy"
)

type Adapter struct {
	config  config.BotConfig
	bot     *tgbotapi.BotAPI
	service *service.BotService

	jobs     chan tgbotapi.Update
	outgoing chan tgbotapi.Chattable
}

func NewAdapter(cfg config.BotConfig, svc *service.BotService) *Adapter {
	a := &Adapter{
		config:   cfg,
		service:  svc,
		jobs:     make(chan tgbotapi.Update, 200),
		outgoing: make(chan tgbotapi.Chattable, 400),
	}

	if err := a.start(); err != nil {
		panic(err)
	}
	return a
}

func (a *Adapter) start() error {
	client, err := newHTTPClient(a.config.ProxyURL)
	if err != nil {
		return err
	}

	a.bot, err = tgbotapi.NewBotAPIWithClient(a.config.APIKey, tgbotapi.APIEndpoint, client)
	if err != nil {
		return err
	}
	a.bot.Debug = false

	u := tgbotapi.NewUpdate(0)
	u.Timeout = a.config.Timeout
	u.AllowedUpdates = []string{"message", "callback_query"}

	updates := a.bot.GetUpdatesChan(u)

	// sender
	go func() {
		for msg := range a.outgoing {
			if _, err := a.bot.Request(msg); err != nil {
				log.Println("telegram request:", err)
			}
		}
	}()

	// подключаем уведомления админу о записи
	if a.service != nil {
		a.service.SetAdminNotifier(func(adminChatID int64, text string, clientChatID int64) {
			m := tgbotapi.NewMessage(adminChatID, text)
			m.DisableWebPagePreview = true

			// кнопка "Написать клиенту"
			// tg://user?id=... обычно открывает профиль пользователя, откуда можно написать.
			urlToClient := fmt.Sprintf("tg://user?id=%d", clientChatID)
			m.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonURL("Написать клиенту", urlToClient),
				),
			)

			a.send(m)
		})
	}

	// workers
	workers := max(4, runtime.NumCPU()*2)
	for i := 0; i < workers; i++ {
		go func() {
			for upd := range a.jobs {
				a.processUpdate(upd)
			}
		}()
	}

	// reader
	go func() {
		for upd := range updates {
			a.jobs <- upd
		}
	}()

	return nil
}

func (a *Adapter) processUpdate(upd tgbotapi.Update) {
	if upd.Message != nil {
		if upd.Message.IsCommand() {
			if upd.Message.Command() == "start" {
				a.handleStart(upd.Message.Chat.ID)
			}
			return
		}
		a.handleText(upd.Message.Chat.ID, upd.Message.Text)
		return
	}

	if upd.CallbackQuery != nil {
		a.handleCallback(upd)
		return
	}
}

func (a *Adapter) handleStart(chatID int64) {
	reply := a.service.HandleStart(chatID)

	msg := tgbotapi.NewMessage(chatID, reply.Text)
	if len(reply.Menu) > 0 {
		msg.ReplyMarkup = buildKeyboard(reply.Menu)
	}
	a.send(msg)
}

func (a *Adapter) handleText(chatID int64, text string) {
	reply := a.service.HandleText(chatID, text)
	if reply.Text == "" && reply.Menu == nil {
		return
	}

	msg := tgbotapi.NewMessage(chatID, reply.Text)
	if len(reply.Menu) > 0 {
		msg.ReplyMarkup = buildKeyboard(reply.Menu)
	}
	a.send(msg)
}

func (a *Adapter) handleCallback(upd tgbotapi.Update) {
	// ACK callback сразу
	_, _ = a.bot.Request(tgbotapi.NewCallback(upd.CallbackQuery.ID, ""))

	data := upd.CallbackQuery.Data
	if data == "" || data == "noop" {
		return
	}

	chatID := upd.CallbackQuery.Message.Chat.ID
	msgID := upd.CallbackQuery.Message.MessageID

	reply := a.service.HandleAction(chatID, data)

	if reply.Mode == service.ModeEdit {
		a.editMessage(chatID, msgID, reply)
		return
	}

	msg := tgbotapi.NewMessage(chatID, reply.Text)
	if len(reply.Menu) > 0 {
		msg.ReplyMarkup = buildKeyboard(reply.Menu)
	}
	a.send(msg)
}

func (a *Adapter) editMessage(chatID int64, msgID int, reply service.Reply) {
	if reply.Menu != nil {
		edit := tgbotapi.NewEditMessageTextAndMarkup(
			chatID,
			msgID,
			reply.Text,
			buildKeyboard(reply.Menu),
		)
		a.send(edit)
		return
	}

	editText := tgbotapi.NewEditMessageText(chatID, msgID, reply.Text)
	a.send(editText)
	a.send(clearInlineKeyboard(chatID, msgID))
}

func (a *Adapter) send(c tgbotapi.Chattable) {
	a.outgoing <- c
}

func clearInlineKeyboard(chatID int64, msgID int) tgbotapi.EditMessageReplyMarkupConfig {
	return tgbotapi.NewEditMessageReplyMarkup(
		chatID,
		msgID,
		tgbotapi.InlineKeyboardMarkup{
			InlineKeyboard: make([][]tgbotapi.InlineKeyboardButton, 0),
		},
	)
}

// SOCKS5 / HTTP proxy client
func newHTTPClient(proxyURL string) (*http.Client, error) {
	tr := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}

	client := &http.Client{Timeout: 30 * time.Second, Transport: tr}

	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return client, nil
	}

	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}

	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			pass, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pass}
		}

		base := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		dialer, err := proxy.SOCKS5("tcp", u.Host, auth, base)
		if err != nil {
			return nil, err
		}

		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.Dial(network, addr)
		}

	case "http", "https":
		tr.Proxy = http.ProxyURL(u)

	default:
		return nil, &url.Error{Op: "proxy", URL: proxyURL, Err: errUnsupportedProxyScheme(u.Scheme)}
	}

	return client, nil
}

type unsupportedProxySchemeError string

func (e unsupportedProxySchemeError) Error() string { return string(e) }

func errUnsupportedProxyScheme(scheme string) error {
	return unsupportedProxySchemeError("unsupported proxy scheme: " + scheme + " (use socks5:// or http://)")
}

func buildKeyboard(menu service.Menu) tgbotapi.InlineKeyboardMarkup {
	rows := make([][]tgbotapi.InlineKeyboardButton, 0, len(menu))

	for _, row := range menu {
		btns := make([]tgbotapi.InlineKeyboardButton, 0, len(row))
		for _, b := range row {
			btns = append(btns, tgbotapi.NewInlineKeyboardButtonData(b.Text, b.Data))
		}
		rows = append(rows, btns)
	}

	return tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

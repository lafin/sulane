package main

import (
	"context"
	"log"
	"strconv"
	"strings"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
)

// redactTelegramError renders err with every occurrence of token replaced by
// "***". Telegram library errors embed the request URL, which carries the bot
// token, so no telegram error may be formatted verbatim.
func redactTelegramError(err error, token string) string {
	if err == nil {
		return ""
	}
	if token == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), token, "***")
}

// SendTelegramMessage - send telegram message; a no-op when no bot is configured.
// Telegram problems are reported but never abort the caller.
func SendTelegramMessage(ctx context.Context, message string) {
	connect, ok := GetAnyArgFromContext(ctx, keyBot).(func() *tgbotapi.BotAPI)
	if !ok {
		return
	}
	// Parsed first, so a bad chat ID costs no request.
	chatID, err := strconv.ParseInt(GetStringArgFromContext(ctx, keyChatID), 10, 64)
	if err != nil {
		log.Printf("telegram: invalid chat id: %v", err)
		return
	}
	bot := connect()
	if bot == nil {
		return // The connector has already logged why.
	}
	if _, err := bot.Send(tgbotapi.NewMessage(chatID, message)); err != nil {
		log.Printf("telegram: send message: %s", redactTelegramError(err, bot.Token))
	}
}

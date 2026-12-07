package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// A Bot API token becomes part of an HTTPS path. Accept the BotFather alphabet only.
var botTokenPattern = regexp.MustCompile(`^[1-9][0-9]*:[A-Za-z0-9_-]+$`)

func moderatorSecret(name string) (string, error) {
	value, file := os.Getenv(name), os.Getenv(name+"_FILE")
	if file == "" {
		return strings.TrimSpace(value), nil
	}
	if value != "" {
		return "", fmt.Errorf("set only one of %s and %s_FILE", name, name)
	}
	f, err := os.Open(file)
	if err != nil {
		return "", fmt.Errorf("cannot open %s_FILE", name)
	}
	defer f.Close()
	const maxSecretBytes = 512
	b, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil || len(b) > maxSecretBytes {
		return "", fmt.Errorf("cannot read %s_FILE or file too large", name)
	}
	value = strings.TrimSpace(string(b))
	if value == "" {
		return "", fmt.Errorf("empty %s_FILE", name)
	}
	return value, nil
}

func configuredModerator() (*telegramModerator, error) {
	token, err := moderatorSecret("TELEGRAM_BOT_TOKEN")
	if err != nil {
		return nil, err
	}
	chat, err := moderatorSecret("TELEGRAM_CHAT_ID")
	if err != nil {
		return nil, err
	}
	if token == "" && chat == "" {
		return nil, nil // Uploads still enter the durable, non-public review queue.
	}
	id, err := strconv.ParseInt(chat, 10, 64)
	if len(token) > 512 || !botTokenPattern.MatchString(token) || err != nil || id <= 0 || strconv.FormatInt(id, 10) != chat {
		return nil, errors.New("configure both TELEGRAM_BOT_TOKEN (BotFather token) and TELEGRAM_CHAT_ID (positive private user ID)")
	}
	return newTelegramModerator(token, id), nil
}

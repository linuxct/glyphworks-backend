package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModeratorConfiguration(t *testing.T) {
	const token = "123456:test-only_token"
	for _, key := range []string{"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_BOT_TOKEN_FILE", "TELEGRAM_CHAT_ID_FILE"} {
		t.Setenv(key, "")
	}
	if m, err := configuredModerator(); m != nil || err != nil {
		t.Fatalf("queue-only configuration: %v", err)
	}
	for _, tc := range []struct{ name, token, chat string }{
		{"missing chat", token, ""}, {"missing token", "", "123456789"}, {"group chat", token, "-123456789"}, {"chat name", token, "@secret_name"}, {"invalid token", "not/a:token", "123456789"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TELEGRAM_BOT_TOKEN", tc.token)
			t.Setenv("TELEGRAM_CHAT_ID", tc.chat)
			_, err := configuredModerator()
			if err == nil {
				t.Fatal("accepted invalid credentials")
			}
			for _, value := range []string{tc.token, tc.chat} {
				if value != "" && strings.Contains(err.Error(), value) {
					t.Fatal("credential in error")
				}
			}
		})
	}
	t.Setenv("TELEGRAM_CHAT_ID", "123456789")
	t.Setenv("TELEGRAM_BOT_TOKEN", token)
	if m, err := configuredModerator(); m == nil || err != nil {
		t.Fatal("valid direct config rejected", err)
	}
	for _, s := range []struct{ key, val string }{{"TELEGRAM_BOT_TOKEN", token}, {"TELEGRAM_CHAT_ID", "123456789"}} {
		p := filepath.Join(t.TempDir(), s.key)
		if err := os.WriteFile(p, []byte(s.val+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(s.key+"_FILE", p)
		if _, err := configuredModerator(); err == nil {
			t.Fatal("ambiguous config accepted")
		}
		t.Setenv(s.key, "")
	}
	if m, err := configuredModerator(); m == nil || err != nil {
		t.Fatal("valid file config rejected", err)
	}
	p := os.Getenv("TELEGRAM_BOT_TOKEN_FILE")
	for _, v := range []string{"\n", strings.Repeat("a", 513)} {
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := configuredModerator(); err == nil {
			t.Fatal("invalid secret file accepted")
		}
	}
	t.Setenv("TELEGRAM_BOT_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"))
	if _, err := configuredModerator(); err == nil {
		t.Fatal("missing file accepted")
	}
}

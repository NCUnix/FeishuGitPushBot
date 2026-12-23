package bot

import (
	"github.com/knadh/koanf/parsers/dotenv"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"log/slog"
	"strings"
)

type Config struct {
	Feishu struct {
		AppID     string `koanf:"app_id"`
		AppSecret string `koanf:"app_secret"`
		ChatID    string `koanf:"chat_id"`
	} `koanf:"feishu"`
	Github struct {
		Key      string `koanf:"github_key"`
		BotUsers string `koanf:"bot_users"`
	} `koanf:"github"`
	Database struct {
		URL string `koanf:"url"`
	} `koanf:"database"`
	Events struct {
		MergeWindow       int `koanf:"merge_window"`
		ThreadReplyWindow int `koanf:"thread_reply_window"`
	} `koanf:"events"`
	Security struct {
		AllowedIPs string `koanf:"allowed_ips"`
	} `koanf:"security"`
}

var C Config

func LoadConfig() {
	k := koanf.New(".")
	_, _ = k.Load(file.Provider(".env"), dotenv.Parser()), k.Load(file.Provider("../.env"), dotenv.Parser())
	if err := k.Load(env.Provider("", ".", cfgEnvKey), nil); err != nil {
		slog.Error("failed to load environment variables", "error", err)
		panic("failed to load environment variables")
	}
	if err := k.Unmarshal("", &C); err != nil {
		slog.Error("failed to unmarshal configuration", "error", err)
		panic("failed to unmarshal configuration")
	}
	if C.Feishu.AppID == "" || C.Feishu.AppSecret == "" {
		slog.Warn("AppID or AppSecret not set, message sending might be limited")
	}
	if C.Database.URL == "" {
		slog.Warn("DATABASE_URL is not set, message records will not be saved for updates or replies")
	}
	C.Events.MergeWindow = pick(C.Events.MergeWindow == 0, 15, C.Events.MergeWindow)
	C.Events.ThreadReplyWindow = pick(C.Events.ThreadReplyWindow == 0, 60, C.Events.ThreadReplyWindow)
	slog.Info("Event merge window", "minutes", C.Events.MergeWindow)
	slog.Info("Thread reply window", "minutes", C.Events.ThreadReplyWindow)
	if C.Security.AllowedIPs != "" {
		slog.Info("Webhook IP whitelist enabled", "ips", C.Security.AllowedIPs)
	}
}

var cfgExactKeys = map[string]string{"github_key": "github.github_key", "github_bot_users": "github.bot_users", "database_url": "database.url", "events_merge_window": "events.merge_window", "events_thread_reply_window": "events.thread_reply_window", "github_webhook_ips": "security.allowed_ips"}

func cfgEnvKey(s string) string {
	s = strings.ToLower(s)
	rest, ok := strings.CutPrefix(s, "feishu_")
	return pick(ok, "feishu."+rest, orDefault(cfgExactKeys[s], s))
}

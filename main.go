package main

import (
	"github.com/NCUnix/FeishuGitPushBot/bot"
	"log/slog"
	"os"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	bot.LoadConfig()
	bot.InitDB()
	bot.StartWorker()
	slog.Info("System starting...")
	if err := bot.InitRouter().Run(":8080"); err != nil {
		slog.Error("Service failed", "error", err)
		os.Exit(1)
	}
}

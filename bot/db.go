package bot

import (
	"context"
	"database/sql"
	"embed"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/uptrace/bun/migrate"
	"log/slog"
	"time"
)

//go:embed migrations/*.sql
var sqlMigrations embed.FS
var DB *bun.DB

type MessageRecord struct {
	bun.BaseModel                              `bun:"table:message_records,alias:mr"`
	ID                                         uint64    `bun:",pk,autoincrement"`
	GithubID                                   string    `bun:",unique,notnull"`
	FeishuMessageID, ChatID, RepoName          string    `bun:",notnull"`
	Ref                                        string    `bun:""`
	EventType                                  string    `bun:",notnull"`
	Content, CardString                        string    `bun:"type:text"`
	CreatedAt, UpdatedAt                       time.Time `bun:",nullzero,notnull,default:current_timestamp"`
	DeletedAt                                  time.Time `bun:",soft_delete,nullzero"`
	EventID                                    uint64    `bun:",notnull"`
	HeadSHA                                    string    `bun:""`
	ImageStatus                                string    `bun:",default:'done'"`
	AvatarURL                                  string    `bun:""`
	WorkflowStartedAt                          time.Time `bun:",nullzero"`
	TimeoutNotified                            bool      `bun:",default:false"`
	RecordType                                 string    `bun:",default:'normal'"`
	ParentMsgID, Sender, SenderURL, AvatarURL2 string    `bun:""`
}
type WebhookEvent struct {
	bun.BaseModel        `bun:"table:webhook_events,alias:we"`
	ID                   uint64    `bun:",pk,autoincrement"`
	DeliveryID           string    `bun:",unique"`
	EventType            string    `bun:",notnull"`
	HookID               int64     `bun:""`
	Payload              string    `bun:"type:text"`
	Status               string    `bun:",default:'pending'"`
	RetryCount           int       `bun:",default:0"`
	RescheduleCount      int       `bun:",default:0"`
	HeadSHA, Ref         string    `bun:""`
	CreatedAt, UpdatedAt time.Time `bun:",nullzero,notnull,default:current_timestamp"`
}
type ImageCache struct {
	bun.BaseModel `bun:"table:image_caches,alias:ic"`
	URL           string    `bun:",pk"`
	ImgKey        string    `bun:",notnull"`
	Hash          string    `bun:",nullzero"`
	UpdatedAt     time.Time `bun:",nullzero,notnull,default:current_timestamp"`
}
type EventLock struct {
	bun.BaseModel `bun:"table:event_locks,alias:el"`
	LockKey       string    `bun:",pk"`
	ExpiresAt     time.Time `bun:",notnull"`
	CreatedAt     time.Time `bun:",nullzero,notnull,default:current_timestamp"`
}

func InitDB() {
	if C.Database.URL == "" {
		slog.Warn("Skipping database initialization: DATABASE_URL not set")
		return
	}
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(C.Database.URL))), pgdialect.New())
	DB = db
	ctx, migrations := context.Background(), migrate.NewMigrations()
	if err := migrations.Discover(sqlMigrations); err != nil {
		slog.Error("Failed to discover SQL migrations", "error", err)
		return
	}
	migrator := migrate.NewMigrator(db, migrations)
	if err := migrator.Init(ctx); err != nil {
		slog.Error("Failed to init migration tables", "error", err)
		return
	}
	group, err := migrator.Migrate(ctx)
	if err != nil {
		slog.Error("SQL migration failed", "error", err)
		return
	}
	if group.IsZero() {
		slog.Info("SQL migrations up to date")
	} else {
		slog.Info("SQL migrations applied", "group", group.ID)
	}
	slog.Info("Database initialization successful")
}

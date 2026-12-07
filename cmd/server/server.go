package main

import (
	"context"
	"database/sql"
	"log/slog"

	_ "github.com/lib/pq"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type server struct {
	broker    *Broker
	sessions  *SessionManager
	outbox    *OutboxDispatcher
	apiKeys   map[string]string
	log       *slog.Logger
	staticDir string
	landline  *landlineService // nil unless LANDLINE_ENABLED=true
}

func openDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(50)
	db.SetMaxIdleConns(10)
	return db, nil
}

func newServer(ctx context.Context, dbPath, staticDir string, maxCalls int, log *slog.Logger) (*server, error) {
	db, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}
	container := sqlstore.NewWithDB(db, "postgres", waLog.Noop)
	if err := container.Upgrade(ctx); err != nil {
		return nil, err
	}
	store, err := newSessionStore(ctx, db)
	if err != nil {
		return nil, err
	}

	waLogger := waLog.Noop
	if log.Enabled(ctx, slog.LevelDebug) {
		waLogger = waLog.Stdout("WA", "INFO", true)
	}

	outbox := newOutboxDispatcher(ctx, db, log)
	broker := NewBroker()
	broker.setStore(store)
	mgr := newSessionManager(ctx, container, broker, store, outbox, waLogger, log, maxCalls)
	broker.SnapshotFn = mgr.snapshotEvents

	startScheduler(ctx, db, mgr, log)

	return &server{
		broker:    broker,
		sessions:  mgr,
		outbox:    outbox,
		apiKeys:   loadPlatformAPIKeys(),
		log:       log,
		staticDir: staticDir,
	}, nil
}

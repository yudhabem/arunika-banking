package kit

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenDB menyambung ke PostgreSQL (PGHOST, PGUSER, PGPASSWORD, PGDATABASE) lalu menjalankan migrate sampai berhasil.
// init.sql hanya jalan saat database pertama dibuat; perubahan sesudahnya ada di migrate dan harus aman diulang.
func OpenDB(ctx context.Context, migrate string) (*pgxpool.Pool, error) {
	db, err := pgxpool.New(ctx, "")
	if err != nil {
		return nil, err
	}
	for {
		if _, err = db.Exec(ctx, migrate); err == nil {
			return db, nil
		}
		slog.Warn("menunggu database", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

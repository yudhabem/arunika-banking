// Service notification: menerima pesan (OTP dan hasil transaksi) dan menyimpannya untuk ditampilkan ke nasabah.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"arunika/kit"
)

const schema = `CREATE SCHEMA IF NOT EXISTS notification;
	CREATE TABLE IF NOT EXISTS notification.messages (
		id          bigint PRIMARY KEY, -- diberikan pengirim: pesan yang dikirim ulang tidak tersimpan dua kali
		customer_id text NOT NULL,
		kind        text NOT NULL,
		text        text NOT NULL,
		at          timestamptz NOT NULL);
	CREATE INDEX IF NOT EXISTS messages_customer ON notification.messages (customer_id, id DESC)`

type message struct {
	ID         int64     `json:"id"`
	CustomerID string    `json:"customer_id"`
	Kind       string    `json:"kind"` // OTP | STATUS
	Text       string    `json:"text"`
	At         time.Time `json:"at"`
}

type server struct{ db *pgxpool.Pool }

// ponytail: "SMS"-nya hanya tampil di layar demo; panggil penyedia SMS sungguhan di sini.
func (s *server) send(r *http.Request) (any, error) {
	var m message
	if err := kit.Decode(r, &m); err != nil {
		return nil, err
	}
	if m.ID <= 0 || m.CustomerID == "" || m.Text == "" {
		return nil, kit.Fail(http.StatusBadRequest, "BIZ_INVALID_REQUEST", "pesan tidak lengkap")
	}
	tag, err := s.db.Exec(r.Context(), `INSERT INTO notification.messages (id, customer_id, kind, text, at) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
		m.ID, m.CustomerID, m.Kind, m.Text, m.At)
	if err != nil {
		return nil, err
	}
	// Isi pesan tidak pernah masuk trace atau log, karena bisa memuat OTP.
	about := []attribute.KeyValue{attribute.Int64("notification.id", m.ID), attribute.String("notification.kind", m.Kind),
		attribute.String("notification.channel", "SMS"), attribute.String("notification.customer_id", m.CustomerID)}
	trace.SpanFromContext(r.Context()).SetAttributes(about...)
	if tag.RowsAffected() > 0 {
		slog.LogAttrs(r.Context(), slog.LevelInfo, "Notifikasi terkirim", kit.SlogAttrs(append(about, kit.Attributes(r.Context())...))...)
	}
	return struct{}{}, nil
}

func (s *server) list(r *http.Request) (any, error) {
	rows, err := s.db.Query(r.Context(), `SELECT id, customer_id, kind, text, at FROM notification.messages WHERE customer_id=$1 ORDER BY id DESC LIMIT 20`, r.URL.Query().Get("customer_id"))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[message])
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopTelemetry, err := kit.Setup(ctx, "arunika-notification")
	if err != nil {
		panic(err)
	}
	db, err := kit.OpenDB(ctx, schema)
	if err != nil {
		panic(err)
	}
	s := &server{db}
	mux := http.NewServeMux()
	kit.Handle(mux, "POST /notifications", true, s.send)
	kit.Handle(mux, "GET /notifications", false, s.list)
	if err := kit.Serve(ctx, ":8080", mux); err != nil {
		panic(err)
	}
	flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopTelemetry(flush)
}

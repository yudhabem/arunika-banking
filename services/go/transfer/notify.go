package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"arunika/kit"
)

// notify menaruh pesan di antrean, di transaksi DB yang sama dengan perubahan statusnya. Pesan tidak pernah hilang
// walau service notification sedang mati, dan tidak pernah terkirim untuk perubahan yang batal tersimpan.
func notify(ctx context.Context, tx pgx.Tx, id, customer, text string) error {
	_, err := tx.Exec(ctx, `INSERT INTO orch.notifications (transfer_id, customer_id, text) VALUES ($1,$2,$3)`, id, customer, text)
	return err
}

type message struct {
	ID         int64     `json:"id"` // kunci idempotensi di service notification
	CustomerID string    `json:"customer_id"`
	Kind       string    `json:"kind"` // OTP | STATUS
	Text       string    `json:"text"`
	At         time.Time `json:"at"`
}

// deliver mengirim pesan tertua ke service notification lalu menghapusnya dari antrean. pgx.ErrNoRows = antrean kosong.
func (s *server) deliver(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		m, transferID := message{Kind: "STATUS"}, ""
		if err := tx.QueryRow(ctx, `SELECT id, transfer_id, customer_id, text, at FROM orch.notifications
			ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&m.ID, &transferID, &m.CustomerID, &m.Text, &m.At); err != nil {
			return err
		}
		if strings.HasPrefix(m.Text, "OTP ") {
			m.Kind = "OTP"
		}
		call, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if transferID != "" { // kosong: pesan dari versi lama
			t, err := s.byID(ctx, transferID)
			if err != nil {
				return err
			}
			call = kit.With(transferContext(call, t.ID), t.attributes()...)
		}
		if err := s.notification.Call(call, http.MethodPost, "/notifications", m, &struct{}{}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM orch.notifications WHERE id=$1`, m.ID)
		return err
	})
}

func (s *server) courier(ctx context.Context) {
	const idle = 300 * time.Millisecond
	wait := idle
	for ctx.Err() == nil {
		err := s.deliver(context.WithoutCancel(ctx))
		switch {
		case err == nil:
			wait = idle
			continue
		case errors.Is(err, pgx.ErrNoRows):
			wait = idle
		default:
			wait = min(2*wait, 15*time.Second)
			slog.LogAttrs(ctx, slog.LevelWarn, "Notifikasi belum terkirim, dicoba ulang", kit.SlogAttrs(kit.ErrorAttributes(kit.Describe(err)))...)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

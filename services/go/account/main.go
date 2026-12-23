// Service account: pintu ke data rekening (saldo, mutasi) dan pergerakan dana (hold, jurnal).
// Pembukuannya sendiri dikerjakan ledger Java; service ini tidak menyimpan apa pun.
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"arunika/kit"
)

type account struct {
	No         string `json:"no"`
	CustomerID string `json:"customer_id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Balance    int64  `json:"balance"`
	Held       int64  `json:"held"`
	Status     string `json:"status"`
}

type server struct{ ledger *kit.Client }

// call lebih singkat dari batas waktu service transfer (3 detik), supaya yang terlambat jelas ketahuan: ledger.
func (s *server) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	return s.ledger.Call(ctx, method, path, in, out)
}

func (s *server) list(r *http.Request) (any, error) {
	customer := r.URL.Query().Get("customer_id")
	if customer == "" { // tanpa ini ledger mengembalikan semua rekening
		return nil, kit.Fail(http.StatusBadRequest, "BIZ_CUSTOMER_REQUIRED", "nasabah wajib diisi")
	}
	var out []account
	err := s.call(r.Context(), http.MethodGet, "/accounts?customer_id="+url.QueryEscape(customer), nil, &out)
	return out, err
}

func (s *server) get(r *http.Request) (any, error) {
	span := trace.SpanFromContext(r.Context())
	span.SetAttributes(attribute.String("account.number", r.PathValue("no")))
	a := &account{}
	if err := s.call(r.Context(), http.MethodGet, "/accounts/"+url.PathEscape(r.PathValue("no")), nil, a); err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("account.name", a.Name), attribute.String("account.customer_id", a.CustomerID), attribute.String("account.kind", a.Kind),
		attribute.String("account.status", a.Status), attribute.Int64("account.balance", a.Balance), attribute.Int64("account.available", a.Balance-a.Held))
	return a, nil
}

func (s *server) statement(r *http.Request) (any, error) {
	trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("account.number", r.PathValue("no")))
	var out json.RawMessage
	err := s.call(r.Context(), http.MethodGet, "/accounts/"+url.PathEscape(r.PathValue("no"))+"/statement", nil, &out)
	return out, err
}

func (s *server) hold(r *http.Request) (any, error) {
	var in struct {
		TxnID   string `json:"txn_id"`
		Account string `json:"account"`
		Amount  int64  `json:"amount"`
	}
	if err := kit.Decode(r, &in); err != nil {
		return nil, err
	}
	trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("account.number", in.Account), attribute.Int64("hold.amount", in.Amount))
	var out json.RawMessage
	err := s.call(r.Context(), http.MethodPost, "/holds", in, &out)
	return out, err
}

func (s *server) release(r *http.Request) (any, error) {
	var out json.RawMessage
	err := s.call(r.Context(), http.MethodPost, "/holds/"+url.PathEscape(r.PathValue("txn"))+"/release", nil, &out)
	return out, err
}

func (s *server) journal(r *http.Request) (any, error) {
	var in struct {
		TxnID     string `json:"txn_id"`
		Kind      string `json:"kind"`
		Narrative string `json:"narrative"`
		Entries   []struct {
			Account string `json:"account"`
			Amount  int64  `json:"amount"`
		} `json:"entries"`
		CaptureHold bool `json:"capture_hold"`
	}
	if err := kit.Decode(r, &in); err != nil {
		return nil, err
	}
	trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("journal.kind", in.Kind), attribute.String("journal.narrative", in.Narrative), attribute.Int("journal.entries", len(in.Entries)))
	var out json.RawMessage
	err := s.call(r.Context(), http.MethodPost, "/journals", in, &out)
	return out, err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopTelemetry, err := kit.Setup(ctx, "arunika-account")
	if err != nil {
		panic(err)
	}
	s := &server{kit.NewClient("LEDGER", os.Getenv("LEDGER_URL"))}
	mux := http.NewServeMux()
	kit.Handle(mux, "GET /accounts", false, s.list)
	kit.Handle(mux, "GET /accounts/{no}", true, s.get)
	kit.Handle(mux, "GET /accounts/{no}/statement", true, s.statement)
	kit.Handle(mux, "POST /holds", true, s.hold)
	kit.Handle(mux, "POST /holds/{txn}/release", true, s.release)
	kit.Handle(mux, "POST /journals", true, s.journal)
	if err := kit.Serve(ctx, ":8080", mux); err != nil {
		panic(err)
	}
	flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopTelemetry(flush)
}

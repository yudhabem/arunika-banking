package kit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transaksi.log")
	w, err := logWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("satu\n"))
	if b, _ := os.ReadFile(path); string(b) != "satu\n" {
		t.Errorf("isi file = %q", b)
	}
	if _, err := logWriter("/dev/null/x/transaksi.log"); err == nil {
		t.Error("path yang tidak bisa ditulis harus ketahuan")
	}
}

// Atribut transaksi harus sampai ke service berikutnya, di trace yang sama, dan nominal tetap angka.
func TestAtributAntarService(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	mux := http.NewServeMux()
	Handle(mux, "POST /holds", true, func(*http.Request) (any, error) { return struct{}{}, nil })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	want := []attribute.KeyValue{attribute.String("transfer.sender.name", "SITI \"R\", é; =100%"), attribute.String("transfer.sender.account", "0012"), attribute.Int64("transfer.amount", 1_500_000)}
	ctx, span := Start(With(context.Background(), want...), "langkah")
	if err := NewClient("ACCOUNT", srv.URL).Call(ctx, http.MethodPost, "/holds", struct{}{}, &struct{}{}); err != nil {
		t.Fatal(err)
	}
	span.End()
	time.Sleep(50 * time.Millisecond) // span server ditutup setelah jawabannya terkirim
	if n := len(rec.Ended()); n != 3 {
		t.Fatalf("%d span, harusnya 3: langkah, client, server", n)
	}
	for _, s := range rec.Ended() {
		if s.SpanContext().TraceID() != span.SpanContext().TraceID() {
			t.Errorf("span %q ada di trace lain", s.Name())
		}
		got := attribute.NewSet(s.Attributes()...)
		for _, w := range want {
			if v, _ := got.Value(w.Key); v != w.Value {
				t.Errorf("span %q: %s = %v, harusnya %v", s.Name(), w.Key, v.AsInterface(), w.Value.AsInterface())
			}
		}
	}
}

func TestKlasifikasiError(t *testing.T) {
	mux := http.NewServeMux()
	Handle(mux, "GET /tolak", false, func(*http.Request) (any, error) {
		return nil, Fail(http.StatusUnprocessableEntity, "BIZ_INSUFFICIENT_BALANCE", "saldo tersedia tidak cukup")
	})
	Handle(mux, "GET /rusak", false, func(*http.Request) (any, error) { return nil, context.Canceled })
	Handle(mux, "GET /lambat", false, func(*http.Request) (any, error) { time.Sleep(300 * time.Millisecond); return nil, nil })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, c := range []struct {
		base, path, code string
		rejected         bool
	}{
		{srv.URL, "/tolak", "BIZ_INSUFFICIENT_BALANCE", true},
		{srv.URL, "/rusak", "TECH_INTERNAL_ERROR", false},
		{srv.URL, "/lambat", "TECH_LEDGER_TIMEOUT", false},
		{srv.URL, "/tidakada", "TECH_LEDGER_ERROR", false}, // 404 tanpa kode = alamat salah, bukan penolakan bisnis
		{"http://127.0.0.1:1", "/", "TECH_LEDGER_UNAVAILABLE", false},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := NewClient("LEDGER", c.base).Call(ctx, http.MethodGet, c.path, nil, &struct{}{})
		cancel()
		if err == nil {
			t.Errorf("%s: harusnya gagal", c.path)
			continue
		}
		if code, msg := Describe(err); code != c.code || msg == "" || Rejected(err) != c.rejected {
			t.Errorf("%s: kode %s (%q) ditolak=%v, harusnya %s ditolak=%v", c.path, code, msg, Rejected(err), c.code, c.rejected)
		}
	}
}

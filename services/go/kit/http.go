// Package kit berisi yang sama di ketiga service Go: HTTP/JSON, kode error, dan telemetry.
package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Client memanggil satu service lain. name dipakai di kode error: TECH_<name>_TIMEOUT.
type Client struct {
	name, base string
	http       *http.Client
}

func NewClient(name, base string) *Client {
	// IdleConnTimeout lebih pendek dari batas idle server Java (30 detik), supaya koneksi basi jarang terpakai.
	t := &http.Transport{DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, MaxIdleConnsPerHost: 16, IdleConnTimeout: 20 * time.Second}
	return &Client{name, base, &http.Client{Transport: t}}
}

// Call mengirim in sebagai JSON dan membaca jawabannya ke out. Batas waktunya dari ctx.
func (c *Client) Call(ctx context.Context, method, path string, in, out any) (err error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Semua operasi tulis di sini idempoten. Slice kosong = net/http boleh mengulang di koneksi basi, header-nya tidak terkirim.
	req.Header["X-Idempotency-Key"] = []string{}

	first, _, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	span := startClient(ctx, method+" "+req.URL.Hostname()+"/"+first, req.Header) // tanpa ID, supaya nama span tidak terpecah
	defer func() {
		if err != nil {
			SpanError(span, err)
		}
		span.End()
	}()

	res, err := c.http.Do(req)
	if err != nil {
		return c.unreachable(ctx, err)
	}
	defer res.Body.Close()
	span.SetAttributes(attribute.Int("http.response.status_code", res.StatusCode))
	b, err := io.ReadAll(io.LimitReader(res.Body, 10<<20))
	if err != nil {
		return c.unreachable(ctx, err)
	}
	if res.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return Fail(http.StatusBadGateway, "TECH_"+c.name+"_ERROR", "jawaban tidak terbaca: %v", err)
		}
		return nil
	}
	var e struct{ Error Error }
	if json.Unmarshal(b, &e) == nil && e.Error.Code != "" {
		e.Error.Status = res.StatusCode
		return &e.Error
	}
	// Tanpa kode berarti bukan jawaban aplikasinya (mis. 404 dari alamat yang salah): jangan dianggap penolakan bisnis.
	return Fail(http.StatusBadGateway, "TECH_"+c.name+"_ERROR", "HTTP %d dari %s", res.StatusCode, c.name)
}

func (c *Client) unreachable(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Fail(http.StatusGatewayTimeout, "TECH_"+c.name+"_TIMEOUT", "%v", err)
	}
	return Fail(http.StatusServiceUnavailable, "TECH_"+c.name+"_UNAVAILABLE", "%v", err)
}

func Decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(v); err != nil {
		return Fail(http.StatusBadRequest, "BIZ_INVALID_REQUEST", "isi permintaan tidak valid")
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Reply mengirim hasil, atau error dalam bentuk yang dikenali Client. Error yang tidak dikenal
// tidak dibocorkan; pemanggil yang mencatatnya.
func Reply(w http.ResponseWriter, span trace.Span, out any, err error) {
	if err == nil {
		reply(w, http.StatusOK, out)
		return
	}
	SpanError(span, err)
	var known *Error
	if !errors.As(err, &known) {
		known = &Error{http.StatusInternalServerError, InternalError, "gangguan internal"}
	}
	reply(w, known.Status, map[string]*Error{"error": known})
}

// Handle memasang satu alamat. traced=false untuk halaman yang dimuat ulang terus oleh browser: cuma jadi derau di trace.
func Handle(mux *http.ServeMux, pattern string, traced bool, h func(*http.Request) (any, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		span := trace.SpanFromContext(context.Background()) // no-op
		if traced {
			var ctx context.Context
			ctx, span = StartServer(r, pattern)
			defer span.End()
			r = r.WithContext(ctx)
		}
		out, err := h(r)
		if err != nil {
			if code, msg := Describe(err); Technical(code) {
				slog.LogAttrs(r.Context(), slog.LevelError, "Permintaan gagal: "+msg, append(SlogAttrs(append(ErrorAttributes(code, msg), Attributes(r.Context())...)), slog.String("http.route", pattern))...)
			}
		}
		Reply(w, span, out, err)
	})
}

// Serve melayani sampai ctx selesai, lalu menunggu permintaan yang sedang berjalan.
func Serve(ctx context.Context, addr string, mux *http.ServeMux) error {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	slog.Info("service siap", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return nil
}

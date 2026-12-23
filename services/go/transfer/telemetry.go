// Trace dan log transaksi, dengan atribut yang sama persis.
//
// Satu transaksi = satu trace. Langkah saga dikerjakan worker/pod yang berbeda pada waktu berbeda, jadi trace ID
// diturunkan dari ID transaksi: siapa pun yang melanjutkan otomatis masuk ke trace yang sama.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"log/slog"
	"math/rand/v2"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"arunika/kit"
)

type rootKey struct{}

// idGenerator memberi ID acak, kecuali untuk span induk transaksi yang ID-nya diturunkan dari ID transaksi.
type idGenerator struct{}

func (idGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	if id, ok := ctx.Value(rootKey{}).(string); ok {
		return transferIDs(id)
	}
	var t trace.TraceID
	binary.NativeEndian.PutUint64(t[:8], rand.Uint64()|1) // |1: tidak pernah nol, karena ID nol tidak sah
	binary.NativeEndian.PutUint64(t[8:], rand.Uint64())
	return t, idGenerator{}.NewSpanID(ctx, t)
}

func (idGenerator) NewSpanID(context.Context, trace.TraceID) (s trace.SpanID) {
	binary.NativeEndian.PutUint64(s[:], rand.Uint64()|1)
	return s
}

func transferIDs(id string) (t trace.TraceID, s trace.SpanID) {
	h := sha256.Sum256([]byte(id))
	copy(t[:], h[:16])
	copy(s[:], h[16:24])
	return t, s
}

// transferContext menempelkan trace transaksi ke ctx, dari proses mana pun ia dipanggil.
func transferContext(ctx context.Context, id string) context.Context {
	tid, sid := transferIDs(id)
	return trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true}))
}

// startStep membuka span satu langkah saga di dalam trace transaksinya.
func startStep(ctx context.Context, t *transfer) (context.Context, trace.Span) {
	return kit.Start(kit.With(transferContext(ctx, t.ID), t.attributes()...), workDone[t.State])
}

// logTransfer menulis satu log transaksi. trace_id-nya sama dengan trace transaksi, jadi keduanya bisa saling dicari.
func logTransfer(ctx context.Context, t *transfer, level slog.Level, msg string, errAttrs []attribute.KeyValue, extra ...slog.Attr) {
	tid, _ := transferIDs(t.ID)
	attrs := append(kit.SlogAttrs(append(t.attributes(), errAttrs...)), slog.String("trace_id", tid.String()))
	slog.LogAttrs(transferContext(ctx, t.ID), level, msg, append(attrs, extra...)...)
}

// logStep mencatat perubahan status yang SUDAH tersimpan di database.
func logStep(ctx context.Context, t *transfer, st step) {
	from := st.from
	if from == "" {
		from = t.State
	}
	now := *t
	now.State = st.to
	if st.reason != "" {
		now.Reason, now.ErrCode = st.reason, st.code
	}
	if st.risk != nil {
		now.Risk, now.RiskReasons, now.Approvals = st.risk.Score, strings.Join(st.risk.Reasons, "; "), st.approvals
	}
	code, msg := now.ErrCode, now.Reason
	if st.code != "" && st.reason == "" { // gangguan sementara: tidak ikut tersimpan sebagai penyebab gagal
		code, msg = st.code, st.msg
	}
	var errAttrs []attribute.KeyValue
	if code != "" {
		errAttrs = kit.ErrorAttributes(code, msg)
	}
	level := slog.LevelInfo
	switch {
	case st.to == "INVESTIGATION":
		level = slog.LevelError // butuh tindakan manusia
	case code != "" || terminal(st.to) && st.to != "COMPLETED":
		level = slog.LevelWarn
	}
	logTransfer(ctx, &now, level, workDone[from]+": "+strings.TrimSpace(st.msg), errAttrs, slog.String("transfer.previous_state", from), slog.String("handled_by", st.by))
}

// logRejected mencatat permintaan yang ditolak sebelum menjadi transaksi, atau OTP/keputusan yang tidak diterima.
func logRejected(ctx context.Context, about []attribute.KeyValue, route string, cause error) {
	code, msg := kit.Describe(cause)
	level, title := slog.LevelWarn, "Permintaan ditolak: "
	if kit.Technical(code) {
		level, title = slog.LevelError, "Permintaan gagal: "
	}
	attrs := append(kit.SlogAttrs(append(kit.ErrorAttributes(code, msg), about...)), slog.String("http.route", route))
	slog.LogAttrs(ctx, level, title+msg, attrs...)
}

// finishTrace menerbitkan span induk ketika transaksi berakhir: durasinya dari permintaan dibuat sampai final,
// dan setiap perubahan status (termasuk OTP dan siapa yang menyetujui) menjadi span event.
func (s *server) finishTrace(ctx context.Context, id string) {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return // tracing mati
	}
	t, err := s.byID(ctx, id)
	if err != nil {
		return
	}
	full, err := s.load(ctx, id)
	if err != nil {
		return
	}
	recordTransfer(t, full.Events)
}

func recordTransfer(t *transfer, events []transferEvent) {
	ctx := kit.With(context.WithValue(context.Background(), rootKey{}, t.ID), t.attributes()...)
	_, span := kit.Start(ctx, "Transfer "+t.Product, trace.WithNewRoot(), trace.WithTimestamp(t.CreatedAt))
	for _, e := range events {
		span.AddEvent(e.Title, trace.WithTimestamp(e.At), trace.WithAttributes(attribute.String("transfer.state", e.State),
			attribute.String("handled_by", e.Service), attribute.String("message", e.Message)))
	}
	if t.State == "COMPLETED" {
		span.SetStatus(otelcodes.Ok, "")
	} else {
		span.SetStatus(otelcodes.Error, t.State+": "+t.Reason)
		if t.ErrCode != "" {
			span.SetAttributes(kit.ErrorAttributes(t.ErrCode, t.Reason)...)
		}
	}
	span.End()
}

// requestAttributes: yang sudah diketahui dari permintaan, jadi inquiry yang gagal pun tetap terlacak.
func requestAttributes(r *transferRequest) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("transfer.channel", r.Product),
		attribute.String("transfer.sender.customer_id", r.CustomerID),
		attribute.String("transfer.sender.username", r.Initiator),
		attribute.String("transfer.sender.account", r.SrcAccount),
		attribute.String("transfer.sender.bank", ownBank),
		attribute.String("transfer.recipient.bank", r.DstBank),
		attribute.String("transfer.recipient.account", r.DstAccount),
		attribute.Int64("transfer.amount", r.Amount),
		attribute.String("transfer.currency", "IDR"),
		attribute.String("transfer.note", r.Note),
	}
}

// attributes adalah satu-satunya daftar atribut transaksi. OTP dan idempotency key sengaja tidak pernah ada di sini.
// Lewat kit.With daftar ini juga sampai ke service account dan notification.
// ponytail: nama dan nomor rekening dikirim utuh karena datanya fiktif; samarkan di sini sebelum memakai data nasabah asli.
func (t *transfer) attributes() []attribute.KeyValue {
	return append(requestAttributes(&transferRequest{Product: t.Product, CustomerID: t.CustomerID, Initiator: t.Initiator,
		SrcAccount: t.Src, DstBank: t.DstBank, DstAccount: t.Dst, Amount: t.Amount, Note: t.Note}),
		attribute.String("transfer.id", t.ID),
		attribute.String("transfer.sender.name", t.SrcName),
		attribute.String("transfer.recipient.name", t.DstName),
		attribute.Int64("transfer.fee", t.Fee),
		attribute.Int64("transfer.total", t.Amount+t.Fee),
		attribute.String("transfer.state", t.State),
		attribute.String("transfer.reason", t.Reason),
		attribute.Int("transfer.risk.score", int(t.Risk)),
		attribute.String("transfer.risk.reasons", t.RiskReasons),
		attribute.Int("transfer.approvals_required", int(t.Approvals)),
	)
}

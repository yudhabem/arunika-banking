package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"arunika/kit"
)

func TestSatuTransaksiSatuTrace(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithIDGenerator(idGenerator{}), sdktrace.WithSpanProcessor(rec)))
	tr := &transfer{ID: "TRX1", Product: "BIFAST", SrcName: "BUDI", Src: "1001", DstBank: "SAMUDRA", Dst: "8800", DstName: "RINA",
		Amount: 1_500_000, Fee: 2_500, State: "HOLDING", CreatedAt: time.Now().Add(-time.Minute)}

	for range 2 { // dua worker berbeda mengerjakan langkah yang berbeda
		_, span := startStep(context.Background(), tr)
		span.End()
	}
	tr.State = "COMPLETED"
	recordTransfer(tr, []transferEvent{{At: time.Now(), State: "PENDING_OTP", Title: "Permintaan dibuat"}})

	spans := rec.Ended()
	root := spans[len(spans)-1]
	if root.Parent().IsValid() || root.EndTime().Sub(root.StartTime()) < time.Minute || len(root.Events()) != 1 {
		t.Fatalf("span induk salah: %v", root)
	}
	for _, s := range spans[:2] {
		if s.SpanContext().TraceID() != root.SpanContext().TraceID() || s.Parent().SpanID() != root.SpanContext().SpanID() {
			t.Fatal("langkah saga tidak berada di bawah span induk transaksi")
		}
	}
	got := map[string]string{}
	for _, a := range root.Attributes() {
		got[string(a.Key)] = a.Value.Emit()
		if strings.Contains(strings.ToLower(string(a.Key)), "otp") {
			t.Fatal("OTP tidak boleh masuk telemetry")
		}
	}
	for k, want := range map[string]string{"transfer.sender.name": "BUDI", "transfer.sender.account": "1001", "transfer.recipient.name": "RINA",
		"transfer.recipient.bank": "SAMUDRA", "transfer.recipient.account": "8800", "transfer.channel": "BIFAST", "transfer.amount": "1500000"} {
		if got[k] != want {
			t.Errorf("%s = %q, harusnya %q", k, got[k], want)
		}
	}
}

func TestLogTransaksi(t *testing.T) {
	var out bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	tr := &transfer{ID: "TRX1", Product: "BIFAST", SrcName: "BUDI", Amount: 750_000, State: "REVERSING", Reason: "rekening ditutup", ErrCode: "BIZ_RECIPIENT_ACCOUNT_CLOSED"}
	logStep(context.Background(), tr, step{to: "REVERSED", by: "java", msg: "Jurnal balik dibukukan."})

	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	tid, _ := transferIDs("TRX1")
	for k, want := range map[string]any{"level": "WARN", "msg": "Jurnal balik: Jurnal balik dibukukan.", "transfer.state": "REVERSED",
		"transfer.previous_state": "REVERSING", "transfer.sender.name": "BUDI", "transfer.amount": 750_000.0, "transfer.reason": "rekening ditutup",
		"error.type": "BUSINESS", "error.code": "BIZ_RECIPIENT_ACCOUNT_CLOSED", "error.message": "rekening ditutup", "trace_id": tid.String()} {
		if got[k] != want {
			t.Errorf("%s = %v, harusnya %v", k, got[k], want)
		}
	}
	out.Reset()
	logRejected(context.Background(), []attribute.KeyValue{attribute.String("transfer.id", "TRX1")}, "POST /transfers/{id}/otp", kit.Fail(400, "BIZ_OTP_INVALID", "OTP salah"))
	if s := out.String(); !strings.Contains(s, `"level":"WARN"`) || !strings.Contains(s, "TRX1") {
		t.Errorf("log penolakan OTP salah isi: %s", s)
	}
}

// Gangguan sementara dicatat, tetapi tidak menjadi penyebab gagal transaksi.
func TestGangguanSementara(t *testing.T) {
	var out bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	logStep(context.Background(), &transfer{ID: "TRX1", State: "SUBMITTING"}, step{to: "AWAITING_SETTLEMENT", code: "TECH_SWITCH_TIMEOUT", msg: "Switch tidak menjawab."})
	logStep(context.Background(), &transfer{ID: "TRX1", State: "SETTLING"}, step{to: "COMPLETED", msg: "Final."})
	first, second, _ := strings.Cut(out.String(), "\n")
	if !strings.Contains(first, `"error.type":"TECHNICAL"`) || !strings.Contains(first, "WARN") || strings.Contains(second, "error.") {
		t.Errorf("log salah:\n%s", out.String())
	}
}

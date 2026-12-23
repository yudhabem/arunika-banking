// Mesin saga. Setiap langkah idempoten dan state disimpan sebelum langkah berikutnya,
// jadi proses boleh mati kapan saja dan pod lain akan melanjutkan.
//
//	PENDING_OTP → SCREENING → HOLDING → [PENDING_APPROVAL] → CAPTURING ─(ONUS)→ COMPLETED
//	                              CAPTURING → SUBMITTING ⇄ AWAITING_SETTLEMENT → SETTLING → COMPLETED
//	Kompensasi: RELEASING → REJECTED (hold dilepas) | REVERSING → REVERSED (jurnal balik)
//	Buntu:      AWAITING_SETTLEMENT → INVESTIGATION (diputuskan manusia)
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/trace"

	"arunika/kit"
)

var wib, _ = time.LoadLocation("Asia/Jakarta")

var errStale = kit.Fail(http.StatusUnprocessableEntity, "BIZ_STATUS_CHANGED", "status transaksi sudah berubah, muat ulang halaman")

const leaseTime = 30 * time.Second // harus lebih lama dari total waktu satu langkah

// workDone: judul pekerjaan yang baru selesai ketika transaksi MENINGGALKAN sebuah state.
var workDone = map[string]string{
	"": "Permintaan dibuat", "PENDING_OTP": "Verifikasi OTP", "SCREENING": "Pemeriksaan risiko", "HOLDING": "Penahanan dana",
	"PENDING_APPROVAL": "Persetujuan petugas", "CAPTURING": "Pembukuan", "SUBMITTING": "Pengiriman ke switch",
	"AWAITING_SETTLEMENT": "Pengecekan settlement", "SETTLING": "Pelunasan kliring", "INVESTIGATION": "Investigasi petugas",
	"RELEASING": "Pelepasan dana", "REVERSING": "Jurnal balik",
}

type step struct {
	from, to, by, msg string // from kosong = state saat ini
	reason            string // tersimpan sebagai penyebab gagal transaksi, bersama code
	code              string // tanpa reason = gangguan sementara, hanya dicatat di log
	delay             time.Duration
	risk              *screening
	approvals         int32
}

func event(ctx context.Context, tx pgx.Tx, id, state, svc, msg string) error {
	_, err := tx.Exec(ctx, `INSERT INTO orch.events (transfer_id, state, service, message) VALUES ($1,$2,$3,$4)`, id, state, svc, strings.TrimSpace(msg))
	return err
}

func rupiah(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	return s
}

func terminal(state string) bool {
	switch state {
	case "COMPLETED", "FAILED", "EXPIRED", "REJECTED", "REVERSED":
		return true
	}
	return false
}

func (s *server) advance(ctx context.Context, t *transfer, st step) error {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return s.advanceTx(ctx, tx, t, st) })
	if err != nil {
		return err
	}
	logStep(ctx, t, st)
	if terminal(st.to) {
		s.finishTrace(ctx, t.ID)
	}
	return nil
}

// advanceTx memindahkan state dengan compare-and-swap: bila state sudah diubah pihak lain, tidak ada yang tertulis.
func (s *server) advanceTx(ctx context.Context, tx pgx.Tx, t *transfer, st step) error {
	from := st.from
	if from == "" {
		from = t.State
	}
	var next any = st.delay
	if terminal(st.to) || st.to == "INVESTIGATION" {
		next = nil // tidak ada lagi yang perlu dikerjakan worker
	}
	tag, err := tx.Exec(ctx, `UPDATE orch.transfers SET state=$3, attempts=0, next_run_at=now()+$4::interval,
		reason=CASE WHEN $5::text='' THEN reason ELSE $5 END,
		error_code=CASE WHEN $5::text='' THEN error_code ELSE $6 END WHERE id=$1 AND state=$2`, t.ID, from, st.to, next, st.reason, st.code)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errStale
	}
	if st.risk != nil {
		if _, err := tx.Exec(ctx, `UPDATE orch.transfers SET risk_score=$2, risk_reasons=$3, approvals_required=$4 WHERE id=$1`,
			t.ID, st.risk.Score, strings.Join(st.risk.Reasons, "; "), st.approvals); err != nil {
			return err
		}
	}
	if err := event(ctx, tx, t.ID, st.to, st.by, st.msg); err != nil {
		return err
	}
	reason := st.reason
	if reason == "" {
		reason = t.Reason
	}
	switch st.to {
	case "COMPLETED":
		return notify(ctx, tx, t.ID, t.CustomerID, fmt.Sprintf("Transfer Rp%s ke %s BERHASIL. Ref %s.", rupiah(t.Amount), t.DstName, t.ID))
	case "REVERSED":
		return notify(ctx, tx, t.ID, t.CustomerID, fmt.Sprintf("Transfer %s GAGAL (%s). Rp%s sudah dikembalikan ke rekening Anda.", t.ID, reason, rupiah(t.Amount+t.Fee)))
	case "FAILED", "REJECTED", "EXPIRED":
		return notify(ctx, tx, t.ID, t.CustomerID, fmt.Sprintf("Transfer %s tidak diproses: %s. Saldo Anda tidak berkurang.", t.ID, reason))
	}
	return nil
}

// retry menjadwalkan ulang langkah yang sama dengan backoff eksponensial (maks 15 detik).
func (s *server) retry(ctx context.Context, t *transfer, svc string, cause error) error {
	kit.SpanError(trace.SpanFromContext(ctx), cause)
	code, msg := kit.Describe(cause)
	logTransfer(ctx, t, slog.LevelWarn, workDone[t.State]+": belum berhasil, dicoba ulang", kit.ErrorAttributes(code, msg), slog.Int("attempt", int(t.Attempts)+1), slog.String("handled_by", svc))
	delay := min(time.Second<<min(t.Attempts, 4), 15*time.Second)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE orch.transfers SET attempts=attempts+1, next_run_at=now()+$3::interval WHERE id=$1 AND state=$2`, t.ID, t.State, delay)
		if err != nil || tag.RowsAffected() == 0 || t.Attempts > 0 {
			return err
		}
		return event(ctx, tx, t.ID, t.State, svc, "Belum mendapat jawaban pasti, dicoba ulang otomatis.")
	})
}

func (s *server) worker(ctx context.Context) {
	for ctx.Err() == nil {
		// Klaim satu pekerjaan dengan lease; SKIP LOCKED membuat banyak worker/pod aman berjalan bersama.
		t, err := s.one(ctx, `WITH c AS MATERIALIZED (
				SELECT id AS cid FROM orch.transfers WHERE next_run_at<=now() ORDER BY next_run_at FOR UPDATE SKIP LOCKED LIMIT 1)
			UPDATE orch.transfers SET next_run_at=now()+$1::interval FROM c WHERE id=cid RETURNING `+transferCols, leaseTime)
		if err != nil {
			if kit.Status(err) != http.StatusNotFound && ctx.Err() == nil {
				slog.Error("klaim gagal", "err", err)
				time.Sleep(2 * time.Second)
			}
			// ponytail: polling 300 ms; ganti LISTEN/NOTIFY bila latensi atau beban DB jadi masalah.
			time.Sleep(300 * time.Millisecond)
			continue
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseTime-5*time.Second)
		sctx, span := startStep(sctx, t)
		if err := s.run(sctx, t); err != nil && !errors.Is(err, errStale) {
			kit.SpanError(span, err)
			code, msg := kit.Describe(err)
			logTransfer(ctx, t, slog.LevelError, workDone[t.State]+": gangguan internal, menunggu lease habis", kit.ErrorAttributes(code, msg))
		}
		span.End()
		cancel()
	}
}

// ───────────── Isi permintaan dan jawaban HTTP service lain ─────────────

type hold struct {
	TxnID   string `json:"txn_id"`
	Account string `json:"account"`
	Amount  int64  `json:"amount"`
}

type entry struct {
	Account string `json:"account"`
	Amount  int64  `json:"amount"` // kredit positif, debit negatif; total satu jurnal wajib 0
}

type journal struct {
	TxnID       string  `json:"txn_id"`
	Kind        string  `json:"kind"` // CAPTURE | SETTLE | REVERSE
	Narrative   string  `json:"narrative"`
	Entries     []entry `json:"entries"`
	CaptureHold bool    `json:"capture_hold"`
}

type screeningRequest struct {
	TxnID          string `json:"txn_id"`
	Product        string `json:"product"`
	Amount         int64  `json:"amount"`
	DstName        string `json:"dst_name"`
	AvgAmount      int64  `json:"avg_amount"`   // rata-rata 30 hari, 0 = belum ada riwayat
	RecentCount    int32  `json:"recent_count"` // transaksi dalam 10 menit terakhir
	NewBeneficiary bool   `json:"new_beneficiary"`
	Hour           int    `json:"hour"` // jam WIB
}

type screening struct {
	Score    int32    `json:"score"`
	Decision string   `json:"decision"` // ALLOW | REVIEW | DENY
	Reasons  []string `json:"reasons"`
}

type payment struct {
	TxnID   string `json:"txn_id"`
	Product string `json:"product"`
	Bank    string `json:"bank"`
	Account string `json:"account"`
	Amount  int64  `json:"amount"`
}

type paymentStatus struct {
	Status    string `json:"status"` // SETTLED | PENDING | REJECTED | UNKNOWN | NOT_FOUND
	Reference string `json:"reference"`
	Reason    string `json:"reason"`
	Code      string `json:"code"`
}

func (s *server) run(ctx context.Context, t *transfer) error {
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	switch t.State {
	case "PENDING_OTP":
		return s.advance(ctx, t, step{to: "EXPIRED", by: "go", msg: "OTP tidak dimasukkan dalam 2 menit.", reason: "OTP kedaluwarsa", code: "BIZ_OTP_EXPIRED"})

	case "SCREENING":
		return s.screen(ctx, call, t)

	case "HOLDING":
		err := s.account.Call(call, http.MethodPost, "/holds", hold{t.ID, t.Src, t.Amount + t.Fee}, &struct{}{})
		if kit.Rejected(err) {
			code, why := kit.Describe(err)
			return s.advance(ctx, t, step{to: "FAILED", by: "java", msg: "Dana tidak dapat ditahan: " + why + ".", reason: why, code: code})
		}
		if err != nil {
			return s.retry(ctx, t, "java", err)
		}
		msg := fmt.Sprintf("Dana Rp%s ditahan di rekening sumber.", rupiah(t.Amount+t.Fee))
		if t.Approvals > 0 {
			return s.advance(ctx, t, step{to: "PENDING_APPROVAL", by: "java", delay: approvalTTL, msg: fmt.Sprintf("%s Menunggu %d persetujuan petugas bank.", msg, t.Approvals)})
		}
		return s.advance(ctx, t, step{to: "CAPTURING", by: "java", msg: msg})

	case "PENDING_APPROVAL":
		return s.advance(ctx, t, step{to: "RELEASING", by: "go", msg: "Tidak ada keputusan petugas dalam 30 menit.", reason: "Persetujuan kedaluwarsa", code: "BIZ_APPROVAL_EXPIRED"})

	case "CAPTURING":
		credit := accSuspense
		if t.Product == "ONUS" {
			credit = t.Dst
		}
		err := s.post(call, t, "CAPTURE", 1, credit)
		if kit.Rejected(err) {
			code, why := kit.Describe(err)
			return s.advance(ctx, t, step{to: "RELEASING", by: "java", msg: "Jurnal ditolak: " + why + ".", reason: why, code: code})
		}
		if err != nil {
			return s.retry(ctx, t, "java", err)
		}
		if t.Product == "ONUS" {
			return s.advance(ctx, t, step{to: "COMPLETED", by: "java", msg: "Jurnal dibukukan: debit pengirim, kredit penerima."})
		}
		return s.advance(ctx, t, step{to: "SUBMITTING", by: "java", msg: "Jurnal dibukukan: debit nasabah, kredit titipan kliring dan pendapatan biaya."})

	case "SUBMITTING":
		r := &paymentStatus{}
		err := s.sw.Call(call, http.MethodPost, "/payments", payment{t.ID, t.Product, t.DstBank, t.Dst, t.Amount}, r)
		if kit.Rejected(err) {
			code, why := kit.Describe(err)
			return s.advance(ctx, t, step{to: "REVERSING", by: "dotnet", msg: "Switch menolak pesan: " + why + ".", reason: why, code: code})
		}
		if err != nil {
			// Timeout BUKAN gagal: uang mungkin sudah sampai. Tanya status dulu; jangan kirim ulang, jangan refund.
			code, _ := kit.Describe(err)
			return s.advance(ctx, t, step{to: "AWAITING_SETTLEMENT", by: "dotnet", code: code, delay: 2 * time.Second, msg: "Switch tidak menjawab. Nasib transaksi belum diketahui, status akan ditanyakan dulu."})
		}
		return s.settle(ctx, t, r)

	case "AWAITING_SETTLEMENT":
		r := &paymentStatus{}
		err := s.sw.Call(call, http.MethodGet, "/payments/"+url.PathEscape(t.ID), nil, r)
		if err != nil {
			if t.Attempts < 4 {
				return s.retry(ctx, t, "dotnet", err)
			}
			r = &paymentStatus{Status: "UNKNOWN"}
		}
		return s.settle(ctx, t, r)

	case "SETTLING":
		if err := s.post(call, t, "SETTLE", 1, ""); err != nil {
			return s.retry(ctx, t, "java", err)
		}
		return s.advance(ctx, t, step{to: "COMPLETED", by: "java", msg: "Titipan kliring dilunasi dari giro bank sentral. Transaksi final."})

	case "RELEASING":
		if err := s.account.Call(call, http.MethodPost, "/holds/"+url.PathEscape(t.ID)+"/release", nil, &struct{}{}); err != nil {
			return s.retry(ctx, t, "java", err)
		}
		return s.advance(ctx, t, step{to: "REJECTED", by: "java", msg: "Penahanan dana dilepas, saldo tersedia kembali penuh."})

	case "REVERSING":
		if err := s.post(call, t, "REVERSE", -1, accSuspense); err != nil {
			return s.retry(ctx, t, "java", err)
		}
		return s.advance(ctx, t, step{to: "REVERSED", by: "java", msg: fmt.Sprintf("Jurnal balik dibukukan, Rp%s termasuk biaya dikembalikan.", rupiah(t.Amount+t.Fee))})
	}
	return fmt.Errorf("state %s tidak punya langkah otomatis", t.State)
}

func (s *server) screen(ctx, call context.Context, t *transfer) error {
	req := &screeningRequest{TxnID: t.ID, Product: t.Product, Amount: t.Amount, DstName: t.DstName, Hour: t.CreatedAt.In(wib).Hour()}
	if err := s.db.QueryRow(ctx, `SELECT
			coalesce(avg(amount) FILTER (WHERE state='COMPLETED'),0)::bigint,
			(count(*) FILTER (WHERE created_at > now()-interval '10 minutes'))::int,
			NOT coalesce(bool_or(state='COMPLETED' AND dst_bank=$2 AND dst_account=$3), false)
		FROM orch.transfers WHERE customer_id=$1 AND id<>$4 AND created_at > now()-interval '30 days'`,
		t.CustomerID, t.DstBank, t.Dst, t.ID).Scan(&req.AvgAmount, &req.RecentCount, &req.NewBeneficiary); err != nil {
		return err
	}
	code := ""
	r := &screening{}
	if err := s.fraud.Call(call, http.MethodPost, "/screenings", req, r); err != nil {
		if t.Attempts < 3 {
			return s.retry(ctx, t, "python", err)
		}
		// Mesin fraud mati bukan alasan meloloskan transaksi: alihkan ke manusia.
		code, _ = kit.Describe(err)
		r = &screening{Decision: "REVIEW", Score: 50, Reasons: []string{"mesin fraud tidak tersedia"}}
	}
	why := strings.Join(r.Reasons, "; ")
	if r.Decision == "DENY" {
		return s.advance(ctx, t, step{to: "FAILED", by: "python", risk: r, approvals: t.Approvals, reason: "Ditolak sistem keamanan", code: "BIZ_FRAUD_DENIED",
			msg: fmt.Sprintf("Skor risiko %d, DITOLAK: %s.", r.Score, why)})
	}
	need := t.Approvals
	if r.Decision != "ALLOW" {
		need = max(need, 1)
	}
	if why == "" {
		why = "tidak ada indikator risiko"
	}
	return s.advance(ctx, t, step{to: "HOLDING", by: "python", code: code, risk: r, approvals: need, msg: fmt.Sprintf("Skor risiko %d, keputusan %s: %s.", r.Score, r.Decision, why)})
}

// settle menerjemahkan jawaban switch menjadi langkah berikutnya.
func (s *server) settle(ctx context.Context, t *transfer, r *paymentStatus) error {
	switch r.Status {
	case "SETTLED":
		return s.advance(ctx, t, step{to: "SETTLING", by: "dotnet", msg: "Bank tujuan menerima dana. Ref switch " + r.Reference + "."})
	case "REJECTED":
		return s.advance(ctx, t, step{to: "REVERSING", by: "dotnet", msg: "Bank tujuan menolak: " + r.Reason + ".", reason: r.Reason, code: cmp.Or(r.Code, "BIZ_RECIPIENT_BANK_REJECTED")})
	case "PENDING":
		if t.State == "SUBMITTING" {
			return s.advance(ctx, t, step{to: "AWAITING_SETTLEMENT", by: "dotnet", delay: 3 * time.Second, msg: "Masuk antrean batch kliring, menunggu siklus settlement. Ref switch " + r.Reference + "."})
		}
		_, err := s.db.Exec(ctx, `UPDATE orch.transfers SET next_run_at=now()+interval '3 seconds' WHERE id=$1 AND state=$2`, t.ID, t.State)
		return err
	case "NOT_FOUND":
		var submits int
		if err := s.db.QueryRow(ctx, `SELECT count(*)::int FROM orch.events WHERE transfer_id=$1 AND state='SUBMITTING'`, t.ID).Scan(&submits); err != nil {
			return err
		}
		if submits < 3 {
			return s.advance(ctx, t, step{to: "SUBMITTING", by: "dotnet", msg: "Switch memastikan pesan tidak pernah diterima, aman dikirim ulang."})
		}
	default: // UNKNOWN
		if t.Attempts < 4 {
			return s.retry(ctx, t, "dotnet", kit.Fail(http.StatusBadGateway, "TECH_SWITCH_STATUS_UNKNOWN", "status switch tidak diketahui"))
		}
	}
	return s.advance(ctx, t, step{to: "INVESTIGATION", by: "go", code: "TECH_SWITCH_STATUS_UNKNOWN", msg: "Status tetap tidak pasti. Dana ditahan di titipan kliring dan diserahkan ke petugas rekonsiliasi."})
}

// post membukukan jurnal seimbang. sign=-1 membalik jurnal CAPTURE.
func (s *server) post(ctx context.Context, t *transfer, kind string, sign int64, credit string) error {
	r := journal{TxnID: t.ID, Kind: kind, CaptureHold: kind == "CAPTURE"}
	if kind == "SETTLE" {
		r.Narrative = "Settlement " + t.Product
		r.Entries = []entry{{accSuspense, -t.Amount}, {accNostro, t.Amount}}
	} else {
		r.Narrative = strings.TrimSpace(fmt.Sprintf("Transfer %s ke %s. %s", t.Product, t.DstName, t.Note))
		if kind == "REVERSE" {
			r.Narrative = "Pengembalian dana: " + t.Reason
		}
		r.Entries = []entry{{t.Src, -sign * (t.Amount + t.Fee)}, {credit, sign * t.Amount}}
		if t.Fee > 0 {
			r.Entries = append(r.Entries, entry{accFeeIncome, sign * t.Fee})
		}
	}
	return s.account.Call(ctx, http.MethodPost, "/journals", r, &struct{}{})
}

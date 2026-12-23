// Service transfer: menerima perintah nasabah/petugas lewat HTTP dan menyimpan state saga di PostgreSQL.
// Langkah otomatisnya ada di saga.go, pengiriman notifikasi di notify.go.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"arunika/kit"
)

const (
	otpTTL       = 2 * time.Minute
	approvalTTL  = 30 * time.Minute
	otpMaxTries  = 3
	dailyLimit   = 1_000_000_000
	oneApproval  = 100_000_000 // >= ini wajib 1 persetujuan petugas
	twoApprovals = 500_000_000 // >= ini wajib 2 petugas berbeda
	ownBank      = "ARUNIKA"
	accSuspense  = "GL-2090"
	accNostro    = "GL-1010"
	accFeeIncome = "GL-4010"
	transferCols = `id, customer_id, initiator, product, src_account, dst_bank, dst_account, dst_name, amount, fee, note, state, reason, risk_score, risk_reasons, approvals_required, attempts, created_at, src_name, error_code`
)

var products = map[string]struct{ min, max, fee int64 }{
	"ONUS":   {10_000, 1_000_000_000, 0},
	"BIFAST": {10_000, 250_000_000, 2_500},
	"SKN":    {10_000, 1_000_000_000, 2_900},
	"RTGS":   {100_000_001, 1_000_000_000, 30_000},
}

// Urutan field harus sama dengan transferCols.
type transfer struct {
	ID, CustomerID, Initiator, Product, Src, DstBank, Dst, DstName string
	Amount, Fee                                                    int64
	Note, State, Reason                                            string
	Risk                                                           int32
	RiskReasons                                                    string
	Approvals, Attempts                                            int32
	CreatedAt                                                      time.Time
	SrcName, ErrCode                                               string
}

// ───────────── Isi permintaan dan jawaban service ini ─────────────

type transferRequest struct {
	CustomerID     string `json:"customer_id"`
	Initiator      string `json:"initiator"`
	IdempotencyKey string `json:"idempotency_key"`
	Product        string `json:"product"` // ONUS | BIFAST | SKN | RTGS
	SrcAccount     string `json:"src_account"`
	DstBank        string `json:"dst_bank"`
	DstAccount     string `json:"dst_account"`
	Amount         int64  `json:"amount"`
	Note           string `json:"note"`
}

// command: OTP dari nasabah, atau keputusan petugas. ID diambil dari alamatnya.
type command struct {
	ID         string `json:"-"`
	CustomerID string `json:"customer_id"`
	OTP        string `json:"otp"`
	Officer    string `json:"officer"`
	Accept     bool   `json:"accept"`
	Note       string `json:"note"`
}

type quote struct {
	DstName           string `json:"dst_name"`
	Fee               int64  `json:"fee"`
	Total             int64  `json:"total"`
	ApprovalsRequired int32  `json:"approvals_required"`
}

type transferEvent struct {
	At      time.Time `json:"at"`
	State   string    `json:"state"`
	Service string    `json:"service"`
	Message string    `json:"message"`
	Title   string    `json:"title"`
}

type transferView struct {
	ID                string          `json:"id"`
	CustomerID        string          `json:"customer_id"`
	Initiator         string          `json:"initiator"`
	Product           string          `json:"product"`
	SrcAccount        string          `json:"src_account"`
	DstBank           string          `json:"dst_bank"`
	DstAccount        string          `json:"dst_account"`
	DstName           string          `json:"dst_name"`
	Amount            int64           `json:"amount"`
	Fee               int64           `json:"fee"`
	Note              string          `json:"note"`
	State             string          `json:"state"`
	Reason            string          `json:"reason"`
	RiskScore         int32           `json:"risk_score"`
	RiskReasons       string          `json:"risk_reasons"`
	ApprovalsRequired int32           `json:"approvals_required"`
	ApprovalsGiven    int32           `json:"approvals_given"`
	CreatedAt         time.Time       `json:"created_at"`
	Events            []transferEvent `json:"events"`
}

func (t *transfer) view() *transferView {
	return &transferView{ID: t.ID, CustomerID: t.CustomerID, Initiator: t.Initiator, Product: t.Product,
		SrcAccount: t.Src, DstBank: t.DstBank, DstAccount: t.Dst, DstName: t.DstName, Amount: t.Amount,
		Fee: t.Fee, Note: t.Note, State: t.State, Reason: t.Reason, RiskScore: t.Risk,
		RiskReasons: t.RiskReasons, ApprovalsRequired: t.Approvals, CreatedAt: t.CreatedAt, Events: []transferEvent{}}
}

type account struct {
	CustomerID string `json:"customer_id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"` // CUSTOMER | INTERNAL
	Balance    int64  `json:"balance"`
	Held       int64  `json:"held"`
	Status     string `json:"status"` // ACTIVE | FROZEN
}

type server struct {
	db                               *pgxpool.Pool
	account, fraud, sw, notification *kit.Client
}

func (s *server) one(ctx context.Context, sql string, args ...any) (*transfer, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	t, err := pgx.CollectOneRow(rows, pgx.RowToAddrOfStructByPos[transfer])
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, kit.Fail(http.StatusNotFound, "BIZ_TRANSFER_NOT_FOUND", "transaksi tidak ditemukan")
	}
	return t, err
}

func (s *server) byID(ctx context.Context, id string) (*transfer, error) {
	t, err := s.one(ctx, `SELECT `+transferCols+` FROM orch.transfers WHERE id=$1`, id)
	if err == nil { // semua permintaan transaksi lewat sini, jadi span-nya selalu membawa atribut transaksi terbaru
		trace.SpanFromContext(ctx).SetAttributes(t.attributes()...)
	}
	return t, err
}

func approvalsFor(amount int64) int32 {
	switch {
	case amount >= twoApprovals:
		return 2
	case amount >= oneApproval:
		return 1
	}
	return 0
}

// quote memvalidasi permintaan dan menanyakan nama penerima. Dipakai saat inquiry
// DAN saat create, jadi nama/biaya tidak pernah dipercaya dari browser. Mengembalikan juga nama pengirim.
func (s *server) quote(ctx context.Context, r *transferRequest) (*quote, string, error) {
	q, sender, err := s.validate(ctx, r)
	if err != nil {
		return nil, "", err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("transfer.sender.name", sender), attribute.String("transfer.recipient.name", q.DstName), attribute.Int64("transfer.fee", q.Fee))
	return q, sender, nil
}

func (s *server) validate(ctx context.Context, r *transferRequest) (*quote, string, error) {
	p, ok := products[r.Product]
	if !ok {
		return nil, "", kit.Fail(http.StatusBadRequest, "BIZ_UNKNOWN_CHANNEL", "produk transfer tidak dikenal")
	}
	if (r.Product == "ONUS") != (r.DstBank == ownBank) {
		return nil, "", kit.Fail(http.StatusBadRequest, "BIZ_CHANNEL_MISMATCH", "produk tidak sesuai dengan bank tujuan")
	}
	if r.Amount < p.min || r.Amount > p.max {
		return nil, "", kit.Fail(http.StatusBadRequest, "BIZ_AMOUNT_OUT_OF_RANGE", "nominal %s harus antara Rp%s dan Rp%s", r.Product, rupiah(p.min), rupiah(p.max))
	}
	if len(r.Note) > 100 {
		return nil, "", kit.Fail(http.StatusBadRequest, "BIZ_NOTE_TOO_LONG", "berita transfer maksimal 100 karakter")
	}
	src, err := s.getAccount(ctx, r.SrcAccount)
	if err != nil {
		return nil, "", err
	}
	ctx = kit.With(ctx, attribute.String("transfer.sender.name", src.Name))
	if r.CustomerID == "" || src.CustomerID != r.CustomerID {
		return nil, "", kit.Fail(http.StatusForbidden, "BIZ_ACCOUNT_NOT_OWNED", "rekening sumber bukan milik Anda")
	}
	if src.Status != "ACTIVE" {
		return nil, "", kit.Fail(http.StatusUnprocessableEntity, "BIZ_ACCOUNT_BLOCKED", "rekening sumber diblokir")
	}
	if src.Balance-src.Held < r.Amount+p.fee {
		return nil, "", kit.Fail(http.StatusUnprocessableEntity, "BIZ_INSUFFICIENT_BALANCE", "saldo tersedia tidak cukup")
	}
	q := &quote{Fee: p.fee, Total: r.Amount + p.fee, ApprovalsRequired: approvalsFor(r.Amount)}
	if r.Product != "ONUS" {
		var n struct{ Name string }
		path := "/banks/" + url.PathEscape(r.DstBank) + "/accounts/" + url.PathEscape(r.DstAccount)
		if err := s.sw.Call(ctx, http.MethodGet, path, nil, &n); err != nil {
			return nil, "", err
		}
		q.DstName = n.Name
		return q, src.Name, nil
	}
	if r.DstAccount == r.SrcAccount {
		return nil, "", kit.Fail(http.StatusBadRequest, "BIZ_SAME_ACCOUNT", "rekening tujuan sama dengan rekening sumber")
	}
	dst, err := s.getAccount(ctx, r.DstAccount)
	if kit.Status(err) == http.StatusNotFound || (err == nil && dst.Kind != "CUSTOMER") {
		return nil, "", kit.Fail(http.StatusNotFound, "BIZ_RECIPIENT_NOT_FOUND", "rekening tujuan tidak ditemukan")
	}
	if err != nil {
		return nil, "", err
	}
	if dst.Status != "ACTIVE" {
		return nil, "", kit.Fail(http.StatusUnprocessableEntity, "BIZ_RECIPIENT_NOT_ACTIVE", "rekening tujuan tidak dapat menerima dana")
	}
	q.DstName = dst.Name
	return q, src.Name, nil
}

func (s *server) getAccount(ctx context.Context, no string) (*account, error) {
	a := &account{}
	return a, s.account.Call(ctx, http.MethodGet, "/accounts/"+url.PathEscape(no), nil, a)
}

func (s *server) inquiry(ctx context.Context, r *transferRequest) (*quote, error) {
	q, _, err := s.quote(ctx, r)
	return q, err
}

func (s *server) create(ctx context.Context, r *transferRequest) (*transferView, error) {
	if len(r.IdempotencyKey) < 16 || len(r.IdempotencyKey) > 64 {
		return nil, kit.Fail(http.StatusBadRequest, "BIZ_INVALID_IDEMPOTENCY_KEY", "Idempotency-Key wajib 16-64 karakter")
	}
	if t, err := s.replay(ctx, r); t != nil || err != nil {
		return t, err
	}
	q, sender, err := s.quote(ctx, r)
	if err != nil {
		return nil, err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return nil, err
	}
	otp := fmt.Sprintf("%06d", n)
	id := "TRX" + time.Now().In(wib).Format("060102") + rand.Text()[:10]

	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Kunci per rekening sumber agar dua transaksi paralel tidak sama-sama lolos cek limit.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, r.SrcAccount); err != nil {
			return err
		}
		var used int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(amount),0)::bigint FROM orch.transfers
			WHERE src_account=$1 AND state NOT IN ('FAILED','EXPIRED','REJECTED','REVERSED')
			AND created_at >= date_trunc('day', now(), 'Asia/Jakarta')`, r.SrcAccount).Scan(&used); err != nil {
			return err
		}
		if used+r.Amount > dailyLimit {
			return kit.Fail(http.StatusUnprocessableEntity, "BIZ_DAILY_LIMIT_EXCEEDED", "melebihi limit harian Rp%s (sisa Rp%s)", rupiah(dailyLimit), rupiah(dailyLimit-used))
		}
		// ponytail: OTP disimpan polos karena "SMS"-nya memang ditampilkan di layar demo.
		// Dengan SMS gateway sungguhan: simpan HMAC-nya dan hapus notifikasi di bawah.
		if _, err := tx.Exec(ctx, `INSERT INTO orch.transfers
			(id, customer_id, initiator, idem_key, product, src_account, dst_bank, dst_account, dst_name,
			 amount, fee, note, state, approvals_required, otp, next_run_at, src_name)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'PENDING_OTP',$13,$14, now()+$15::interval,$16)`,
			id, r.CustomerID, r.Initiator, r.IdempotencyKey, r.Product, r.SrcAccount, r.DstBank, r.DstAccount,
			q.DstName, r.Amount, q.Fee, r.Note, q.ApprovalsRequired, otp, otpTTL, sender); err != nil {
			return err
		}
		if err := event(ctx, tx, id, "PENDING_OTP", "go", "Permintaan tervalidasi, limit harian cukup. OTP dikirim ke ponsel nasabah."); err != nil {
			return err
		}
		return notify(ctx, tx, id, r.CustomerID, fmt.Sprintf("OTP %s untuk transfer Rp%s ke %s (%s). Berlaku 2 menit. JANGAN berikan kode ini kepada siapa pun.",
			otp, rupiah(r.Amount), q.DstName, r.DstAccount))
	})
	if err != nil {
		// Dua klik bersamaan dengan key yang sama: yang kalah mengembalikan transaksi pemenang.
		if t, rerr := s.replay(ctx, r); t != nil || rerr != nil {
			return t, rerr
		}
		return nil, err
	}
	if t, err := s.byID(ctx, id); err == nil {
		logTransfer(ctx, t, slog.LevelInfo, workDone[""]+": tervalidasi, menunggu OTP", nil, slog.String("handled_by", "go"))
	}
	return s.load(ctx, id)
}

// replay mengembalikan transaksi yang sudah pernah dibuat dengan idempotency key yang sama.
func (s *server) replay(ctx context.Context, r *transferRequest) (*transferView, error) {
	t, err := s.one(ctx, `SELECT `+transferCols+` FROM orch.transfers WHERE customer_id=$1 AND idem_key=$2`, r.CustomerID, r.IdempotencyKey)
	if kit.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Product != r.Product || t.Src != r.SrcAccount || t.DstBank != r.DstBank || t.Dst != r.DstAccount || t.Amount != r.Amount {
		return nil, kit.Fail(http.StatusConflict, "BIZ_IDEMPOTENCY_CONFLICT", "Idempotency-Key sudah dipakai untuk transaksi lain")
	}
	return s.load(ctx, t.ID)
}

func (s *server) verifyOTP(ctx context.Context, r *command) (*transferView, error) {
	// Percobaan dihitung secara atomik SEBELUM dibandingkan, jadi tebakan paralel tetap maksimal 3 kali.
	var otp string
	var tries int
	err := s.db.QueryRow(ctx, `UPDATE orch.transfers SET otp_attempts=otp_attempts+1
		WHERE id=$1 AND customer_id=$2 AND state='PENDING_OTP' AND next_run_at>now() AND otp_attempts<$3
		RETURNING otp, otp_attempts`, r.ID, r.CustomerID, otpMaxTries).Scan(&otp, &tries)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, kit.Fail(http.StatusUnprocessableEntity, "BIZ_OTP_NOT_VALID", "OTP tidak berlaku lagi untuk transaksi ini")
	}
	if err != nil {
		return nil, err
	}
	t, err := s.byID(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	st := step{from: "PENDING_OTP", to: "SCREENING", by: "go", msg: "OTP cocok, transaksi diautentikasi."}
	if subtle.ConstantTimeCompare([]byte(otp), []byte(r.OTP)) != 1 {
		if tries < otpMaxTries {
			return nil, kit.Fail(http.StatusBadRequest, "BIZ_OTP_INVALID", "OTP salah, sisa %d percobaan", otpMaxTries-tries)
		}
		st = step{from: "PENDING_OTP", to: "FAILED", by: "go", msg: "OTP salah 3 kali, transaksi dibatalkan.", reason: "OTP salah 3 kali", code: "BIZ_OTP_MAX_ATTEMPTS"}
	}
	if err := s.advance(ctx, t, st); err != nil {
		return nil, err
	}
	return s.load(ctx, t.ID)
}

// load mengambil transaksi beserta riwayat event-nya.
func (s *server) load(ctx context.Context, id string) (*transferView, error) {
	t, err := s.byID(ctx, id)
	if err != nil {
		return nil, err
	}
	out := t.view()
	if err := s.db.QueryRow(ctx, `SELECT count(*)::int FROM orch.approvals WHERE transfer_id=$1`, id).Scan(&out.ApprovalsGiven); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT at, state, service, message FROM orch.events WHERE transfer_id=$1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	var at time.Time
	var state, svc, msg, prev string
	_, err = pgx.ForEachRow(rows, []any{&at, &state, &svc, &msg}, func() error {
		out.Events = append(out.Events, transferEvent{At: at, State: state, Service: svc, Message: msg, Title: workDone[prev]})
		prev = state
		return nil
	})
	return out, err
}

func (s *server) get(r *http.Request) (any, error) {
	t, err := s.load(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if q := r.URL.Query(); q.Get("officer") != "true" && t.CustomerID != q.Get("customer_id") {
		return nil, kit.Fail(http.StatusNotFound, "BIZ_TRANSFER_NOT_FOUND", "transaksi tidak ditemukan")
	}
	return t, nil
}

func (s *server) list(r *http.Request) (any, error) {
	q := r.URL.Query()
	rows, err := s.db.Query(r.Context(), `SELECT `+transferCols+` FROM orch.transfers
		WHERE ($1::bool OR customer_id=$2) AND ($3::text='' OR state=$3) ORDER BY created_at DESC LIMIT 100`, q.Get("officer") == "true", q.Get("customer_id"), q.Get("state"))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*transferView, error) {
		t, err := pgx.RowToAddrOfStructByPos[transfer](row)
		if err != nil {
			return nil, err
		}
		return t.view(), nil
	})
}

// approve mencatat keputusan checker. Suara dihitung di bawah kunci baris transaksi
// supaya dua petugas yang menyetujui bersamaan tidak saling melewatkan.
func (s *server) approve(ctx context.Context, r *command) (*transferView, error) {
	if r.Officer == "" {
		return nil, kit.Fail(http.StatusBadRequest, "BIZ_OFFICER_REQUIRED", "petugas wajib diisi")
	}
	t, err := s.byID(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if t.Initiator == r.Officer {
		return nil, kit.Fail(http.StatusForbidden, "BIZ_MAKER_CHECKER_VIOLATION", "pembuat transaksi tidak boleh memutuskan transaksinya sendiri")
	}
	if !r.Accept {
		if err := s.advance(ctx, t, step{from: "PENDING_APPROVAL", to: "RELEASING", by: "php",
			msg: fmt.Sprintf("Ditolak oleh %s. %s", r.Officer, r.Note), reason: "Ditolak petugas bank", code: "BIZ_REJECTED_BY_OFFICER"}); err != nil {
			return nil, err
		}
		return s.load(ctx, t.ID)
	}
	st := step{from: "PENDING_APPROVAL", to: "PENDING_APPROVAL", by: "php"}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var need, given int32
		err := tx.QueryRow(ctx, `SELECT approvals_required FROM orch.transfers WHERE id=$1 AND state='PENDING_APPROVAL' FOR UPDATE`, t.ID).Scan(&need)
		if errors.Is(err, pgx.ErrNoRows) {
			return errStale
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO orch.approvals (transfer_id, officer, note) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, t.ID, r.Officer, r.Note)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return kit.Fail(http.StatusConflict, "BIZ_ALREADY_APPROVED", "Anda sudah menyetujui transaksi ini; butuh petugas lain")
		}
		if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM orch.approvals WHERE transfer_id=$1`, t.ID).Scan(&given); err != nil {
			return err
		}
		st.msg = fmt.Sprintf("Disetujui oleh %s (%d dari %d). %s", r.Officer, given, need, r.Note)
		if given < need {
			return event(ctx, tx, t.ID, st.to, st.by, st.msg)
		}
		st.to = "CAPTURING"
		return s.advanceTx(ctx, tx, t, st)
	})
	if err != nil {
		return nil, err
	}
	logStep(ctx, t, st)
	return s.load(ctx, t.ID)
}

// resolve: keputusan manual saat status di switch tetap tidak diketahui.
func (s *server) resolve(ctx context.Context, r *command) (*transferView, error) {
	if r.Officer == "" {
		return nil, kit.Fail(http.StatusBadRequest, "BIZ_OFFICER_REQUIRED", "petugas wajib diisi")
	}
	t, err := s.byID(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	st := step{from: "INVESTIGATION", to: "REVERSING", by: "php", reason: "Dibatalkan setelah investigasi", code: "TECH_SWITCH_STATUS_UNKNOWN",
		msg: fmt.Sprintf("%s memutuskan dana dikembalikan. %s", r.Officer, r.Note)}
	if r.Accept {
		st = step{from: "INVESTIGATION", to: "SETTLING", by: "php", msg: fmt.Sprintf("%s memastikan dana sudah diterima bank tujuan. %s", r.Officer, r.Note)}
	}
	if err := s.advance(ctx, t, st); err != nil {
		return nil, err
	}
	return s.load(ctx, t.ID)
}

// handle memasang alamat yang mengubah atau memeriksa transaksi: selalu dilacak, dan setiap penolakan dicatat.
// about mengembalikan atribut yang sudah diketahui sebelum permintaannya dikerjakan.
func handle[T, R any](mux *http.ServeMux, pattern string, about func(*http.Request, *T) []attribute.KeyValue, h func(context.Context, *T) (*R, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		in := new(T)
		err := kit.Decode(r, in)
		attrs := about(r, in)
		ctx, span := kit.StartServer(r, pattern, attrs...)
		defer span.End()
		ctx, cancel := context.WithTimeout(ctx, 7*time.Second) // BFF dan back office menunggu 8 detik
		defer cancel()
		var out *R
		if err == nil {
			out, err = h(ctx, in)
		}
		if err != nil {
			logRejected(ctx, attrs, pattern, err)
		}
		kit.Reply(w, span, out, err)
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopTelemetry, err := kit.Setup(ctx, "arunika-transfer", sdktrace.WithIDGenerator(idGenerator{}))
	if err != nil {
		panic(err)
	}
	db, err := kit.OpenDB(ctx, `ALTER TABLE orch.transfers ADD COLUMN IF NOT EXISTS src_name text NOT NULL DEFAULT '', ADD COLUMN IF NOT EXISTS error_code text NOT NULL DEFAULT '';
		ALTER TABLE orch.notifications ADD COLUMN IF NOT EXISTS transfer_id text NOT NULL DEFAULT ''`)
	if err != nil {
		panic(err)
	}
	s := &server{db: db, account: kit.NewClient("ACCOUNT", os.Getenv("ACCOUNT_URL")), fraud: kit.NewClient("FRAUD", os.Getenv("FRAUD_URL")),
		sw: kit.NewClient("SWITCH", os.Getenv("SWITCH_URL")), notification: kit.NewClient("NOTIFICATION", os.Getenv("NOTIFICATION_URL"))}

	mux := http.NewServeMux()
	request := func(_ *http.Request, in *transferRequest) []attribute.KeyValue { return requestAttributes(in) }
	existing := func(r *http.Request, in *command) []attribute.KeyValue {
		in.ID = r.PathValue("id")
		if t, err := s.byID(r.Context(), in.ID); err == nil {
			return t.attributes()
		}
		return []attribute.KeyValue{attribute.String("transfer.id", in.ID)}
	}
	handle(mux, "POST /transfers/inquiry", request, s.inquiry)
	handle(mux, "POST /transfers", request, s.create)
	handle(mux, "POST /transfers/{id}/otp", existing, s.verifyOTP)
	handle(mux, "POST /transfers/{id}/approval", existing, s.approve)
	handle(mux, "POST /transfers/{id}/resolution", existing, s.resolve)
	kit.Handle(mux, "GET /transfers", false, s.list)
	kit.Handle(mux, "GET /transfers/{id}", false, s.get)

	for range 4 {
		go s.worker(ctx)
	}
	go s.courier(ctx)
	if err := kit.Serve(ctx, ":8080", mux); err != nil {
		panic(err)
	}
	flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopTelemetry(flush) // kirim span dan log yang masih di antrean
}

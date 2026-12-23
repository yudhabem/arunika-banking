-- Satu instance PostgreSQL, satu skema per service. Tidak ada service yang membaca skema milik service lain.
-- ponytail: satu user DB untuk semua skema; pisahkan user/instance per service sebelum dipakai selain demo.
CREATE SCHEMA ledger;
CREATE SCHEMA orch;
CREATE SCHEMA switch;

-- ═════ ledger (Java) ═════
CREATE TABLE ledger.accounts (
  no          text PRIMARY KEY,
  customer_id text NOT NULL DEFAULT '',
  name        text NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('CUSTOMER','INTERNAL')),
  balance     bigint NOT NULL DEFAULT 0,           -- kredit positif
  held        bigint NOT NULL DEFAULT 0 CHECK (held >= 0),
  status      text NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','FROZEN')),
  CHECK (kind = 'INTERNAL' OR balance >= held)     -- nasabah tidak pernah overdraft, apa pun bug di atasnya
);
CREATE TABLE ledger.holds (
  txn_id     text PRIMARY KEY,
  account    text NOT NULL REFERENCES ledger.accounts,
  amount     bigint NOT NULL CHECK (amount > 0),
  status     text NOT NULL CHECK (status IN ('ACTIVE','CAPTURED','RELEASED')),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE ledger.journals (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  txn_id     text NOT NULL,
  kind       text NOT NULL,
  narrative  text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (txn_id, kind)                            -- kunci idempotensi posting
);
CREATE TABLE ledger.entries (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  journal_id    bigint NOT NULL REFERENCES ledger.journals,
  account       text NOT NULL REFERENCES ledger.accounts,
  amount        bigint NOT NULL CHECK (amount <> 0),
  balance_after bigint NOT NULL
);
CREATE INDEX ON ledger.entries (account, id DESC);
CREATE INDEX ON ledger.entries (journal_id);

INSERT INTO ledger.accounts (no, customer_id, name, kind, balance, status) VALUES
  ('GL-1010', '',     'Giro pada Bank Sentral',     'INTERNAL', -2835000000, 'ACTIVE'),
  ('GL-2090', '',     'Titipan Kliring Keluar',     'INTERNAL',           0, 'ACTIVE'),
  ('GL-4010', '',     'Pendapatan Biaya Transfer',  'INTERNAL',           0, 'ACTIVE'),
  ('1001000011', 'C001', 'BUDI SANTOSO (GIRO)',     'CUSTOMER',  2500000000, 'ACTIVE'),
  ('1001000029', 'C001', 'BUDI SANTOSO (TABUNGAN)', 'CUSTOMER',    75000000, 'ACTIVE'),
  ('1002000018', 'C002', 'SITI RAHAYU',             'CUSTOMER',   250000000, 'ACTIVE'),
  ('1003000015', 'C003', 'JOKO PRASETYO',           'CUSTOMER',    10000000, 'FROZEN');
INSERT INTO ledger.journals (txn_id, kind, narrative) VALUES ('OPENING', 'OPENING', 'Saldo awal');
INSERT INTO ledger.entries (journal_id, account, amount, balance_after)
  SELECT j.id, a.no, a.balance, a.balance FROM ledger.accounts a, ledger.journals j WHERE a.balance <> 0;

-- ═════ transfer (Go) ═════
CREATE TABLE orch.transfers (
  id                 text PRIMARY KEY,
  customer_id        text NOT NULL,
  initiator          text NOT NULL,
  idem_key           text NOT NULL,
  product            text NOT NULL,
  src_account        text NOT NULL,
  dst_bank           text NOT NULL,
  dst_account        text NOT NULL,
  dst_name           text NOT NULL,
  amount             bigint NOT NULL CHECK (amount > 0),
  fee                bigint NOT NULL CHECK (fee >= 0),
  note               text NOT NULL,
  state              text NOT NULL,
  reason             text NOT NULL DEFAULT '',
  risk_score         int  NOT NULL DEFAULT 0,
  risk_reasons       text NOT NULL DEFAULT '',
  approvals_required int  NOT NULL DEFAULT 0,
  otp                text NOT NULL,
  otp_attempts       int  NOT NULL DEFAULT 0,
  attempts           int  NOT NULL DEFAULT 0,
  next_run_at        timestamptz,                  -- NULL = tidak ada yang perlu dikerjakan worker
  created_at         timestamptz NOT NULL DEFAULT now(),
  src_name           text NOT NULL DEFAULT '',
  error_code         text NOT NULL DEFAULT '',     -- penyebab gagal: BIZ_... atau TECH_...
  UNIQUE (customer_id, idem_key)
);
CREATE INDEX ON orch.transfers (next_run_at) WHERE next_run_at IS NOT NULL;
CREATE INDEX ON orch.transfers (src_account, created_at);
CREATE TABLE orch.events (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  transfer_id text NOT NULL REFERENCES orch.transfers,
  state       text NOT NULL,
  service     text NOT NULL,
  message     text NOT NULL,
  at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON orch.events (transfer_id, id);
CREATE TABLE orch.approvals (
  transfer_id text NOT NULL REFERENCES orch.transfers,
  officer     text NOT NULL,
  note        text NOT NULL,
  at          timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (transfer_id, officer)               -- satu petugas = satu suara
);
-- Antrean pesan ke service notification (Go): dihapus setelah terkirim. Penyimpanannya, skema notification, dibuat service itu sendiri.
CREATE TABLE orch.notifications (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  customer_id text NOT NULL,
  text        text NOT NULL,
  at          timestamptz NOT NULL DEFAULT now(),
  transfer_id text NOT NULL DEFAULT ''
);

-- ═════ switch antarbank (.NET) ═════
CREATE TABLE switch.messages (
  txn_id     text PRIMARY KEY,
  product    text NOT NULL,
  bank       text NOT NULL,
  account    text NOT NULL,
  amount     bigint NOT NULL,
  status     text NOT NULL,                        -- SETTLED | REJECTED | STUCK | LOST
  reference  text NOT NULL,
  reason     text NOT NULL DEFAULT '',
  settle_at  timestamptz NOT NULL
);

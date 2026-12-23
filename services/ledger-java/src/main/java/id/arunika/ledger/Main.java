package id.arunika.ledger;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.PropertyNamingStrategies;
import com.fasterxml.jackson.databind.json.JsonMapper;
import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import com.zaxxer.hikari.HikariConfig;
import com.zaxxer.hikari.HikariDataSource;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.sql.*;
import java.util.*;
import java.util.concurrent.Executors;

/**
 * Core ledger double-entry lewat HTTP/JSON. Saldo hanya berubah lewat jurnal yang totalnya nol, di dalam satu
 * transaksi database, dengan baris rekening terkunci berurutan (bebas deadlock).
 */
public final class Main {
  record Account(String no, String customerId, String name, String kind, long balance, long held, String status) { }
  record HoldRequest(String txnId, String account, long amount) { }
  record HoldReply(String status) { }
  record Entry(String account, long amount) { } // kredit positif, debit negatif
  record PostRequest(String txnId, String kind, String narrative, List<Entry> entries, boolean captureHold) { }
  record Journal(long id, String txnId, String kind, String narrative, String at, List<Entry> entries) { }
  record StatementLine(String at, String txnId, String narrative, long amount, long balanceAfter) { }

  /** Penolakan bisnis: status HTTP dan kode tetap yang dibaca pemanggil. */
  private static final class Deny extends RuntimeException {
    final int status;
    final String code;
    Deny(int status, String code, String msg) { super(msg, null, false, false); this.status = status; this.code = code; }
  }

  private static final ObjectMapper JSON = JsonMapper.builder().propertyNamingStrategy(PropertyNamingStrategies.SNAKE_CASE).build();
  private final HikariDataSource db;

  private Main(HikariDataSource db) { this.db = db; }

  private interface Work<T> { T run(Connection c) throws SQLException; }

  /** Menjalankan satu permintaan dalam satu transaksi DB: commit bila sukses, rollback bila ada exception apa pun. */
  private <T> T tx(Work<T> work) throws SQLException {
    try (Connection c = db.getConnection()) {
      try {
        T result = work.run(c);
        c.commit();
        return result;
      } catch (Throwable e) {
        c.rollback();
        throw e;
      }
    }
  }

  private static <T> T body(HttpExchange x, Class<T> type) throws IOException {
    try {
      T v = JSON.readValue(x.getRequestBody().readNBytes(64 << 10), type);
      if (v != null) return v;
    } catch (com.fasterxml.jackson.core.JacksonException e) { /* dijawab di bawah */ }
    throw new Deny(400, "BIZ_INVALID_REQUEST", "isi permintaan tidak valid");
  }

  private static Map<String, String> query(HttpExchange x) {
    var out = new HashMap<String, String>();
    String q = x.getRequestURI().getRawQuery();
    if (q != null) for (String kv : q.split("&")) {
      String[] p = kv.split("=", 2);
      if (p.length == 2) out.put(p[0], URLDecoder.decode(p[1], StandardCharsets.UTF_8));
    }
    return out;
  }

  private Object route(HttpExchange x) throws IOException, SQLException {
    String[] p = x.getRequestURI().getPath().split("/"); // p[0] selalu kosong
    var q = query(x);
    switch (x.getRequestMethod() + " " + (p.length > 1 ? p[1] : "") + "/" + p.length + (p.length == 4 ? "/" + p[3] : "")) {
      case "GET accounts/2": return listAccounts(q.getOrDefault("customer_id", ""));
      case "GET accounts/3": return tx(c -> load(c, p[2], false));
      case "GET accounts/4/statement": return statement(p[2]);
      case "POST holds/2": return placeHold(body(x, HoldRequest.class));
      case "POST holds/4/release": return releaseHold(p[2]);
      case "POST journals/2": return post(body(x, PostRequest.class));
      case "GET journals/2": return tx(c -> journals(c, q.getOrDefault("txn_id", ""), q.getOrDefault("kind", ""), q.getOrDefault("date", "")));
      default: throw new Deny(404, "TECH_LEDGER_NO_ROUTE", "alamat tidak dikenal");
    }
  }

  private void handle(HttpExchange x) throws IOException {
    int status = 200;
    Object out;
    try {
      out = route(x);
    } catch (Deny e) {
      status = e.status;
      out = Map.of("error", Map.of("code", e.code, "message", e.getMessage()));
    } catch (Exception e) {
      System.err.println("ledger error: " + e);
      status = 503; // pemanggil boleh mengulang; semua operasi tulis di sini idempoten
      out = Map.of("error", Map.of("code", "TECH_LEDGER_UNAVAILABLE", "message", "ledger sedang terganggu"));
    }
    byte[] b = JSON.writeValueAsBytes(out);
    x.getResponseHeaders().set("Content-Type", "application/json");
    x.sendResponseHeaders(status, b.length);
    try (var o = x.getResponseBody()) { o.write(b); }
  }

  private static PreparedStatement prep(Connection c, String sql, Object... args) throws SQLException {
    PreparedStatement p = c.prepareStatement(sql);
    for (int i = 0; i < args.length; i++) p.setObject(i + 1, args[i]);
    return p;
  }

  private static boolean blank(String s) { return s == null || s.isBlank(); }

  private static void exec(Connection c, String sql, Object... args) throws SQLException {
    try (var p = prep(c, sql, args)) { p.executeUpdate(); }
  }

  private static Account account(ResultSet r) throws SQLException {
    return new Account(r.getString("no"), r.getString("customer_id"), r.getString("name"), r.getString("kind"), r.getLong("balance"), r.getLong("held"), r.getString("status"));
  }

  private static Account load(Connection c, String no, boolean lock) throws SQLException {
    try (var p = prep(c, "SELECT * FROM ledger.accounts WHERE no=?" + (lock ? " FOR UPDATE" : ""), no); var r = p.executeQuery()) {
      if (!r.next()) throw new Deny(404, "BIZ_ACCOUNT_NOT_FOUND", "rekening tidak ditemukan");
      return account(r);
    }
  }

  private record Hold(String account, long amount, String status) { }

  private static Hold hold(Connection c, String txn) throws SQLException {
    try (var p = prep(c, "SELECT account, amount, status FROM ledger.holds WHERE txn_id=?", txn); var r = p.executeQuery()) {
      return r.next() ? new Hold(r.getString(1), r.getLong(2), r.getString(3)) : null;
    }
  }

  /** Mengakhiri hold tepat sekali. Rekening pemiliknya dikunci dulu, jadi status hold tidak bisa berubah di tengah jalan. */
  private static void endHold(Connection c, String txn, String to) throws SQLException {
    Hold h = hold(c, txn);
    if (h == null) throw new Deny(422, "TECH_LEDGER_HOLD_NOT_FOUND", "hold tidak ditemukan");
    load(c, h.account(), true);
    h = hold(c, txn);
    if (h.status().equals(to)) return;
    if (!h.status().equals("ACTIVE")) throw new Deny(422, "TECH_LEDGER_HOLD_NOT_ACTIVE", "hold tidak aktif");
    exec(c, "UPDATE ledger.holds SET status=? WHERE txn_id=?", to, txn);
    exec(c, "UPDATE ledger.accounts SET held=held-? WHERE no=?", h.amount(), h.account());
  }

  /** customer kosong = semua rekening, untuk neraca back office. */
  private List<Account> listAccounts(String customer) throws SQLException {
    return tx(c -> {
      var list = new ArrayList<Account>();
      try (var p = prep(c, "SELECT * FROM ledger.accounts WHERE ?='' OR customer_id=? ORDER BY no", customer, customer);
           var r = p.executeQuery()) {
        while (r.next()) list.add(account(r));
      }
      return list;
    });
  }

  private HoldReply placeHold(HoldRequest q) throws SQLException {
    return tx(c -> {
      if (q.amount() <= 0 || blank(q.txnId()) || blank(q.account())) throw new Deny(400, "TECH_LEDGER_INVALID_HOLD", "hold tidak valid");
      Account a = load(c, q.account(), true);
      Hold old = hold(c, q.txnId());
      if (old != null) return new HoldReply(old.status());
      if (!a.status().equals("ACTIVE")) throw new Deny(422, "BIZ_ACCOUNT_BLOCKED", "rekening sumber diblokir");
      if (a.balance() - a.held() < q.amount()) throw new Deny(422, "BIZ_INSUFFICIENT_BALANCE", "saldo tersedia tidak cukup");
      exec(c, "INSERT INTO ledger.holds (txn_id, account, amount, status) VALUES (?,?,?,'ACTIVE')", q.txnId(), q.account(), q.amount());
      exec(c, "UPDATE ledger.accounts SET held=held+? WHERE no=?", q.amount(), q.account());
      return new HoldReply("ACTIVE");
    });
  }

  private HoldReply releaseHold(String txn) throws SQLException {
    return tx(c -> {
      endHold(c, txn, "RELEASED");
      return new HoldReply("RELEASED");
    });
  }

  private Journal post(PostRequest q) throws SQLException {
    if (blank(q.txnId()) || blank(q.kind()) || q.narrative() == null || q.entries() == null) throw new Deny(400, "TECH_LEDGER_INVALID_JOURNAL", "jurnal tidak lengkap");
    return tx(c -> {
      long sum = 0;
      var delta = new TreeMap<String, Long>(); // TreeMap: kunci rekening selalu diambil terurut
      for (Entry e : q.entries()) {
        if (blank(e.account()) || e.amount() == 0 || delta.put(e.account(), e.amount()) != null) throw new Deny(400, "TECH_LEDGER_INVALID_JOURNAL", "baris jurnal tidak valid");
        sum = Math.addExact(sum, e.amount());
      }
      if (sum != 0 || delta.size() < 2) throw new Deny(400, "TECH_LEDGER_INVALID_JOURNAL", "jurnal tidak seimbang");

      var acc = new ArrayList<Account>();
      for (String no : delta.keySet()) acc.add(load(c, no, true));

      long id;
      try (var p = prep(c, "INSERT INTO ledger.journals (txn_id, kind, narrative) VALUES (?,?,?) ON CONFLICT DO NOTHING RETURNING id", q.txnId(), q.kind(), q.narrative());
           var r = p.executeQuery()) {
        if (!r.next()) return journals(c, q.txnId(), q.kind(), "").getFirst(); // sudah pernah dibukukan
        id = r.getLong(1);
      }
      if (q.captureHold()) endHold(c, q.txnId(), "CAPTURED");
      for (Account a : acc) {
        long d = delta.get(a.no());
        // Jurnal balik selalu boleh masuk: uang nasabah tidak boleh tersangkut karena rekeningnya diblokir belakangan.
        if (!a.status().equals("ACTIVE") && !q.kind().equals("REVERSE")) throw new Deny(422, "BIZ_ACCOUNT_BLOCKED", "rekening " + a.no() + " diblokir");
        exec(c, "UPDATE ledger.accounts SET balance=balance+? WHERE no=?", d, a.no());
        exec(c, "INSERT INTO ledger.entries (journal_id, account, amount, balance_after) VALUES (?,?,?,?)", id, a.no(), d, a.balance() + d);
      }
      return journals(c, q.txnId(), q.kind(), "").getFirst();
    });
  }

  private static List<Journal> journals(Connection c, String txn, String kind, String date) throws SQLException {
    var byId = new LinkedHashMap<Long, Journal>();
    try (var p = prep(c, """
        SELECT j.id, j.txn_id, j.kind, j.narrative, j.created_at, e.account, e.amount
        FROM ledger.journals j JOIN ledger.entries e ON e.journal_id=j.id
        WHERE (?='' OR j.txn_id=?) AND (?='' OR j.kind=?) AND (?='' OR (j.created_at AT TIME ZONE 'Asia/Jakarta')::date::text=?)
        ORDER BY j.id, e.id""", txn, txn, kind, kind, date, date); var r = p.executeQuery()) {
      while (r.next()) {
        long id = r.getLong(1);
        if (!byId.containsKey(id)) byId.put(id, new Journal(id, r.getString(2), r.getString(3), r.getString(4), r.getTimestamp(5).toInstant().toString(), new ArrayList<>()));
        byId.get(id).entries().add(new Entry(r.getString(6), r.getLong(7)));
      }
    }
    return new ArrayList<>(byId.values());
  }

  private List<StatementLine> statement(String no) throws SQLException {
    return tx(c -> {
      var list = new ArrayList<StatementLine>();
      try (var p = prep(c, """
          SELECT j.created_at, j.txn_id, j.narrative, e.amount, e.balance_after
          FROM ledger.entries e JOIN ledger.journals j ON j.id=e.journal_id
          WHERE e.account=? ORDER BY e.id DESC LIMIT 100""", no); var r = p.executeQuery()) {
        while (r.next()) list.add(new StatementLine(r.getTimestamp(1).toInstant().toString(), r.getString(2), r.getString(3), r.getLong(4), r.getLong(5)));
      }
      return list;
    });
  }

  public static void main(String[] args) throws Exception {
    var env = System.getenv();
    var cfg = new HikariConfig();
    cfg.setJdbcUrl("jdbc:postgresql://" + env.get("PGHOST") + "/" + env.get("PGDATABASE"));
    cfg.setUsername(env.get("PGUSER"));
    cfg.setPassword(env.get("PGPASSWORD"));
    cfg.setAutoCommit(false);
    cfg.setConnectionTimeout(2500);
    cfg.setInitializationFailTimeout(60_000); // tunggu database saat pertama kali start

    System.setProperty("sun.net.httpserver.nodelay", "true"); // tanpa ini tiap jawaban bisa tertahan ~40 ms
    var ledger = new Main(new HikariDataSource(cfg));
    var server = HttpServer.create(new InetSocketAddress(8080), 0);
    server.setExecutor(Executors.newVirtualThreadPerTaskExecutor());
    server.createContext("/", ledger::handle);
    server.createContext("/healthz", x -> { x.sendResponseHeaders(200, -1); x.close(); });
    server.start();
    Runtime.getRuntime().addShutdownHook(new Thread(() -> server.stop(8)));
    System.out.println("ledger siap di :8080");
  }
}

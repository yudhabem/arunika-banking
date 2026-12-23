// Simulator switch antarbank (BI-FAST, SKN, RTGS) beserta bank-bank di seberangnya, lewat HTTP/JSON.
// Perilaku ditentukan dua digit terakhir rekening tujuan agar setiap skenario bisa diulang persis.
using System.Text.Json;
using Npgsql;

var b = WebApplication.CreateBuilder(args);
b.WebHost.ConfigureKestrel(o => o.ListenAnyIP(8080));
b.Services.ConfigureHttpJsonOptions(o => o.SerializerOptions.PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower);
string Env(string k) => Environment.GetEnvironmentVariable(k) ?? throw new InvalidOperationException($"{k} wajib diisi");
b.Services.AddSingleton(NpgsqlDataSource.Create(new NpgsqlConnectionStringBuilder {
    Host = Env("PGHOST"), Database = Env("PGDATABASE"), Username = Env("PGUSER"), Password = Env("PGPASSWORD") }));
b.Services.AddSingleton<SwitchService>();
var app = b.Build();
app.Use(async (ctx, next) =>
{
    try { await next(ctx); }
    catch (Deny e) // penolakan bisnis: status HTTP dan kode tetap yang dibaca pemanggil
    {
        ctx.Response.StatusCode = e.Status;
        await ctx.Response.WriteAsJsonAsync(new { error = new { code = e.Code, message = e.Message } });
    }
});
app.MapGet("/healthz", () => "ok");
app.MapGet("/banks/{bank}/accounts/{account}", (string bank, string account, SwitchService s) => s.ResolveName(bank, account));
app.MapPost("/payments", (Payment q, SwitchService s, CancellationToken stop) => s.Submit(q, stop));
app.MapGet("/payments/{txn}", (string txn, SwitchService s) => s.Load(txn));
app.MapGet("/settlements", (string date, SwitchService s) => s.ListSettlements(date));
app.Run();

public record Payment(string TxnId, string Product, string Bank, string Account, long Amount);
public record PaymentStatus(string Status, string Reference = "", string Reason = "", string Code = "");
public record Recipient(string Name);
public record Settlement(string TxnId, string Product, string Bank, long Amount, string Reference, DateTime At);
public class Deny(int status, string code, string message) : Exception(message) { public int Status => status; public string Code => code; }

public class SwitchService(NpgsqlDataSource db, ILogger<SwitchService> log)
{
    static readonly HashSet<string> Banks = ["SAMUDRA", "MERAPI", "BORNEO"];
    static readonly string[] Names = ["RINA WIJAYA", "AGUS SETIAWAN", "DEWI LESTARI", "PT MAJU BERSAMA", "HENDRA GUNAWAN", "CV TANI MAKMUR", "NURUL HIDAYAH"];

    static string Suffix(string account) => account[^2..];

    static void Validate(string bank, string account)
    {
        if (!Banks.Contains(bank)) throw new Deny(400, "BIZ_UNKNOWN_BANK", "bank tujuan tidak dikenal");
        if (account.Length is < 8 or > 16 || !account.All(char.IsAsciiDigit))
            throw new Deny(400, "BIZ_INVALID_ACCOUNT_NUMBER", "nomor rekening tujuan harus 8-16 digit");
    }

    public Recipient ResolveName(string bank, string account)
    {
        Validate(bank, account);
        return new(Suffix(account) switch
        {
            "00" => throw new Deny(404, "BIZ_RECIPIENT_NOT_FOUND", "rekening tujuan tidak ditemukan di bank tujuan"),
            "66" => "VIKTOR SANKSIONOV",
            "67" => "VICTOR SANKSIONOF",
            _ => Names[account.Sum(c => c - '0') % Names.Length],
        });
    }

    public async Task<PaymentStatus> Submit(Payment q, CancellationToken stop)
    {
        Validate(q.Bank, q.Account);
        var (status, reason) = Suffix(q.Account) switch
        {
            "13" => ("REJECTED", "rekening penerima sudah ditutup"),
            "97" => ("STUCK", ""),   // diproses, tetapi status tidak pernah bisa ditanyakan
            "98" => ("LOST", ""),    // pesan pertama hilang di jalan
            _ => ("SETTLED", ""),
        };
        // SKN diselesaikan per batch: jatuh di kelipatan 20 detik berikutnya. Produk lain langsung final.
        var settleAt = DateTimeOffset.UtcNow;
        if (q.Product == "SKN") settleAt = DateTimeOffset.FromUnixTimeSeconds((settleAt.ToUnixTimeSeconds() / 20 + 1) * 20);

        // CancellationToken.None: bila klien timeout, pencatatan di sisi switch tetap jalan, seperti di dunia nyata.
        await using var cmd = db.CreateCommand("""
            INSERT INTO switch.messages (txn_id, product, bank, account, amount, status, reference, reason, settle_at)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
            ON CONFLICT (txn_id) DO UPDATE SET status = CASE WHEN switch.messages.status='LOST' THEN 'SETTLED' ELSE switch.messages.status END
            RETURNING (xmax = 0)
            """);
        foreach (var v in new object[] { q.TxnId, q.Product, q.Bank, q.Account, q.Amount, status, "SW" + Guid.NewGuid().ToString("N")[..12].ToUpperInvariant(), reason, settleAt })
            cmd.Parameters.Add(new() { Value = v });
        var first = (bool)(await cmd.ExecuteScalarAsync(CancellationToken.None))!;
        log.LogInformation("submit {Txn} {Product} {Status} first={First}", q.TxnId, q.Product, status, first);

        if (first && Suffix(q.Account) is ("97" or "98" or "99"))
            await Task.Delay(TimeSpan.FromSeconds(10), stop); // sengaja melewati timeout orkestrator
        return await Load(q.TxnId);
    }

    public async Task<PaymentStatus> Load(string txn)
    {
        await using var cmd = db.CreateCommand("SELECT status, reference, reason, settle_at > now() FROM switch.messages WHERE txn_id=$1");
        cmd.Parameters.Add(new() { Value = txn });
        await using var r = await cmd.ExecuteReaderAsync();
        if (!await r.ReadAsync()) return new("NOT_FOUND");
        var status = r.GetString(0) switch
        {
            "LOST" => "NOT_FOUND",
            "STUCK" => "UNKNOWN",
            _ when r.GetBoolean(3) => "PENDING",
            var s => s,
        };
        var reason = r.GetString(2);
        return new(status, r.GetString(1), reason, reason == "" ? "" : "BIZ_RECIPIENT_ACCOUNT_CLOSED"); // satu-satunya alasan penolakan di simulator ini
    }

    // Laporan settlement harian dari bank sentral: termasuk yang STUCK, karena uangnya memang sudah bergerak.
    public async Task<List<Settlement>> ListSettlements(string date)
    {
        await using var cmd = db.CreateCommand("""
            SELECT txn_id, product, bank, amount, reference, settle_at FROM switch.messages
            WHERE status IN ('SETTLED','STUCK') AND settle_at <= now()
              AND (settle_at AT TIME ZONE 'Asia/Jakarta')::date::text = $1 ORDER BY settle_at
            """);
        cmd.Parameters.Add(new() { Value = date });
        await using var r = await cmd.ExecuteReaderAsync();
        var list = new List<Settlement>();
        while (await r.ReadAsync())
            list.Add(new(r.GetString(0), r.GetString(1), r.GetString(2), r.GetInt64(3), r.GetString(4), r.GetDateTime(5)));
        return list;
    }
}

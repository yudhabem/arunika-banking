package kit

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Dipertahankan di OpenTelemetry 1.47: versi tertinggi yang dibaca OneAgent (sensor "OpenTelemetry (Go)").
var tracer = otel.Tracer("arunika")

// logWriter menulis ke stdout dan, bila path diisi, juga ke file yang dibaca collector di mesin host.
// Ukurannya dibatasi sekitar 550 MB supaya disk host tidak penuh.
func logWriter(path string) (io.Writer, error) {
	if path == "" {
		return os.Stdout, nil
	}
	file := &lumberjack.Logger{Filename: path, MaxSize: 50, MaxBackups: 10}
	_, err := file.Write(nil) // langsung buka, supaya salah izin ketahuan saat start
	return io.MultiWriter(os.Stdout, file), err
}

// Setup memasang trace dan log. Log selalu ditulis sebagai JSON ke stdout (dan LOG_FILE); bila
// OTEL_EXPORTER_OTLP_LOGS_ENDPOINT diisi, log yang sama juga dikirim lewat OTLP (mis. ke Bindplane).
// Endpoint log sengaja terpisah: Jaeger hanya menerima trace. Tanpa endpoint trace, semua span no-op.
func Setup(ctx context.Context, service string, opts ...sdktrace.TracerProviderOption) (shutdown func(context.Context), err error) {
	out, fileErr := logWriter(os.Getenv("LOG_FILE"))
	stdout := slog.NewJSONHandler(out, nil).WithAttrs([]slog.Attr{slog.String("service.name", service)})
	slog.SetDefault(slog.New(stdout))
	if fileErr != nil {
		slog.Error("LOG_FILE tidak bisa ditulis, log hanya ke stdout", "error", fileErr.Error())
	}
	// Langsung ke stdout: lewat logger biasa, kegagalan kirim log akan menghasilkan log baru yang juga gagal dikirim.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { slog.New(stdout).Warn("telemetry gagal dikirim", "error", err.Error()) }))
	stop := []func(context.Context) error{}
	shutdown = func(ctx context.Context) {
		for _, f := range stop {
			_ = f(ctx)
		}
	}
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", service)),
		resource.WithHost(), resource.WithTelemetrySDK(), resource.WithFromEnv())
	if err != nil {
		return nil, err
	}
	// Endpoint, header, dan TLS dibaca eksportir dari variabel OTEL_* standar.
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		tp := sdktrace.NewTracerProvider(append(opts, sdktrace.WithBatcher(exp), sdktrace.WithResource(res))...)
		otel.SetTracerProvider(tp)
		stop = append(stop, tp.Shutdown)
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "" {
		exp, err := otlploghttp.New(ctx)
		if err != nil {
			return nil, err
		}
		lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)), sdklog.WithResource(res))
		slog.SetDefault(slog.New(slog.NewMultiHandler(stdout, otelslog.NewHandler("arunika", otelslog.WithLoggerProvider(lp)))))
		stop = append(stop, lp.Shutdown)
	}
	return shutdown, nil
}

func SlogAttrs(kv []attribute.KeyValue) []slog.Attr {
	out := make([]slog.Attr, len(kv))
	for i, a := range kv {
		out[i] = slog.Any(string(a.Key), a.Value.AsInterface())
	}
	return out
}

func SpanError(span trace.Span, err error) {
	code, msg := Describe(err)
	span.SetAttributes(ErrorAttributes(code, msg)...)
	if Technical(code) { // penolakan bisnis bukan kegagalan sistem
		span.SetStatus(otelcodes.Error, msg)
	}
}

// ───────────── Meneruskan trace dan atribut ke service Go berikutnya ─────────────

// Header-nya sengaja memakai awalan sendiri. Agen APM seperti OneAgent menulis traceparent-nya sendiri di header HTTP
// yang sama; bila namanya sama, trace di Jaeger bisa terputus.
type carrier http.Header

const headerPrefix = "X-Arunika-"

func (c carrier) Get(k string) string { return http.Header(c).Get(headerPrefix + k) }
func (c carrier) Set(k, v string)     { http.Header(c).Set(headerPrefix+k, v) }
func (c carrier) Keys() []string      { return nil }

var propagator = propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})

// With menitipkan atribut ke ctx: semua span dan semua service Go yang dipanggil dengan ctx ini ikut memilikinya.
func With(ctx context.Context, attrs ...attribute.KeyValue) context.Context {
	bag := baggage.FromContext(ctx)
	for _, a := range attrs {
		v, props := a.Value.Emit(), []baggage.Property(nil)
		if v == "" {
			continue
		}
		if a.Value.Type() == attribute.INT64 { // supaya nominal tetap angka di seberang; nomor rekening tetap teks
			p, _ := baggage.NewKeyProperty("int")
			props = append(props, p)
		}
		if m, err := baggage.NewMemberRaw(string(a.Key), v, props...); err == nil {
			if next, err := bag.SetMember(m); err == nil {
				bag = next
			}
		}
	}
	return baggage.ContextWithBaggage(ctx, bag)
}

// Attributes mengembalikan atribut yang dititipkan dengan With, di service ini atau service sebelumnya.
func Attributes(ctx context.Context) []attribute.KeyValue {
	var out []attribute.KeyValue
	for _, m := range baggage.FromContext(ctx).Members() {
		if len(m.Properties()) > 0 {
			if n, err := strconv.ParseInt(m.Value(), 10, 64); err == nil {
				out = append(out, attribute.Int64(m.Key(), n))
				continue
			}
		}
		out = append(out, attribute.String(m.Key(), m.Value()))
	}
	return out
}

// Start membuka span dengan atribut titipan. Atribut diisi saat mulai, karena yang menyusul tidak bisa dipakai di aturan Dynatrace.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return tracer.Start(ctx, name, append(opts, trace.WithAttributes(Attributes(ctx)...))...)
}

// StartServer membuka span untuk permintaan yang datang. attrs: yang diketahui dari isi permintaannya.
func StartServer(r *http.Request, route string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	ctx := With(propagator.Extract(r.Context(), carrier(r.Header)), attrs...)
	return Start(ctx, route, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.route", route)))
}

// startClient hanya melacak panggilan yang berasal dari permintaan yang dilacak.
func startClient(ctx context.Context, name string, h http.Header) trace.Span {
	if parent := trace.SpanFromContext(ctx); !parent.SpanContext().IsValid() {
		return parent
	}
	ctx, span := Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient))
	propagator.Inject(ctx, carrier(h))
	return span
}

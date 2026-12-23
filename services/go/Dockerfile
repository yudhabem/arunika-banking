# build context = akar repo. Satu tahap build untuk ketiga service; image-nya dipilih lewat target.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY services/go/go.mod services/go/go.sum ./
RUN go mod download
COPY services/go/ ./
# Dynamic (glibc) dengan linker eksternal, supaya agen APM seperti OneAgent bisa masuk ke prosesnya.
# Sengaja tidak di-strip (tanpa -s -w), sesuai saran Dynatrace. readelf menggagalkan build bila ada binary yang ternyata static.
RUN go vet ./... && go test ./... \
 && CGO_ENABLED=1 go build -trimpath -ldflags="-linkmode=external" -o /out/ ./transfer ./account ./notification \
 && for b in /out/*; do readelf -d "$b" | grep 'NEEDED.*libc\.so' || exit 1; done

# glibc harus dari Debian yang sama dengan tahap build; sudah berisi sertifikat CA untuk OTLP lewat https://
FROM gcr.io/distroless/base-debian12 AS base
USER 1001
EXPOSE 8080

FROM base AS transfer
COPY --from=build /out/transfer /transfer
ENTRYPOINT ["/transfer"]

FROM base AS account
COPY --from=build /out/account /account
ENTRYPOINT ["/account"]

FROM base AS notification
COPY --from=build /out/notification /notification
ENTRYPOINT ["/notification"]

package kit

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/attribute"
)

// Error adalah satu-satunya bentuk kegagalan antar-service: status HTTP dan {"error":{"code":"...","message":"..."}}.
// Kodenya tetap, untuk pencarian dan alarm; pesannya boleh berubah.
//
//	BIZ_...  : aturan bisnis menolak, sistem bekerja normal (saldo kurang, OTP salah, bank tujuan menolak)
//	TECH_... : sistem bermasalah (timeout, service mati, bug)
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

const InternalError = "TECH_INTERNAL_ERROR"

func Fail(status int, code, format string, a ...any) error {
	return &Error{status, code, fmt.Sprintf(format, a...)}
}

// Describe mengambil kode dan pesan dari error apa pun; yang tidak dikenal berarti gangguan internal.
func Describe(err error) (code, msg string) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, e.Message
	}
	return InternalError, err.Error()
}

func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return http.StatusInternalServerError
}

// Rejected: service lawan MENJAWAB dan menolak permintaan ini. Selain itu hasilnya belum pasti dan boleh diulang.
func Rejected(err error) bool {
	switch Status(err) {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func Technical(code string) bool { return strings.HasPrefix(code, "TECH_") }

func ErrorAttributes(code, msg string) []attribute.KeyValue {
	kind := "BUSINESS"
	if Technical(code) {
		kind = "TECHNICAL"
	}
	return []attribute.KeyValue{attribute.String("error.type", kind), attribute.String("error.code", code), attribute.String("error.message", msg)}
}

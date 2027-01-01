package popsocket

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgconn"
)

// maxErrorLength is enough for any of our own errors. Others can quote a header.
const maxErrorLength = 512

// pgxEncodeError is how pgx starts an error with the value it can't encode.
const pgxEncodeError = "unable to encode "

// errorValue is only formatted when the line is written.
type errorValue struct {
	err error
}

func (e errorValue) LogValue() slog.Value {
	return slog.StringValue(errorText(e.err))
}

// ErrorAttr is the message of an error, without the private values that errors of
// libraries can have in them. Always use this to log one.
func ErrorAttr(err error) slog.Attr {
	if err == nil {
		return slog.Attr{}
	}
	return slog.Any(errorMessageKey, errorValue{err})
}

func errorText(err error) string {
	text := err.Error()
	// Keeps what was wrapped around it, that is ours.
	replace := func(private, safe string) {
		if !strings.Contains(text, private) {
			text = safe
			return
		}
		text = strings.ReplaceAll(text, private, safe)
	}

	if e, ok := errors.AsType[*pgconn.ParseConfigError](err); ok {
		// Only some passwords are left out of it.
		replace(e.Error(), "invalid connection string")
	}
	if e, ok := errors.AsType[*pgconn.ConnectError](err); ok && e.Config != nil {
		replace("`user="+e.Config.User+" database="+e.Config.Database+"`", "the database")
	}
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && quotesValues(e) {
		replace(e.Error(), "invalid value (SQLSTATE "+e.Code+")")
	}
	if e, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		replace(e.Error(), "unexpected type of "+e.Field)
	}
	if e, ok := errors.AsType[websocket.CloseError](err); ok {
		replace(e.Error(), e.Code.String()) // The reason can be anything.
	}
	// The addresses are from REDIS_URL, which can wrongly have a password.
	if e, ok := errors.AsType[*net.AddrError](err); ok {
		replace(e.Error(), "invalid address: "+e.Err)
	}
	if e, ok := errors.AsType[*net.DNSError](err); ok {
		if i := strings.LastIndexByte(e.Name, '@'); i >= 0 {
			replace(e.Name, e.Name[i+1:])
		}
	}
	if before, _, found := strings.Cut(text, pgxEncodeError); found {
		text = before + pgxEncodeError + "a value"
	}
	// Valkey repeats the arguments of a command it doesn't know.
	text, _, _ = strings.Cut(text, ", with args beginning with")

	if len(text) > maxErrorLength {
		text = strings.ToValidUTF8(text[:maxErrorLength], "") + "..."
	}
	return text
}

// quotesValues reports whether the message of an error from PostgreSQL can have
// values in it: those about the data itself, and those raised by a trigger.
func quotesValues(err *pgconn.PgError) bool {
	return strings.HasPrefix(err.Code, "22") || strings.HasPrefix(err.Code, "P0")
}

// isInvalidValue reports whether a query failed because of what the client sent,
// for example a conversation id that isn't a UUID.
func isInvalidValue(err error) bool {
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		return strings.HasPrefix(e.Code, "22")
	}
	return err != nil && strings.Contains(err.Error(), pgxEncodeError)
}

package catalog

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// Code classifies an error for every transport (HTTP status, JSON, agent feedback).
type Code string

const (
	CodeInvalid      Code = "invalid"
	CodeNotFound     Code = "not_found"
	CodeForbidden    Code = "forbidden"
	CodeUnauthorized Code = "unauthorized"
	CodeConflict     Code = "conflict"
	CodeStale        Code = "stale" // made under another account or workspace (offline outbox)
	CodeTooMany      Code = "too_many"
	CodeUnavailable  Code = "unavailable"
	CodeInternal     Code = "internal"
)

// Error is the one error shape every caller sees.
type Error struct {
	Code    Code              `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
	// RetryAfter (seconds) tells a rate-limited caller when to try again.
	RetryAfter int `json:"retry_after,omitempty"`
}

func (e *Error) Error() string {
	if len(e.Fields) == 0 {
		return string(e.Code) + ": " + e.Message
	}
	var b strings.Builder
	b.WriteString(string(e.Code) + ": " + e.Message)
	for k, v := range e.Fields {
		b.WriteString("; " + k + ": " + v)
	}
	return b.String()
}

// TooMany is a rate-limit rejection; retry is how long until the caller may try again.
func TooMany(retry time.Duration) *Error {
	secs := max(1, int((retry+time.Second-1)/time.Second))
	return &Error{Code: CodeTooMany, Message: "too many attempts, try again shortly", RetryAfter: secs}
}

// Status maps the code to an HTTP status.
func (e *Error) Status() int {
	switch e.Code {
	case CodeInvalid:
		return http.StatusUnprocessableEntity
	case CodeNotFound:
		return http.StatusNotFound
	case CodeForbidden:
		return http.StatusForbidden
	case CodeUnauthorized:
		return http.StatusUnauthorized
	case CodeStale:
		return http.StatusPreconditionFailed
	case CodeConflict:
		return http.StatusConflict
	case CodeTooMany:
		return http.StatusTooManyRequests
	case CodeUnavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// Invalid reports a validation problem. field may be "" for whole-payload problems.
func Invalid(field, msg string) *Error {
	e := &Error{Code: CodeInvalid, Message: "invalid input"}
	if field == "" {
		e.Message = msg
	} else {
		e.Fields = map[string]string{field: msg}
	}
	return e
}

// NotFound reports a missing entity.
func NotFound(msg string) *Error { return &Error{Code: CodeNotFound, Message: msg} }

// Forbidden reports a permission problem.
func Forbidden(msg string) *Error { return &Error{Code: CodeForbidden, Message: msg} }

// Conflict reports a state conflict the caller can resolve (e.g. "already exists").
func Conflict(msg string) *Error { return &Error{Code: CodeConflict, Message: msg} }

// AsError converts any error into an *Error. Unknown errors become internal errors
// with a generic message, so details never leak to clients.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: "something went wrong"}
}

// Check accumulates field problems for Validate methods:
//
//	var c catalog.Check
//	c.Required("title", a.Title)
//	c.MaxLen("title", a.Title, 200)
//	return c.Err()
type Check struct{ fields map[string]string }

// Add records a problem for field (the first problem per field wins).
func (c *Check) Add(field, msg string) {
	if c.fields == nil {
		c.fields = map[string]string{}
	}
	if _, ok := c.fields[field]; !ok {
		c.fields[field] = msg
	}
}

// Required fails when s is blank.
func (c *Check) Required(field, s string) {
	if strings.TrimSpace(s) == "" {
		c.Add(field, "is required")
	}
}

// MaxLen fails when s has more than n characters.
func (c *Check) MaxLen(field, s string, n int) {
	if utf8.RuneCountInString(s) > n {
		c.Add(field, "is too long")
	}
}

// ID fails when v is the nil ID.
func (c *Check) ID(field string, v id.ID) {
	if v.IsZero() {
		c.Add(field, "is required")
	}
}

// Err returns the accumulated problems, or nil.
func (c *Check) Err() error {
	if len(c.fields) == 0 {
		return nil
	}
	return &Error{Code: CodeInvalid, Message: "invalid input", Fields: c.fields}
}

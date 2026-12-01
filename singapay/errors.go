package singapay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ResponseCode is a Singapay SP-code. It describes what happened to the *request*, not to
// the payment. SP000 on a disbursement means Singapay accepted the instruction; the money
// may not have moved yet, and may never.
type ResponseCode string

const (
	CodeSuccess ResponseCode = "SP000"

	CodeTransactionFailure ResponseCode = "SP001"
	CodeGeneralFailure     ResponseCode = "SP002"
	CodeInsufficientFunds  ResponseCode = "SP003"
	CodeDuplicateReference ResponseCode = "SP004"
	CodeTimeout            ResponseCode = "SP005"
	CodeBeneficiaryLimit   ResponseCode = "SP006"
	CodeAccountLimit       ResponseCode = "SP007"

	CodeInvalidReference    ResponseCode = "SP008"
	CodeTransactionNotFound ResponseCode = "SP009"
	CodeBeneficiaryNotFound ResponseCode = "SP010"
	CodeVendorNotActive     ResponseCode = "SP011"
	CodeMerchantNotFound    ResponseCode = "SP020"

	CodeBadRequest       ResponseCode = "SP012"
	CodeUnauthorized     ResponseCode = "SP013"
	CodeNotFound         ResponseCode = "SP014"
	CodeForbidden        ResponseCode = "SP015"
	CodeSignatureInvalid ResponseCode = "SP016"
	CodeUnauthorizedIP   ResponseCode = "SP017"
	CodeValidationError  ResponseCode = "SP018"
	CodeGeneralError     ResponseCode = "SP019"
)

// Outcome says what a failed money-out call implies about the money itself.
//
// This is the distinction that decides whether a reserved balance may be released. The
// obvious approach is an HTTP heuristic — 4xx means a definite refusal, 5xx means unknown
// — and that heuristic is wrong here. Singapay answers HTTP 400 for SP001, SP002,
// SP004 and SP005, and its own documentation says to call inquiry-status for every one of
// them because the transfer may still settle. Releasing the reservation on those is
// exactly how a payout gets made twice.
type Outcome int

const (
	// OutcomeUnknown means the transfer may still have happened. Keep the funds
	// reserved and resolve with an inquiry. It is the zero value on purpose: an
	// unrecognised code, a timeout, a dropped connection and a 502 all land here.
	OutcomeUnknown Outcome = iota

	// OutcomeRefused means Singapay declined before moving anything. Safe to release.
	OutcomeRefused

	// OutcomeDuplicate means a transaction with this reference already exists. The
	// original may well have succeeded — inquire on the reference, never re-send.
	OutcomeDuplicate
)

func (o Outcome) String() string {
	switch o {
	case OutcomeRefused:
		return "refused"
	case OutcomeDuplicate:
		return "duplicate"
	default:
		return "unknown"
	}
}

// outcomes maps each documented SP-code to what it implies about the money.
//
// Anything absent is OutcomeUnknown by omission, which is the conservative answer and the
// one that must survive Singapay adding a code we have never seen.
var outcomes = map[ResponseCode]Outcome{
	// "Call the inquiry-status endpoint to confirm the final state." — the transfer
	// may still settle, so these must not release anything.
	CodeTransactionFailure: OutcomeUnknown,
	CodeGeneralFailure:     OutcomeUnknown,
	CodeTimeout:            OutcomeUnknown,
	CodeGeneralError:       OutcomeUnknown,

	CodeDuplicateReference: OutcomeDuplicate,

	// Declined before anything moved.
	CodeInsufficientFunds:   OutcomeRefused,
	CodeBeneficiaryLimit:    OutcomeRefused,
	CodeAccountLimit:        OutcomeRefused,
	CodeInvalidReference:    OutcomeRefused,
	CodeTransactionNotFound: OutcomeRefused,
	CodeBeneficiaryNotFound: OutcomeRefused,
	CodeVendorNotActive:     OutcomeRefused,
	CodeMerchantNotFound:    OutcomeRefused,
	CodeBadRequest:          OutcomeRefused,
	CodeUnauthorized:        OutcomeRefused,
	CodeNotFound:            OutcomeRefused,
	CodeForbidden:           OutcomeRefused,
	CodeSignatureInvalid:    OutcomeRefused,
	CodeUnauthorizedIP:      OutcomeRefused,
	CodeValidationError:     OutcomeRefused,
}

// Error is a failed Singapay call.
type Error struct {
	// StatusCode is the HTTP status. Present even when Singapay sent no SP-code.
	StatusCode int
	// Code is the SP-code, empty for v1.0 endpoints and for transport failures.
	Code ResponseCode
	// Message is Singapay's own text.
	Message string
	// Fields carries per-field validation detail, sent with SP018.
	Fields map[string]any
	// Detail is data.message on an error envelope: Singapay's own sentence about what was
	// wrong, such as "Validation error `bank_code`: `The bank code field is required.`".
	// The response-code reference says SP018 carries data.errors; the OpenAPI examples
	// carry data.message instead. Both are kept, and Reason renders whichever came.
	Detail string
	// Body is the raw response, kept because a payout Singapay refuses is argued over
	// what it actually sent back.
	Body []byte
	// Err is the underlying transport error, if the call never got an answer.
	Err error
}

func (e *Error) Error() string {
	switch {
	case e.Err != nil && e.Code == "":
		return fmt.Sprintf("singapay: %v", e.Err)
	case e.Code == "":
		return fmt.Sprintf("singapay: http %d: %s", e.StatusCode, e.Message)
	default:
		return fmt.Sprintf("singapay: %s (%s): %s", e.Code, e.Message, http.StatusText(e.StatusCode))
	}
}

func (e *Error) Unwrap() error { return e.Err }

// maxReasonBytes and maxLogBody bound what Reason and LogBody return. An error body is a
// few hundred bytes; anything far larger is an HTML page or a list, and its head is the
// part that says what went wrong.
const (
	maxReasonBytes = 1024
	maxLogBody     = 2048
)

// Reason is what Singapay said was wrong with the request, as one line: every field of
// data.errors, sorted by name so two identical refusals log identically, then
// data.message. It is "" when the answer carried neither.
//
// It is deliberately not part of Error(). Error() is what a refused payout stores as its
// failure_reason, which the app and the web show the seller under "Alasan"; Singapay's own
// wording is for the logs.
func (e *Error) Reason() string {
	if e == nil {
		return ""
	}

	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		parts = append(parts, k+": "+fieldText(e.Fields[k]))
	}
	if detail := strings.TrimSpace(e.Detail); detail != "" {
		parts = append(parts, detail)
	}
	return truncateText(strings.Join(parts, "; "), maxReasonBytes)
}

// fieldText renders one data.errors entry. Laravel sends a list of messages per field;
// a bare string, or anything else, is rendered rather than dropped.
func fieldText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []any:
		msgs := make([]string, 0, len(t))
		for _, m := range t {
			msgs = append(msgs, fieldText(m))
		}
		return strings.Join(msgs, " | ")
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

// LogBody is the raw response made safe for a log line. Account numbers keep their last
// four digits, holder names, emails and phone numbers are reduced to their length, and the
// result is cut at maxLogBody bytes. A body that is not JSON keeps its text, with every run
// of six or more digits masked the same way.
//
// Body is the one place that still holds whatever Singapay sent when the answer fits
// none of the shapes classify knows. Logging it raw would put a beneficiary's full account
// number and the bank's name for its holder in the logs: an SP003 answer echoes both.
func (e *Error) LogBody() string {
	if e == nil || len(bytes.TrimSpace(e.Body)) == 0 {
		return ""
	}

	var doc any
	if err := json.Unmarshal(e.Body, &doc); err != nil {
		return truncateText(longDigitRun.ReplaceAllStringFunc(string(e.Body), maskDigits), maxLogBody)
	}
	out, err := json.Marshal(sanitizeForLog("", doc))
	if err != nil {
		return ""
	}
	return truncateText(string(out), maxLogBody)
}

var longDigitRun = regexp.MustCompile(`\d{6,}`)

// sanitizeForLog masks the values a log line must not carry, chosen by their key. key is
// the name the value sits under, which a list hands down to its elements.
func sanitizeForLog(key string, v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = sanitizeForLog(k, val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = sanitizeForLog(key, val)
		}
		return out
	case string:
		switch {
		case isAccountNumberKey(key):
			return maskDigits(t)
		case isPersonalKey(key):
			return fmt.Sprintf("[redacted len=%d]", utf8.RuneCountInString(t))
		}
		return t
	case float64:
		if isAccountNumberKey(key) {
			return maskDigits(strconv.FormatFloat(t, 'f', -1, 64))
		}
		return t
	default:
		return v
	}
}

func isAccountNumberKey(key string) bool {
	k := strings.ToLower(key)
	return strings.Contains(k, "account_number") || strings.HasSuffix(k, "account_no") || k == "bank_account"
}

// isPersonalKey names the fields that hold a person. A bare "name" is left alone: in
// Singapay's answers it is the bank's short name ("BRI") or the sub-account's business
// name, and both help read a refusal.
func isPersonalKey(key string) bool {
	switch strings.ToLower(key) {
	case "account_name", "bank_account_name", "holder_name", "account_holder_name",
		"beneficiary_name", "full_name", "short_name", "customer_name",
		"email", "phone", "phone_number", "msisdn":
		return true
	}
	return false
}

// maskDigits keeps the last four characters and stars the rest; four or fewer are starred
// whole, because "1234" masked to "1234" is not a mask.
func maskDigits(s string) string {
	const visible = 4
	if len(s) <= visible {
		return strings.Repeat("*", len(s))
	}
	return strings.Repeat("*", len(s)-visible) + s[len(s)-visible:]
}

// truncateText cuts s to at most limit bytes without splitting a UTF-8 sequence, and marks
// the cut.
func truncateText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// Outcome reports what this failure implies about the money. See [Outcome].
//
// A transport failure — no answer at all — is OutcomeUnknown, which is the whole point:
// the request may have been received and acted on.
func (e *Error) Outcome() Outcome {
	if e == nil {
		return OutcomeRefused
	}
	if e.Code == "" {
		// No SP-code. A 4xx without one is a request Singapay rejected at the edge
		// (bad JSON, missing header) and never routed; anything else is unknown.
		if e.StatusCode >= 400 && e.StatusCode < 500 && e.Err == nil {
			return OutcomeRefused
		}
		return OutcomeUnknown
	}
	return outcomes[e.Code]
}

// IsDuplicate reports whether the call failed because the reference was already used.
func (e *Error) IsDuplicate() bool { return e.Outcome() == OutcomeDuplicate }

// AsError extracts a *Error from an error chain.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// TransactionStatus is the state of the payment itself, distinct from the SP-code that
// describes the request. Values are Singapay's two-digit codes.
type TransactionStatus string

const (
	StatusSuccess   TransactionStatus = "00"
	StatusInitiated TransactionStatus = "01"
	StatusPaying    TransactionStatus = "02"
	StatusPending   TransactionStatus = "03"
	StatusRefunded  TransactionStatus = "04"
	StatusCanceled  TransactionStatus = "05"
	StatusFailed    TransactionStatus = "06"
	StatusNotFound  TransactionStatus = "07"
)

// Terminal reports whether the status can still change.
//
// 04, 05 and 07 are terminal failures, and that matters: treating them as still-in-flight
// leaves a seller's balance reserved against a transfer that will never complete.
func (s TransactionStatus) Terminal() bool {
	switch s {
	case StatusSuccess, StatusRefunded, StatusCanceled, StatusFailed, StatusNotFound:
		return true
	default:
		return false
	}
}

// Succeeded reports whether funds have moved.
func (s TransactionStatus) Succeeded() bool { return s == StatusSuccess }

// Failed reports whether the status is terminal and unsuccessful.
func (s TransactionStatus) Failed() bool { return s.Terminal() && s != StatusSuccess }

func (s TransactionStatus) String() string {
	switch s {
	case StatusSuccess:
		return "Success"
	case StatusInitiated:
		return "Initiated"
	case StatusPaying:
		return "Paying"
	case StatusPending:
		return "Pending"
	case StatusRefunded:
		return "Refunded"
	case StatusCanceled:
		return "Canceled"
	case StatusFailed:
		return "Failed"
	case StatusNotFound:
		return "Not Found"
	default:
		return "Unknown(" + string(s) + ")"
	}
}

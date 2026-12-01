package singapay

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestOutcomeClassification pins the decision that keeps a payout from being made twice.
//
// The obvious approach infers this from the HTTP status: 4xx is a definite refusal and releases
// the reserved balance, 5xx is unknown and holds it. Singapay answers HTTP 400 for SP001,
// SP002, SP004 and SP005 while telling merchants to call inquiry-status for all four,
// because the transfer may still settle. Those rows are the whole point of this table.
func TestOutcomeClassification(t *testing.T) {
	tests := []struct {
		code ResponseCode
		want Outcome
	}{
		{CodeTransactionFailure, OutcomeUnknown},
		{CodeGeneralFailure, OutcomeUnknown},
		{CodeTimeout, OutcomeUnknown},
		{CodeGeneralError, OutcomeUnknown},

		{CodeDuplicateReference, OutcomeDuplicate},

		{CodeInsufficientFunds, OutcomeRefused},
		{CodeBeneficiaryLimit, OutcomeRefused},
		{CodeAccountLimit, OutcomeRefused},
		{CodeInvalidReference, OutcomeRefused},
		{CodeTransactionNotFound, OutcomeRefused},
		{CodeBeneficiaryNotFound, OutcomeRefused},
		{CodeVendorNotActive, OutcomeRefused},
		{CodeMerchantNotFound, OutcomeRefused},
		{CodeBadRequest, OutcomeRefused},
		{CodeUnauthorized, OutcomeRefused},
		{CodeNotFound, OutcomeRefused},
		{CodeForbidden, OutcomeRefused},
		{CodeSignatureInvalid, OutcomeRefused},
		{CodeUnauthorizedIP, OutcomeRefused},
		{CodeValidationError, OutcomeRefused},
	}

	for _, tc := range tests {
		t.Run(string(tc.code), func(t *testing.T) {
			// Every one of these arrives as HTTP 400, so the status carries no
			// information and only the SP-code may be consulted.
			e := &Error{StatusCode: 400, Code: tc.code}
			if got := e.Outcome(); got != tc.want {
				t.Errorf("SP-code %s: got %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

func TestOutcomeDefaultsToUnknown(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		want Outcome
	}{
		{
			// A code Singapay adds later must not be read as a safe refusal.
			name: "unrecognised SP-code",
			err:  &Error{StatusCode: 400, Code: "SP099"},
			want: OutcomeUnknown,
		},
		{
			name: "transport failure, no answer at all",
			err:  &Error{Err: errors.New("connection reset")},
			want: OutcomeUnknown,
		},
		{
			name: "5xx without an SP-code",
			err:  &Error{StatusCode: 502},
			want: OutcomeUnknown,
		},
		{
			name: "4xx without an SP-code was rejected at the edge",
			err:  &Error{StatusCode: 422},
			want: OutcomeRefused,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Outcome(); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestZeroOutcomeIsUnknown(t *testing.T) {
	// The zero value must be the conservative one, so a forgotten assignment holds
	// funds rather than releasing them.
	var o Outcome
	if o != OutcomeUnknown {
		t.Errorf("zero Outcome is %v, want unknown", o)
	}
}

func TestIsDuplicate(t *testing.T) {
	dup := &Error{StatusCode: 400, Code: CodeDuplicateReference}
	if !dup.IsDuplicate() {
		t.Error("SP004 must report as duplicate")
	}
	if (&Error{StatusCode: 400, Code: CodeInsufficientFunds}).IsDuplicate() {
		t.Error("SP003 is not a duplicate")
	}
}

func TestAsError(t *testing.T) {
	inner := &Error{StatusCode: 400, Code: CodeTimeout}
	wrapped := errors.Join(errors.New("context"), inner)

	got, ok := AsError(wrapped)
	if !ok {
		t.Fatal("want the *Error to be found through the chain")
	}
	if got.Code != CodeTimeout {
		t.Errorf("Code = %q", got.Code)
	}
}

func TestTransactionStatusTerminal(t *testing.T) {
	tests := []struct {
		status       TransactionStatus
		wantTerminal bool
		wantFailed   bool
	}{
		{StatusSuccess, true, false},
		{StatusInitiated, false, false},
		{StatusPaying, false, false},
		{StatusPending, false, false},
		// The three an HTTP-status switch has no case for. Reading them as still-in-flight
		// leaves a seller's balance reserved against a transfer that will never land.
		{StatusRefunded, true, true},
		{StatusCanceled, true, true},
		{StatusNotFound, true, true},
		{StatusFailed, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.status.String(), func(t *testing.T) {
			if got := tc.status.Terminal(); got != tc.wantTerminal {
				t.Errorf("Terminal() = %v, want %v", got, tc.wantTerminal)
			}
			if got := tc.status.Failed(); got != tc.wantFailed {
				t.Errorf("Failed() = %v, want %v", got, tc.wantFailed)
			}
		})
	}
}

func TestTransactionStatusUnknownCode(t *testing.T) {
	var s TransactionStatus = "99"
	if s.Terminal() {
		t.Error("an unknown status must not be treated as terminal")
	}
	if s.Succeeded() {
		t.Error("an unknown status must not be treated as success")
	}
}

// Reason is the line a refusal is read by, so its order is fixed: fields sorted by name,
// each field's messages in Singapay's order, then data.message.
func TestReasonRendersFieldsThenDetail(t *testing.T) {
	e := &Error{
		StatusCode: 422,
		Code:       CodeValidationError,
		Message:    "Validation error",
		Fields: map[string]any{
			"bank_code": []any{"The bank code field is required."},
			"amount":    []any{"The amount must be at least 10000.", "The amount must be a number."},
		},
		Detail: "Validation error `bank_code`: `The bank code field is required.`",
	}

	want := "amount: The amount must be at least 10000. | The amount must be a number.; " +
		"bank_code: The bank code field is required.; " +
		"Validation error `bank_code`: `The bank code field is required.`"
	if got := e.Reason(); got != want {
		t.Errorf("Reason() =\n  %q\nwant\n  %q", got, want)
	}
}

func TestReasonIsEmptyWhenSingapaySaysNothing(t *testing.T) {
	if got := (&Error{StatusCode: 422, Code: CodeValidationError, Message: "Validation error"}).Reason(); got != "" {
		t.Errorf("Reason() = %q, want empty", got)
	}
	var none *Error
	if got := none.Reason(); got != "" {
		t.Errorf("nil Reason() = %q, want empty", got)
	}
}

// Error() is stored as a refused payout's failure_reason, which the app and the web show
// the seller as "Alasan". Singapay's detail goes to the logs; that line must not change.
func TestErrorStringLeavesTheReasonOut(t *testing.T) {
	e := &Error{
		StatusCode: 422,
		Code:       CodeValidationError,
		Message:    "Validation error",
		Fields:     map[string]any{"bank_code": []any{"The bank code field is required."}},
		Detail:     "Validation error `bank_code`: `The bank code field is required.`",
	}

	if got, want := e.Error(), "singapay: SP018 (Validation error): Unprocessable Entity"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// An SP003 answer echoes the beneficiary's account number and the bank's name for its
// holder. The log keeps the shape and the messages, not the person.
func TestLogBodyMasksAccountNumbersAndHolders(t *testing.T) {
	e := &Error{Body: []byte(`{"response_code":"SP003","response_message":"Insufficient Balance",` +
		`"data":{"reference_number":"R-1","amount":61000,"bank_account_number":"712739123020001",` +
		`"bank":{"code":"002","name":"BRI","account_name":"Bambang Sutrisno","account_number":1231234567},` +
		`"message":"Saldo tidak cukup"}}`)}

	got := e.LogBody()

	for _, leaked := range []string{"712739123020001", "1231234567", "Bambang"} {
		if strings.Contains(got, leaked) {
			t.Errorf("LogBody() leaked %q: %s", leaked, got)
		}
	}
	for _, kept := range []string{
		`"bank_account_number":"***********0001"`,
		`"account_number":"******4567"`,
		`"account_name":"[redacted len=16]"`,
		`"name":"BRI"`,
		`"amount":61000`,
		`"reference_number":"R-1"`,
		`"response_code":"SP003"`,
		`"message":"Saldo tidak cukup"`,
	} {
		if !strings.Contains(got, kept) {
			t.Errorf("LogBody() lost %s: %s", kept, got)
		}
	}
}

func TestLogBodyMasksDigitRunsInText(t *testing.T) {
	e := &Error{Body: []byte("<html>account 712739123020001 rejected, code 422</html>")}

	got := e.LogBody()

	if strings.Contains(got, "712739123020001") {
		t.Errorf("LogBody() leaked the account number: %s", got)
	}
	if !strings.Contains(got, "***********0001") || !strings.Contains(got, "code 422") {
		t.Errorf("LogBody() = %q, want the number masked and the short code kept", got)
	}
}

func TestLogBodyIsBounded(t *testing.T) {
	e := &Error{Body: []byte(`{"data":{"message":"` + strings.Repeat("é", 4000) + `"}}`)}

	got := e.LogBody()

	if len(got) > maxLogBody+len("…") {
		t.Errorf("LogBody() is %d bytes, want at most %d", len(got), maxLogBody+len("…"))
	}
	if !utf8.ValidString(got) {
		t.Error("LogBody() cut a UTF-8 sequence in half")
	}
	if (&Error{}).LogBody() != "" {
		t.Error("an empty body should log as empty")
	}
}

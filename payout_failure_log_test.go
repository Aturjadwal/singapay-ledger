package ledger

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Aturjadwal/singapay-ledger/singapay"
)

// A bare "SP018 Validation error" names no field. The failure line has to carry what
// Singapay said (data.errors, data.message, the body itself), and without the
// beneficiary's account number or the bank's name for its holder.
func TestWithdraw_RefusalLogsWhatSingapaySaid(t *testing.T) {
	gw := &fakeGateway{err: &singapay.Error{
		StatusCode: http.StatusUnprocessableEntity,
		Code:       singapay.CodeValidationError,
		Message:    "Validation error",
		Fields:     map[string]any{"bank_code": []any{"The bank code field is required."}},
		Detail:     "Validation error for account 712739123020001",
		Body: []byte(`{"response_code":"SP018","response_message":"Validation error","data":{` +
			`"bank_account_number":"712739123020001","bank":{"account_name":"RIA FLORENSI"},` +
			`"message":"Validation error for account 712739123020001"}}`),
	}}
	client, fakes, _ := newPayoutTestClient(t, gw, 100000)

	logs := &bytes.Buffer{}
	client.logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	_, err := client.Withdraw(context.Background(), "seller-1", withdrawRequest())
	require.Error(t, err)

	record := findLogRecord(t, logs, "Singapay disbursement failed")
	assert.Equal(t,
		"bank_code: The bank code field is required.; Validation error for account ***********0001",
		record["upstream_reason"])

	body, _ := record["upstream_body"].(string)
	assert.Contains(t, body, `"response_code":"SP018"`)
	assert.Contains(t, body, `"bank_account_number":"***********0001"`)
	assert.Contains(t, body, `"account_name":"[redacted len=12]"`)
	assert.Contains(t, body, `Validation error for account ***********0001`)

	assert.NotContains(t, logs.String(), "712739123020001",
		"the full beneficiary account number must not reach the logs")
	assert.NotContains(t, logs.String(), "RIA FLORENSI",
		"the bank's name for the account holder must not reach the logs")

	// failure_reason is what the seller reads as "Alasan"; it keeps the short error line.
	require.Len(t, fakes.disbursementRepo.disbursements, 1)
	for _, d := range fakes.disbursementRepo.disbursements {
		assert.Equal(t,
			"Singapay refused the payout (SP018): singapay: SP018 (Validation error): Unprocessable Entity",
			d.FailureReason)
	}
}

// An answer with no detail and a call with no answer still log the same fields, empty, so
// a query on upstream_reason never has to ask whether the field exists.
func TestWithdraw_FailureWithoutDetailLogsEmptyReason(t *testing.T) {
	gw := &fakeGateway{err: &singapay.Error{StatusCode: http.StatusBadRequest, Code: singapay.CodeInsufficientFunds}}
	client, _, _ := newPayoutTestClient(t, gw, 100000)

	logs := &bytes.Buffer{}
	client.logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))

	_, err := client.Withdraw(context.Background(), "seller-1", withdrawRequest())
	require.Error(t, err)

	record := findLogRecord(t, logs, "Singapay disbursement failed")
	assert.Equal(t, "", record["upstream_reason"])
	assert.Equal(t, "", record["upstream_body"])
}

func TestMaskAccountNumberIn(t *testing.T) {
	assert.Equal(t, "to ***********0001 and ***********0001",
		maskAccountNumberIn("to 712739123020001 and 712739123020001", "712739123020001"))
	assert.Equal(t, "amount 1234", maskAccountNumberIn("amount 1234", "1234"),
		"a number this short would match amounts as easily as itself")
	assert.Equal(t, "", maskAccountNumberIn("", "712739123020001"))
}

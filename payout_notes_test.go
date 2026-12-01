package ledger

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Singapay's notes rule: letters, digits, spaces and "/" only.
var singapayNotesCharset = regexp.MustCompile(`^[\p{L}\p{Nd} /]*$`)

func TestPayoutNotes(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"a UUID loses its hyphens and keeps its 32 hex digits",
			"3e51a3f4-33c0-4d5c-848f-f0d9228bd667", "3e51a3f433c04d5c848ff0d9228bd667"},
		{"letters, digits, spaces and slashes stay", "Penarikan 12/2026", "Penarikan 12/2026"},
		{"non-latin letters and digits stay", "提现 ٣", "提现 ٣"},
		{"anything else goes", "a-b_c.d#e", "abcde"},
		{"empty stays empty", "", ""},
		{"cut at the shortest documented limit", strings.Repeat("a", 80), strings.Repeat("a", maxPayoutNotes)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := payoutNotes(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Regexp(t, singapayNotesCharset, got)
		})
	}
}

// What goes on the wire is what Singapay accepts. The notes still name the disbursement,
// and the reference, which the webhook and the inquiry match by, is untouched.
func TestExecutePayout_SendsNotesSingapayAccepts(t *testing.T) {
	gw := &fakeGateway{disburse: payoutSuccess(t)}
	client, fakes, _ := newPayoutTestClient(t, gw, 100000)

	resp, err := client.Withdraw(context.Background(), "seller-1", withdrawRequest())
	require.NoError(t, err)
	require.Len(t, gw.bodies, 1)

	sent := gw.bodies[0]
	assert.Regexp(t, singapayNotesCharset, sent.Notes)
	assert.Equal(t, strings.ReplaceAll(resp.DisbursementID, "-", ""), sent.Notes)

	stored, getErr := fakes.Disbursement().GetByID(context.Background(), resp.DisbursementID)
	require.NoError(t, getErr)
	assert.Equal(t, stored.PayoutRequestID, sent.ReferenceNumber)
}

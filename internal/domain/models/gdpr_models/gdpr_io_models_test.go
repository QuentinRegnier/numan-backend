package gdpr_models

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteAccountRequestInput_Validate(t *testing.T) {
	t.Run("nil receiver rejected", func(t *testing.T) {
		var in *DeleteAccountRequestInput
		require.Error(t, in.Validate())
	})
	t.Run("missing re-auth rejected", func(t *testing.T) {
		in := &DeleteAccountRequestInput{AcknowledgeDMRetention: true}
		require.Error(t, in.Validate())
	})
	t.Run("missing acknowledge_dm_retention rejected", func(t *testing.T) {
		in := &DeleteAccountRequestInput{PasswordHash: "hashed-pw", AcknowledgeDMRetention: false}
		require.Error(t, in.Validate())
	})
	t.Run("reason too long rejected", func(t *testing.T) {
		in := &DeleteAccountRequestInput{
			PasswordHash:           "hashed-pw",
			AcknowledgeDMRetention: true,
			Reason:                 strings.Repeat("a", 501),
		}
		require.Error(t, in.Validate())
	})
	t.Run("valid with password hash trims fields", func(t *testing.T) {
		in := &DeleteAccountRequestInput{
			PasswordHash:           "  hashed-pw  ",
			AcknowledgeDMRetention: true,
			Reason:                 "  leaving  ",
		}
		require.NoError(t, in.Validate())
		assert.Equal(t, "hashed-pw", in.PasswordHash)
		assert.Equal(t, "leaving", in.Reason)
	})
	t.Run("valid with 2FA code", func(t *testing.T) {
		in := &DeleteAccountRequestInput{
			TwoFactorCode:          "123456",
			AcknowledgeDMRetention: true,
		}
		require.NoError(t, in.Validate())
	})
}

func TestCancelDeletionInput_Validate(t *testing.T) {
	var nilIn *CancelDeletionInput
	require.NoError(t, nilIn.Validate())

	ok := &CancelDeletionInput{Reason: "  changed my mind  "}
	require.NoError(t, ok.Validate())
	assert.Equal(t, "changed my mind", ok.Reason)

	tooLong := &CancelDeletionInput{Reason: strings.Repeat("x", 501)}
	require.Error(t, tooLong.Validate())
}

func TestAdminForceErasureInput_Validate(t *testing.T) {
	var nilIn *AdminForceErasureInput
	require.Error(t, nilIn.Validate())

	require.Error(t, (&AdminForceErasureInput{UserID: 0, LegalBasisRef: "ART17-1"}).Validate())
	require.Error(t, (&AdminForceErasureInput{UserID: 42, LegalBasisRef: "   "}).Validate())
	require.Error(t, (&AdminForceErasureInput{UserID: 42, LegalBasisRef: "ART17-1", Reason: strings.Repeat("r", 1001)}).Validate())

	valid := &AdminForceErasureInput{UserID: 42, LegalBasisRef: "  ART17-2026-001  ", Reason: "  CNIL request  "}
	require.NoError(t, valid.Validate())
	assert.Equal(t, "ART17-2026-001", valid.LegalBasisRef)
	assert.Equal(t, "CNIL request", valid.Reason)
}

func TestAdminRequisitionExportInput_Validate(t *testing.T) {
	var nilIn *AdminRequisitionExportInput
	require.Error(t, nilIn.Validate())

	require.Error(t, (&AdminRequisitionExportInput{LegalBasisRef: "REQ-1"}).Validate())
	require.Error(t, (&AdminRequisitionExportInput{UserID: 42}).Validate())
	require.Error(t, (&AdminRequisitionExportInput{UserID: 42, LegalBasisRef: "REQ-1", FromMs: 200, ToMs: 100}).Validate())
	require.Error(t, (&AdminRequisitionExportInput{UserID: 42, LegalBasisRef: "REQ-1", LogsLimit: 10001}).Validate())

	require.NoError(t, (&AdminRequisitionExportInput{UserID: 42, LegalBasisRef: "REQ-2026-99", FromMs: 100, ToMs: 200, LogsLimit: 500}).Validate())
	require.NoError(t, (&AdminRequisitionExportInput{Email: "  alice@example.com  ", LegalBasisRef: "REQ-2026-99"}).Validate())
}

func TestAdminReplayErasuresInput_Validate(t *testing.T) {
	var nilIn *AdminReplayErasuresInput
	require.Error(t, nilIn.Validate())

	require.Error(t, (&AdminReplayErasuresInput{SinceMs: 0, LegalBasisRef: "DR-1"}).Validate())
	require.Error(t, (&AdminReplayErasuresInput{SinceMs: 1700000000000, LegalBasisRef: "  "}).Validate())

	valid := &AdminReplayErasuresInput{SinceMs: 1700000000000, LegalBasisRef: "  DR-INCIDENT-42  ", DryRun: true}
	require.NoError(t, valid.Validate())
	assert.Equal(t, "DR-INCIDENT-42", valid.LegalBasisRef)
}

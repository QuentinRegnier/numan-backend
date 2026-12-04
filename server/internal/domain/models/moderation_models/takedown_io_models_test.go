package moderation_models_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSevereIllicitCategory(t *testing.T) {
	assert.True(t, moderation_models.IsSevereIllicitCategory("terrorism"))
	assert.True(t, moderation_models.IsSevereIllicitCategory(" CSAM "))
	assert.True(t, moderation_models.IsSevereIllicitCategory("hate_speech"))
	assert.True(t, moderation_models.IsSevereIllicitCategory("severe_harassment"))
	assert.True(t, moderation_models.IsSevereIllicitCategory("threat_to_life"))
	assert.False(t, moderation_models.IsSevereIllicitCategory("spam"))
	assert.False(t, moderation_models.IsSevereIllicitCategory(""))
}

func TestTakedownContentInputValidate(t *testing.T) {
	valid := moderation_models.TakedownContentInput{
		TargetType:  variables.ReportTargetPost,
		TargetID:    12345,
		Reason:      "Contenu manifestement illicite",
		DSACategory: "hate_speech",
	}
	require.NoError(t, valid.Validate())

	badType := valid
	badType.TargetType = variables.ReportTargetUser
	assert.Error(t, badType.Validate())

	badID := valid
	badID.TargetID = 0
	assert.Error(t, badID.Validate())

	badReason := valid
	badReason.Reason = "   "
	assert.Error(t, badReason.Validate())
}

func TestPHAROSAndLegalHoldModelsValidate(t *testing.T) {
	pharos := moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      999,
		LegalBasisRef: "PHAROS-2026-0042",
		LogsLimit:     200,
	}
	require.NoError(t, pharos.Validate())
	pharos.LegalBasisRef = ""
	assert.Error(t, pharos.Validate())

	createHold := moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetMessage,
		TargetID:   888,
		Reason:     "Réquisition judiciaire TGI Paris",
		CaseRef:    "REQ-2026-101",
	}
	require.NoError(t, createHold.Validate())
	createHold.CaseRef = ""
	assert.Error(t, createHold.Validate())

	releaseHold := moderation_models.ReleaseLegalHoldInput{
		HoldID:        777,
		LegalBasisRef: "MAINLEVEE-2026-101",
	}
	require.NoError(t, releaseHold.Validate())
	releaseHold.HoldID = 0
	assert.Error(t, releaseHold.Validate())
}

package compliance_models_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientMetaAndNormalization(t *testing.T) {
	assert.Equal(t, "0.0.0.0", compliance_models.NormalizeClientIP(""))
	assert.Equal(t, "0.0.0.0", compliance_models.NormalizeClientIP("not-an-ip"))
	assert.Equal(t, "192.0.2.42", compliance_models.NormalizeClientIP("192.0.2.42:54321"))
	assert.Equal(t, "2001:db8::1", compliance_models.NormalizeClientIP("[2001:db8::1]:443"))

	h := compliance_models.HashUserAgent("NumanApp/2.0 (iOS)")
	assert.Len(t, h, 64)
	assert.Equal(t, h, compliance_models.HashUserAgent("  NumanApp/2.0 (iOS)  "))
	assert.Empty(t, compliance_models.HashUserAgent("   "))

	defaultMeta := compliance_models.ClientMetaFromContext(context.Background())
	assert.Equal(t, "0.0.0.0", defaultMeta.IP)
	assert.Equal(t, 0, defaultMeta.SourcePort)

	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:            "198.51.100.7",
		SourcePort:    51234,
		UserAgentHash: h,
	})
	extracted := compliance_models.ClientMetaFromContext(ctx)
	assert.Equal(t, "198.51.100.7", extracted.IP)
	assert.Equal(t, 51234, extracted.SourcePort)
	assert.Equal(t, h, extracted.UserAgentHash)
}

func TestLCENActivityLogPayloadValidate(t *testing.T) {
	valid := compliance_models.LCENActivityLogPayload{
		ID:         1001,
		UserID:     42,
		SessionID:  99,
		IPAddr:     "203.0.113.5:41234",
		SourcePort: 41234,
		ActionType: compliance_models.LCENActionCreate,
		EntityType: compliance_models.LCENEntityPost,
		EntityID:   5001,
		OccurredAt: 1700000000000,
	}
	require.NoError(t, valid.Validate())
	assert.Equal(t, "203.0.113.5", valid.IPAddr)

	badAction := valid
	badAction.ActionType = 99
	assert.Error(t, badAction.Validate())

	badPort := valid
	badPort.SourcePort = 70000
	assert.Error(t, badPort.Validate())

	badTS := valid
	badTS.OccurredAt = 0
	assert.Error(t, badTS.Validate())
}

func TestVaultModelsValidate(t *testing.T) {
	audit := compliance_models.VaultAccessAuditPayload{
		ID:            1,
		ActorUserID:   10,
		ActorIP:       "10.0.0.5",
		Action:        compliance_models.AuditActionExportRequisition,
		TargetType:    compliance_models.LCENEntityUser,
		TargetID:      42,
		LegalBasisRef: "REQ-2026-TJ-PARIS-001",
		CreatedAt:     1700000000000,
	}
	require.NoError(t, audit.Validate())

	badAudit := audit
	badAudit.LegalBasisRef = "   "
	assert.Error(t, badAudit.Validate())

	vaultRec := compliance_models.LCENIdentityVaultRecord{
		UserID:           42,
		EmailSHA256:      "abcd",
		KeyVersion:       1,
		ClosedAt:         1700000000000,
		AccountExpiresAt: 1731536000000,
		CivilExpiresAt:   1857680000000,
	}
	require.NoError(t, vaultRec.Validate())

	erasure := compliance_models.ErasureRequestRecord{
		ID:          77,
		UserID:      42,
		EmailSHA256: "abcd",
		RequestType: compliance_models.ErasureTypeUserSelf,
		State:       compliance_models.ErasureStateGracePeriod,
	}
	require.NoError(t, erasure.Validate())
}

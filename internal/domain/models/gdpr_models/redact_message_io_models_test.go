package gdpr_models

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminRedactMessageInput_Validate(t *testing.T) {
	var nilIn *AdminRedactMessageInput
	require.Error(t, nilIn.Validate())

	require.Error(t, (&AdminRedactMessageInput{ConversationID: 0, MessageID: 1, LegalBasisRef: "ART17", RedactMode: RedactModeContent}).Validate())
	require.Error(t, (&AdminRedactMessageInput{ConversationID: 1, MessageID: 0, LegalBasisRef: "ART17", RedactMode: RedactModeContent}).Validate())
	require.Error(t, (&AdminRedactMessageInput{ConversationID: 1, MessageID: 2, LegalBasisRef: "  ", RedactMode: RedactModeContent}).Validate())
	require.Error(t, (&AdminRedactMessageInput{ConversationID: 1, MessageID: 2, LegalBasisRef: strings.Repeat("a", 257), RedactMode: RedactModeContent}).Validate())
	require.Error(t, (&AdminRedactMessageInput{ConversationID: 1, MessageID: 2, LegalBasisRef: "ART17", RedactMode: "INVALID"}).Validate())

	in1 := &AdminRedactMessageInput{
		ConversationID:   10,
		MessageID:        20,
		LegalBasisRef:    "  DPO-ART17-2026-42  ",
		RedactMode:       "  redact_content ",
		PurgeAttachments: true,
	}
	require.NoError(t, in1.Validate())
	assert.Equal(t, "DPO-ART17-2026-42", in1.LegalBasisRef)
	assert.Equal(t, RedactModeContent, in1.RedactMode)

	in2 := &AdminRedactMessageInput{
		ConversationID: 10,
		MessageID:      20,
		LegalBasisRef:  "DPO-ART17-2026-43",
		RedactMode:     "hard_delete_message",
	}
	require.NoError(t, in2.Validate())
	assert.Equal(t, RedactModeHardDelete, in2.RedactMode)
}

package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/QuentinRegnier/numan-backend/admin/service"
	"github.com/QuentinRegnier/numan-backend/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/internal/pkg/logger"
)

func main() {
	ctx := context.Background()
	logger.InitLogger()
	defer logger.CloseLogger()

	if len(os.Args) < 2 {
		if _, err := fmt.Fprintln(os.Stdout, "❌ Usage: go run cmd/admin/main.go <image.avif>"); err != nil {
			numan_log.Error(ctx).Err(err).Msg("Impossible d'écrire le message d'usage sur stdout")
		}
		logger.CloseLogger()
		os.Exit(1)
	}

	if err := runForensicCLI(ctx, os.Args[1], os.Stdout); err != nil {
		numan_log.Fatal(ctx).Err(err).Str("image_path", os.Args[1]).Msg("❌ Échec de l'analyse forensique")
	}
}

func runForensicCLI(ctx context.Context, imagePath string, out io.Writer) error {
	// Lecture du fichier en RAM (Respect de la règle Zero Disk après lecture)
	fileData, err := os.ReadFile(imagePath)
	if err != nil {
		return numan_error.NewBadRequest(numan_error.CodeFileReadError, "Erreur lecture fichier", err)
	}

	if _, err := fmt.Fprintln(out, "🔍 Analyse forensique en cours (Algorithme DCT)..."); err != nil {
		numan_log.Warn(ctx).Err(err).Msg("Impossible d'écrire la progression forensique sur stdout")
		return numan_error.NewInternal(err)
	}

	// L'appel utilise bien le fichier forensic_service.go !
	report, err := service.ExtractForensicData(fileData)
	if err != nil {
		if appErr, isAppErr := numan_error.AsAppError(err); isAppErr {
			// Error already wrapped by service.ExtractForensicData; propagate it without wrapping again.
			return appErr
		}
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Échec de l'extraction forensique", err)
	}

	return displayReport(out, report)
}

func displayReport(out io.Writer, r *service.WatermarkReport) error {
	if r == nil {
		return numan_error.NewInternal(numan_error.New("watermark report is nil"))
	}
	reportText := fmt.Sprintf(
		"\n==================================================\n"+
			"🚨 RÉSULTAT DE L'INVESTIGATION\n"+
			"==================================================\n"+
			"📸 Auteur Original : %s\n"+
			"📝 ID du Post      : %s\n"+
			"🕵️  COUPABLE (User) : %s\n"+
			"⏰ Date du vol     : %s\n"+
			"==================================================\n",
		r.OriginalAuthorID,
		r.PostID,
		r.CulpritID,
		r.LeakTimestamp.Format("02/01/2006 à 15:04:05"),
	)
	if _, err := io.WriteString(out, reportText); err != nil {
		return numan_error.NewInternal(err)
	}
	return nil
}

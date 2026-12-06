package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/admin/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	pgrepo "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
)

func main() {
	ctx := context.Background()
	logger.InitLogger()
	defer logger.CloseLogger()

	if len(os.Args) < 2 {
		if _, err := fmt.Fprintln(os.Stdout, "❌ Usage: cd server && go run ./cmd/admin <image.avif>"); err != nil {
			numan_log.Error(ctx).Err(err).Msg("admin_cli_stdout_write_failed")
		}
		logger.CloseLogger()
		os.Exit(1)
	}

	var lookupFn service.DeliveryLookupFn
	if strings.TrimSpace(os.Getenv("DB_DSN")) != "" {
		if err := infradb.InitPostgres(); err != nil {
			numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepPostgres).Msg("admin_cli_postgres_init_failed")
		}
		defer func() {
			if errClose := infradb.ClosePostgres(); errClose != nil {
				numan_log.Warn(ctx).Err(errClose).Dep(numan_log.DepPostgres).Msg("admin_cli_postgres_close_failed")
			}
		}()
		lookupFn = pgrepo.FuncGetWatermarkDeliveryByID
	}

	if err := runForensicCLIWithLookup(ctx, os.Args[1], os.Stdout, lookupFn); err != nil {
		numan_log.Fatal(ctx).Err(err).Str("image_path", os.Args[1]).Msg("admin_cli_forensic_analysis_failed")
	}
}

func runForensicCLI(ctx context.Context, imagePath string, out io.Writer) error {
	return runForensicCLIWithLookup(ctx, imagePath, out, nil)
}

func runForensicCLIWithLookup(ctx context.Context, imagePath string, out io.Writer, lookupFn service.DeliveryLookupFn) error {
	// Lecture du fichier en RAM (Respect de la règle Zero Disk après lecture)
	fileData, err := os.ReadFile(imagePath)
	if err != nil {
		return numan_error.NewBadRequest(numan_error.CodeFileReadError, "Erreur lecture fichier", err)
	}

	if _, err := fmt.Fprintln(out, "🔍 Analyse forensique en cours (Algorithme DCT / BCH5 61-bit + fallback legacy)..."); err != nil {
		numan_log.Warn(ctx).Err(err).Msg("admin_cli_progress_write_failed")
		return numan_error.NewInternal(err)
	}

	report, err := service.ExtractAndResolveForensicData(ctx, fileData, lookupFn)
	if err != nil {
		if appErr, isAppErr := numan_error.AsAppError(err); isAppErr {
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

	var reportText string
	if r.FormatVersion >= 2 && r.WatermarkID > 0 {
		tsStr := "N/A (résolution PostgreSQL requise via DB_DSN)"
		if !r.LeakTimestamp.IsZero() {
			tsStr = r.LeakTimestamp.Format("02/01/2006 à 15:04:05")
		}
		reportText = fmt.Sprintf(
			"\n==================================================\n"+
				"🚨 RÉSULTAT DE L'INVESTIGATION (Format v%d BCH5)\n"+
				"==================================================\n"+
				"🆔 Watermark ID    : %d (bits corrigés: %d)\n"+
				"🎞️  Media ID        : %d (%s)\n"+
				"📸 Auteur Original : %s\n"+
				"📝 Contexte        : type=%d id=%d (Post/Conv: %s)\n"+
				"🕵️  COUPABLE (User) : %s\n"+
				"🌍 Datacenter      : %s\n"+
				"⏰ Date livraison  : %s\n"+
				"==================================================\n",
			r.FormatVersion,
			r.WatermarkID,
			r.CorrectedBits,
			r.MediaID,
			r.MediaVersionOrETag,
			r.OriginalAuthorID,
			r.ContextType,
			r.ContextID,
			r.PostID,
			r.CulpritID,
			r.DatacenterID,
			tsStr,
		)
	} else {
		reportText = fmt.Sprintf(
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
	}
	if _, err := io.WriteString(out, reportText); err != nil {
		return numan_error.NewInternal(err)
	}
	return nil
}

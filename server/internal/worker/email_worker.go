package worker

import (
	"bytes"
	"context"
	json "github.com/goccy/go-json"
	"html/template"
	"os"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/email_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/templates"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/wneessen/go-mail"
)

// ############################################################################
// # WORKER : EMAIL DISPATCHER (MTA CLIENT)
// ############################################################################

// startEmailWorker écoute la file Redis et expédie les emails de manière asynchrone.
func startEmailWorker(ctx context.Context) {
	numan_log.Info(ctx).Worker("email").Msg("email_worker_started")

	// Timeout de sécurité pour le BLPop (similaire au Push Worker)
	blpopTimeout := 5 * time.Second

	for {
		select {
		case <-ctx.Done():
			numan_log.Info(ctx).Worker("email").Msg("email_worker_stopped")
			return // Arrêt gracieux commandé par le manager
		default:
			// Dépilement bloquant sur la queue email
			rawJob, errPop := repoRedis.BLPopOnCore(ctx, variables.EmailWorkerQueueName, blpopTimeout)
			if errPop != nil {
				continue // File vide ou timeout atteint, on reboucle
			}

			var payload email_models.EmailPayload
			if errUnmarshal := json.Unmarshal([]byte(rawJob), &payload); errUnmarshal == nil {
				processEmailJob(ctx, payload)
			} else {
				numan_log.Error(ctx).Err(errUnmarshal).Worker("email").Dep(numan_log.DepRedis).Msg("email_job_unmarshal_failed")
			}
		}
	}
}

// processEmailJob orchestre la fusion du template et l'envoi SMTP.
func processEmailJob(ctx context.Context, payload email_models.EmailPayload) {
	// 1. Compilation du Template HTML
	htmlBody, errTpl := parseTemplate(payload.TemplateName, payload.Data)
	if errTpl != nil {
		numan_log.Error(ctx).Err(errTpl).Worker("email").Str("template", payload.TemplateName).Msg("email_template_compile_failed")
		return
	}

	// 2. Expédition SMTP
	errSmtp := sendEmail(ctx, htmlBody, payload)
	if errSmtp != nil {
		numan_log.Error(ctx).Err(errSmtp).Worker("email").Dep(numan_log.DepSMTP).Str("recipient", payload.RecipientEmail).Str("template", payload.TemplateName).Msg("email_smtp_send_failed")
	} else {
		numan_log.Info(ctx).Worker("email").Dep(numan_log.DepSMTP).Str("recipient", payload.RecipientEmail).Str("template", payload.TemplateName).Msg("email_sent")
	}
}

// parseTemplate fusionne le layout maître, le template spécifique et les données dynamiques.
func parseTemplate(templateName string, data map[string]any) (string, error) {
	// Ajout automatique de l'année pour le footer
	if data == nil {
		data = make(map[string]any)
	}
	data["Year"] = domain.NowTime().Year()

	// ParseFS charge les fichiers directement depuis la RAM (Embedded FS)
	tpl, err := template.ParseFS(templates.EmailFS, "emails/layout.html", "emails/"+templateName+".html")
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	// Remplacer "layout" par "layout.html" :
	if err := tpl.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		return "", err
	}

	return buf.String(), nil
}

// sendEmail construit le message MIME et initie la connexion TCP vers le serveur SMTP.
func sendEmail(ctx context.Context, htmlBody string, payload email_models.EmailPayload) error {
	host := os.Getenv("SMTP_HOST")
	portStr := os.Getenv("SMTP_PORT")
	fromAddr := os.Getenv("SMTP_FROM_ADDRESS")
	user := os.Getenv("SMTP_USER")
	pass := os.Getenv("SMTP_PASSWORD")

	port, err := strconv.Atoi(portStr)
	if err != nil || port == 0 {
		port = 2525 // Fallback par défaut (K8s)
	}

	// 1. Construction du Message
	msg := mail.NewMsg()
	if err := msg.From(fromAddr); err != nil {
		return err
	}
	if err := msg.To(payload.RecipientEmail); err != nil {
		return err
	}
	msg.Subject(payload.Subject)
	msg.SetBodyString(mail.TypeTextHTML, htmlBody)

	// 2. Configuration du Client SMTP
	options := []mail.Option{
		mail.WithPort(port),
		mail.WithTLSPolicy(mail.TLSOpportunistic), // STARTTLS si disponible (Maddy), sinon clair (Mailpit local)
	}

	// Si l'authentification est requise (SMTP_USER défini)
	if user != "" && pass != "" {
		options = append(options, mail.WithSMTPAuth(mail.SMTPAuthPlain), mail.WithUsername(user), mail.WithPassword(pass))
	}

	client, err := mail.NewClient(host, options...)
	if err != nil {
		return err
	}

	// 3. Connexion et Expédition
	return client.DialAndSendWithContext(ctx, msg)
}

package logger

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/diode"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Log est l'instance globale thread-safe que toute l'application utilisera.
var Log zerolog.Logger

// On garde une référence globale vers le writer asynchrone pour pouvoir le fermer proprement.
var (
	loggerMu       sync.Mutex
	asyncWriter    diode.Writer
	hasAsyncWriter bool
	currentOutput  io.Writer = os.Stdout
	currentLevel             = zerolog.InfoLevel
	serviceRole    string
	datacenterID   string
)

// shouldLogToFile détermine si la rotation de logs sur disque (Lumberjack) doit être activée.
// En production/Kubernetes (readOnlyRootFilesystem: true, GIN_MODE=release ou LOG_TO_FILE=false),
// on loggue uniquement sur stdout (principe 12-Factor) afin de ne jamais tenter d'écrire sur disque.
func shouldLogToFile() bool {
	if raw := strings.TrimSpace(os.Getenv("LOG_TO_FILE")); raw != "" {
		return strings.EqualFold(raw, "true") || raw == "1"
	}
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("GIN_MODE")), "release")
}

// writeStderrDiagnostic écrit un message de secours sur stderr lorsque le logger principal
// ne peut pas être invoqué (perte diode, fermeture, ou contrainte de cycle d'import avec numan_log).
func writeStderrDiagnostic(format string, args ...any) {
	if _, err := fmt.Fprintf(os.Stderr, format, args...); err != nil {
		// Impossible d'écrire sur stderr (fd fermé/indisponible) : on évite tout panic dans l'infra de logs.
		return
	}
}

// parseLogLevel parses LOG_LEVEL (debug, info, warn, error) and defaults to info.
func parseLogLevel(raw string) zerolog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return zerolog.DebugLevel
	case "warn", "warning":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	case "info", "":
		return zerolog.InfoLevel
	default:
		return zerolog.InfoLevel
	}
}

// buildLogger constructs the configured zerolog.Logger with level sampling
// (never sampling Error/Fatal), global service metadata tags, and caller frame skip
// accounting for numan_log.LogBuilder.
func buildLogger(output io.Writer, level zerolog.Level, role, dc string) zerolog.Logger {
	burstSampler := &zerolog.BurstSampler{
		Burst:       50,
		Period:      1 * time.Second,
		NextSampler: &zerolog.BasicSampler{N: 100},
	}
	levelSampler := zerolog.LevelSampler{
		DebugSampler: burstSampler,
		InfoSampler:  burstSampler,
		WarnSampler:  burstSampler,
		ErrorSampler: nil, // 100% of ERROR and FATAL logs are always emitted.
	}

	zerolog.TimeFieldFormat = time.RFC3339Nano

	ctxBuilder := zerolog.New(output).
		Level(level).
		Sample(levelSampler).
		With().
		Timestamp().
		Str("service", "numan-backend")

	if role != "" {
		ctxBuilder = ctxBuilder.Str("server_role", role)
	}
	if dc != "" {
		ctxBuilder = ctxBuilder.Str("datacenter", dc)
	}

	return ctxBuilder.
		CallerWithSkipFrameCount(zerolog.CallerSkipFrameCount + 1).
		Logger()
}

// SetServiceMeta attaches immutable service identity tags (server_role, datacenter)
// to the global logger at startup without duplicating fields.
func SetServiceMeta(role, dc string) {
	loggerMu.Lock()
	defer loggerMu.Unlock()

	serviceRole = strings.TrimSpace(role)
	datacenterID = strings.TrimSpace(dc)
	if currentOutput == nil {
		currentOutput = os.Stdout
	}
	Log = buildLogger(currentOutput, currentLevel, serviceRole, datacenterID)
}

func InitLogger() {
	loggerMu.Lock()
	defer loggerMu.Unlock()

	var output io.Writer = os.Stdout
	hasAsyncWriter = false

	if shouldLogToFile() {
		logPath := strings.TrimSpace(os.Getenv("LOG_FILE_PATH"))
		if logPath == "" {
			logPath = "logs/numan.log"
		}

		// 1. Log rotation (Lumberjack — dev / opt-in only)
		fileLogger := &lumberjack.Logger{
			Filename:   logPath,
			MaxSize:    50,
			MaxBackups: 5,
			MaxAge:     28,
			Compress:   true,
		}

		// 2. Buffered asynchronous file writer (Diode)
		asyncWriter = diode.NewWriter(fileLogger, 10000, 10*time.Millisecond, func(missed int) {
			writeStderrDiagnostic("logger_diode_dropped missed=%d\n", missed)
		})
		hasAsyncWriter = true
		output = zerolog.MultiLevelWriter(os.Stdout, asyncWriter)
	}

	currentOutput = output
	currentLevel = parseLogLevel(os.Getenv("LOG_LEVEL"))
	Log = buildLogger(currentOutput, currentLevel, serviceRole, datacenterID)
}

// CloseLogger flushes the asynchronous file buffer and stops its goroutine when file output is enabled.
func CloseLogger() {
	loggerMu.Lock()
	defer loggerMu.Unlock()

	if !hasAsyncWriter {
		return
	}
	hasAsyncWriter = false

	if err := asyncWriter.Close(); err != nil {
		writeStderrDiagnostic("logger_async_writer_close_failed err=%v\n", err)
	}
}

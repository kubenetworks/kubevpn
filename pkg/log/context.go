package log

import (
	"context"

	log "github.com/sirupsen/logrus"
)

// FieldConnID is the context field key for the VPN connection ID. The server log format renders
// it as "connID=xxxx", and log readers use the same key for whole-token connection filtering.
const FieldConnID = "connID"

// FieldTun is the context field key for the TUN device name. Set on the data-plane context by the
// core TunHandler; the server log format renders it as a "tun=utunX" field (via GenStr), which lets
// `kubevpn logs --tun utunX` filter a connection's data-plane lines out of the shared log file.
const FieldTun = "tun"

// G is a shorthand for [GetLogger].
//
// We may want to define this locally to a package to get package tagged log
// messages.
var G = GetLogger

// L is an alias for the standard logger.
var L = InitLoggerForServer()

type loggerKey struct{}

type loggerValue struct {
	logger *log.Logger
}

// WithLogger returns a new context with the provided logger. Use in
// combination with logger.WithField(s) for great effect.
func WithLogger(ctx context.Context, logger *log.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, &loggerValue{logger: logger})
}

// WithoutLogger removes the logger from the context, causing subsequent calls to fall back to the default logger.
func WithoutLogger(ctx context.Context) context.Context {
	if logger := ctx.Value(loggerKey{}); logger != nil {
		logger.(*loggerValue).logger = nil
	}
	return ctx
}

// getLogger retrieves the current logger from the context. If no logger is
// available, the default logger is returned.
func getLogger(ctx context.Context) *log.Logger {
	if logger := ctx.Value(loggerKey{}); logger != nil && logger.(*loggerValue).logger != nil {
		return logger.(*loggerValue).logger
	}
	return L
}

// IsDebugEnabled reports whether the logger bound to ctx records at Debug level. Use this to
// guard expensive debug-only work (e.g. per-packet parsing) instead of the global config.Debug
// flag: the daemon's per-RPC logger always writes the file at Debug regardless of the CLI's
// --debug, so this stays true in the daemon (the file is a full record) while the StreamHook
// independently decides what reaches the CLI. In the CLI/server process the logger level follows
// --debug, so the guard still skips the work when debug is off.
func IsDebugEnabled(ctx context.Context) bool {
	return getLogger(ctx).IsLevelEnabled(log.DebugLevel)
}

type fieldsKey struct{}

// WithFields 将指定的字段添加到 context 中，这些字段会在后续从 context 获取 logger 时自动添加
func WithFields(ctx context.Context, fields map[string]any) context.Context {
	existingFields := GetFields(ctx)
	if existingFields == nil {
		return context.WithValue(ctx, fieldsKey{}, fields)
	}

	// 合并字段，新字段会覆盖旧字段
	mergedFields := make(map[string]any)
	for k, v := range existingFields {
		mergedFields[k] = v
	}
	for k, v := range fields {
		mergedFields[k] = v
	}

	return context.WithValue(ctx, fieldsKey{}, mergedFields)
}

// WithField 将单个字段添加到 context 中
func WithField(ctx context.Context, key string, value any) context.Context {
	return WithFields(ctx, map[string]any{key: value})
}

// GetFields 从 context 中获取所有已存储的字段
func GetFields(ctx context.Context) map[string]any {
	if fields := ctx.Value(fieldsKey{}); fields != nil {
		if f, ok := fields.(map[string]any); ok {
			return f
		}
	}
	return nil
}

// StepTitle logs a heading that precedes a group of steps (e.g. "Connecting to
// the cluster ..."). On a TTY the CLI renders it in bold with no spinner and no
// check mark; on non-TTY output it prints plainly. It carries no "in progress"
// or "done" semantics — it is purely a banner.
func StepTitle(ctx context.Context, message string) {
	G(ctx).WithField(stepFieldKey, stepTitle).Info(message)
}

// StepStart logs the beginning of a setup step. On a TTY the CLI renders it as
// an animated spinner line; the text should be present-continuous (e.g.
// "Forwarding ports"). Pair it with StepDone once the step succeeds.
func StepStart(ctx context.Context, message string) {
	G(ctx).WithField(stepFieldKey, stepStart).Info(message)
}

// StepDone logs the successful completion of a step. The CLI finalizes the
// spinner line as " ✓ <message>"; include any data discovered during the step
// (e.g. "Forwarded ports (TCP/UDP/xDS)"). On non-TTY output it prints the line
// plainly with the check mark.
func StepDone(ctx context.Context, format string, args ...any) {
	G(ctx).WithField(stepFieldKey, stepDone).Infof(format, args...)
}

// GetLogger 从 context 中获取 logger，并自动添加 context 中存储的字段
func GetLogger(ctx context.Context) *log.Entry {
	logger := getLogger(ctx)
	fields := GetFields(ctx)

	if len(fields) > 0 {
		return logger.WithFields(fields)
	}

	return log.NewEntry(logger)
}

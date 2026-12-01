// Package observability provides structured logging with fail-closed secret redaction.
package observability

import (
	"fmt"
	"io"
	"os"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Options configures structured logger creation.
type Options struct {
	Level      string
	Format     string
	Output     io.Writer
	RingBuffer *RingBuffer
}

// NewLogger creates a structured zap.Logger wrapped with fail-closed secret redaction.
func NewLogger(opts Options) (*zap.Logger, zap.AtomicLevel, error) {
	levelText := opts.Level
	if levelText == "" {
		levelText = "info"
	}
	var lvl zapcore.Level
	if err := lvl.UnmarshalText([]byte(levelText)); err != nil {
		return nil, zap.AtomicLevel{}, fmt.Errorf("observability: invalid log level: %w", err)
	}
	atomicLvl := zap.NewAtomicLevelAt(lvl)

	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = "ts"
	encCfg.EncodeTime = zapcore.ISO8601TimeEncoder

	var enc zapcore.Encoder
	switch opts.Format {
	case "", "json":
		enc = zapcore.NewJSONEncoder(encCfg)
	case "console":
		enc = zapcore.NewConsoleEncoder(encCfg)
	default:
		return nil, zap.AtomicLevel{}, fmt.Errorf("observability: unsupported log format %q", opts.Format)
	}

	out := opts.Output
	if out == nil {
		out = os.Stderr
	}
	ws := zapcore.Lock(zapcore.AddSync(out))
	if opts.RingBuffer != nil {
		ws = zapcore.NewMultiWriteSyncer(ws, zapcore.AddSync(opts.RingBuffer))
	}
	core := &redactingCore{
		next: zapcore.NewCore(enc, ws, atomicLvl),
	}

	return zap.New(core), atomicLvl, nil
}

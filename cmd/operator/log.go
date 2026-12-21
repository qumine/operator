package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// logFlags are the operator's --zap-* flags, kept from when it logged
// through zap and applied to a log/slog handler.
type logFlags struct {
	devel        bool
	encoder      string
	level        *slog.Level
	stacktrace   *slog.Level
	timeEncoding string
}

// bind defines the flags with zap's names, values and errors.
func (l *logFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&l.devel, "zap-devel", false, "Development Mode defaults(encoder=consoleEncoder,logLevel=Debug,stackTraceLevel=Warn). "+
		"Production Mode defaults(encoder=jsonEncoder,logLevel=Info,stackTraceLevel=Error)")
	fs.Func("zap-encoder", "Zap log encoding (one of 'json' or 'console')", func(v string) error {
		switch strings.ToLower(v) {
		case "json", "console":
			l.encoder = strings.ToLower(v)
			return nil
		}
		return fmt.Errorf("invalid encoder value \"%s\"", v)
	})
	fs.Func("zap-log-level", "Zap Level to configure the verbosity of logging. Can be one of 'debug', 'info', 'error', 'panic'"+
		" or any integer value > 0 which corresponds to custom debug levels of increasing verbosity", func(v string) error {
		if level, ok := levels[strings.ToLower(v)]; ok {
			l.level = &level
			return nil
		}
		// Verbosity n is logr's V(n), slog's level -n; debug lines show
		// from 1 on, as they did with zap.
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("invalid log level \"%s\"", v)
		}
		level := min(slog.LevelDebug, slog.Level(-n))
		l.level = &level
		return nil
	})
	fs.Func("zap-stacktrace-level", "Zap Level at and above which stacktraces are captured (one of 'info', 'error', 'panic').", func(v string) error {
		level, ok := levels[strings.ToLower(v)]
		if !ok || level == slog.LevelDebug {
			return fmt.Errorf("invalid stacktrace level \"%s\"", v)
		}
		l.stacktrace = &level
		return nil
	})
	fs.Func("zap-time-encoding", "Zap time encoding (one of 'epoch', 'millis', 'nanos', 'iso8601', 'rfc3339' or 'rfc3339nano'). By default, slog emits RFC 3339 timestamps.", func(v string) error {
		if _, ok := timeEncodings[strings.ToLower(v)]; !ok {
			return fmt.Errorf("invalid time-encoding value \"%s\"", v)
		}
		l.timeEncoding = strings.ToLower(v)
		return nil
	})
}

// levelPanic is above every level anything logs at.
const levelPanic = slog.LevelError + 4

var levels = map[string]slog.Level{
	"debug": slog.LevelDebug, "info": slog.LevelInfo, "error": slog.LevelError, "panic": levelPanic,
}

var timeEncodings = map[string]func(time.Time) slog.Value{
	"epoch":       func(t time.Time) slog.Value { return slog.Float64Value(float64(t.UnixNano()) / 1e9) },
	"millis":      func(t time.Time) slog.Value { return slog.Float64Value(float64(t.UnixNano()) / 1e6) },
	"nanos":       func(t time.Time) slog.Value { return slog.Int64Value(t.UnixNano()) },
	"iso8601":     func(t time.Time) slog.Value { return slog.StringValue(t.Format("2006-01-02T15:04:05.000Z0700")) },
	"rfc3339":     func(t time.Time) slog.Value { return slog.StringValue(t.Format(time.RFC3339)) },
	"rfc3339nano": func(t time.Time) slog.Value { return slog.StringValue(t.Format(time.RFC3339Nano)) },
}

// handler writes JSON, or text with --zap-devel or --zap-encoder=console,
// at info or debug with --zap-devel, and adds a stack trace from error on,
// or warning with --zap-devel.
func (l *logFlags) handler(w io.Writer) slog.Handler {
	level, stacktrace, encoder := slog.LevelInfo, slog.LevelError, "json"
	if l.devel {
		level, stacktrace, encoder = slog.LevelDebug, slog.LevelWarn, "console"
	}
	if l.level != nil {
		level = *l.level
	}
	if l.stacktrace != nil {
		stacktrace = *l.stacktrace
	}
	encoder = cmp.Or(l.encoder, encoder)
	opts := &slog.HandlerOptions{Level: level}
	if encode := timeEncodings[l.timeEncoding]; encode != nil {
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				a.Value = encode(a.Value.Time())
			}
			return a
		}
	}
	var h slog.Handler = slog.NewJSONHandler(w, opts)
	if encoder == "console" {
		h = slog.NewTextHandler(w, opts)
	}
	return stacks{Handler: h, level: stacktrace}
}

// stacks adds the stack of the logging goroutine, from the logging call
// out, to records at or above level.
type stacks struct {
	slog.Handler
	level slog.Level
}

func (h stacks) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= h.level {
		r = r.Clone()
		r.AddAttrs(slog.String("stacktrace", stack(r.PC)))
	}
	return h.Handler.Handle(ctx, r)
}

func (h stacks) WithAttrs(attrs []slog.Attr) slog.Handler {
	return stacks{Handler: h.Handler.WithAttrs(attrs), level: h.level}
}

func (h stacks) WithGroup(name string) slog.Handler {
	return stacks{Handler: h.Handler.WithGroup(name), level: h.level}
}

// stack formats the calling goroutine's stack from the frame of pc on, or
// all of it when pc is not on it.
func stack(pc uintptr) string {
	pcs := make([]uintptr, 64)
	pcs = pcs[:runtime.Callers(2, pcs)]
	for i, p := range pcs {
		if p == pc {
			pcs = pcs[i:]
			break
		}
	}
	var b strings.Builder
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		fmt.Fprintf(&b, "%s\n\t%s:%d", f.Function, f.File, f.Line)
		if !more {
			return b.String()
		}
		b.WriteByte('\n')
	}
}

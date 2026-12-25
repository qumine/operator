package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
)

// logFlags are the operator's logging flags. They have the names and values
// of zap's, and configure a log/slog handler.
type logFlags struct {
	level   slog.Level // info unless set
	console bool
}

func (l *logFlags) bind(fs *flag.FlagSet) {
	fs.Func("zap-encoder", "Log encoding, 'json' or 'console' (default json)", func(v string) error {
		switch strings.ToLower(v) {
		case "json", "console":
			l.console = strings.EqualFold(v, "console")
			return nil
		}
		return fmt.Errorf("invalid encoder value %q", v)
	})
	fs.Func("zap-log-level", "Log level, one of 'debug', 'info', 'error', 'panic' or an integer > 0 for debug logs of that verbosity (default info)", func(v string) error {
		if level, ok := levels[strings.ToLower(v)]; ok {
			l.level = level
			return nil
		}
		// Verbosity n is logr's V(n), slog's level -n; debug lines show
		// from 1 on.
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("invalid log level %q", v)
		}
		l.level = min(slog.LevelDebug, slog.Level(-n))
		return nil
	})
}

var levels = map[string]slog.Level{
	"debug": slog.LevelDebug, "info": slog.LevelInfo, "error": slog.LevelError,
	// Above every level anything logs at.
	"panic": slog.LevelError + 4,
}

// handler writes JSON, or text with --zap-encoder=console, and adds a stack
// trace to errors.
func (l *logFlags) handler(w io.Writer) slog.Handler {
	opts := &slog.HandlerOptions{Level: l.level}
	if l.console {
		return stacks{slog.NewTextHandler(w, opts)}
	}
	return stacks{slog.NewJSONHandler(w, opts)}
}

// stacks adds the stack of the logging goroutine, from the logging call
// out, to errors.
type stacks struct{ slog.Handler }

func (h stacks) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		r = r.Clone()
		r.AddAttrs(slog.String("stacktrace", stack(r.PC)))
	}
	return h.Handler.Handle(ctx, r)
}

func (h stacks) WithAttrs(attrs []slog.Attr) slog.Handler {
	return stacks{h.Handler.WithAttrs(attrs)}
}

func (h stacks) WithGroup(name string) slog.Handler {
	return stacks{h.Handler.WithGroup(name)}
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

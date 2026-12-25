package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// Deployments set the logging flags through the chart's extraArgs, where a
// value the operator no longer takes keeps it from starting.
func TestLogFlags(t *testing.T) {
	for _, tt := range []struct {
		args    string
		console bool
		lowest  slog.Level // the lowest level logged
		invalid bool
	}{
		{args: "", lowest: slog.LevelInfo},
		{args: "--zap-encoder=json --zap-log-level=info", lowest: slog.LevelInfo},
		{args: "--zap-encoder=console", console: true, lowest: slog.LevelInfo},
		{args: "--zap-log-level=debug", lowest: slog.LevelDebug},
		{args: "--zap-log-level=1", lowest: slog.LevelDebug},
		{args: "--zap-log-level=5", lowest: -5},
		{args: "--zap-log-level=ERROR", lowest: slog.LevelError},
		{args: "--zap-log-level=panic", lowest: slog.LevelError + 4},
		{args: "--zap-log-level=0", invalid: true},
		{args: "--zap-log-level=loud", invalid: true},
		{args: "--zap-encoder=xml", invalid: true},
	} {
		t.Run(tt.args, func(t *testing.T) {
			var l logFlags
			fs := flag.NewFlagSet("operator", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			l.bind(fs)
			if err := fs.Parse(strings.Fields(tt.args)); (err != nil) != tt.invalid {
				t.Fatalf("parsing: %v", err)
			}
			if tt.invalid {
				return
			}
			var out bytes.Buffer
			log := slog.New(l.handler(&out)).With("server", "srv")
			for level := slog.Level(-6); level <= slog.LevelError+4; level++ {
				out.Reset()
				log.Log(t.Context(), level, "hello")
				line := out.String()
				if logged := line != ""; logged != (level >= tt.lowest) {
					t.Errorf("logged at %v: %v", level, logged)
				} else if !logged {
					continue
				}
				if json.Valid(out.Bytes()) == tt.console {
					t.Errorf("the wrong encoding: %s", line)
				}
				if strings.Contains(line, "stacktrace") != (level >= slog.LevelError) {
					t.Errorf("only errors have a stack trace: %s", line)
				}
			}
		})
	}
}

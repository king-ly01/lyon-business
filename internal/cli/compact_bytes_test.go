package cli

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestCompactBytesParsing(t *testing.T) {
	setupEnv(t, "en")
	for _, tc := range []struct {
		args []string
		want int
	}{
		{nil, 0},
		{[]string{"--compact-bytes", "0"}, 0},
		{[]string{"--compact-bytes", "4096"}, 4096},
		{[]string{"--compact-bytes=786432"}, 786432},
		{[]string{"-p", "continue", "--compact-bytes", "2048"}, 2048},
	} {
		var stderr bytes.Buffer
		opts, code, done := parseFlags(tc.args, io.Discard, &stderr)
		if done || code != 0 || opts.CompactBytes != tc.want || stderr.Len() != 0 {
			t.Errorf("%v: CompactBytes=%d code=%d done=%v stderr=%q, want %d", tc.args, opts.CompactBytes, code, done, stderr.String(), tc.want)
		}
	}
	// A negative value parses as an integer, so only the explicit check rejects it.
	for _, args := range [][]string{
		{"--compact-bytes", "-1"},
		{"--compact-bytes=-1"},
		{"--compact-bytes", "-4096"},
		{"-p", "continue", "--compact-bytes=-1"},
		{"--runtime-info", "--compact-bytes", "-1"},
	} {
		var stderr bytes.Buffer
		_, code, done := parseFlags(args, io.Discard, &stderr)
		if !done || code != 2 || !strings.Contains(stderr.String(), "--compact-bytes must be non-negative") {
			t.Errorf("%v: code=%d done=%v stderr=%q, want exit 2 rejecting the negative value", args, code, done, stderr.String())
		}
	}
	for _, args := range [][]string{
		{"--compact-bytes"},
		{"--compact-bytes", "abc"},
		{"--compact-bytes=1.5"},
	} {
		var stderr bytes.Buffer
		_, code, done := parseFlags(args, io.Discard, &stderr)
		if !done || code != 2 || !strings.Contains(stderr.String(), "compact-bytes") {
			t.Errorf("%v: code=%d done=%v stderr=%q, want exit 2 with a flag error", args, code, done, stderr.String())
		}
	}
}

func TestCompactBytesHelp(t *testing.T) {
	for _, tc := range []struct{ lang, flag, want string }{
		{"en", "--help", "Auto-compact above N bytes (0 uses the default budget)"},
		{"zh-CN", "-h", "设置自动压缩的字节阈值（0 使用默认预算）"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			setupEnv(t, tc.lang)
			var out, stderr bytes.Buffer
			_, code, done := parseFlags([]string{tc.flag}, &out, &stderr)
			if !done || code != 0 || stderr.Len() != 0 {
				t.Fatalf("%s: code=%d done=%v stderr=%q", tc.flag, code, done, stderr.String())
			}
			if want := "\n      --compact-bytes <N>\n          " + tc.want + "\n"; !strings.Contains(out.String(), want) {
				t.Errorf("help missing %q:\n%s", want, out.String())
			}
		})
	}
}

func TestCompactBytesDetachedWorkerArgs(t *testing.T) {
	setupEnv(t, "en")
	opts, code, done := parseFlags([]string{"--detach", "-p", "summarize", "--compact-bytes", "2048"}, io.Discard, io.Discard)
	if done || code != 0 || !slices.Contains(opts.workerArgs, "--compact-bytes=2048") {
		t.Fatalf("code=%d done=%v workerArgs=%v, want --compact-bytes=2048 forwarded", code, done, opts.workerArgs)
	}
	opts, code, done = parseFlags([]string{"--detach", "-p", "summarize"}, io.Discard, io.Discard)
	if done || code != 0 || slices.Contains(opts.workerArgs, "--compact-bytes=0") {
		t.Fatalf("code=%d done=%v workerArgs=%v, want the default budget left implicit", code, done, opts.workerArgs)
	}
}

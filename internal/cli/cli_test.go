package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jasiek/typetown/internal/testindex"
)

// run executes the CLI with args and returns the exit code plus what was
// written to stdout and stderr.
func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Run(Env{Stdout: &out, Stderr: &errOut}, args)
	return code, out.String(), errOut.String()
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string // substring; "" means stdout must be empty
		wantStderr string // substring; "" means stderr must be empty
	}{
		{
			name:       "no arguments prints usage as an error",
			args:       nil,
			wantCode:   exitUsage,
			wantStderr: "usage:",
		},
		{
			name:       "help is not an error",
			args:       []string{"help"},
			wantCode:   exitOK,
			wantStdout: "usage:",
		},
		{
			name:       "-h is not an error",
			args:       []string{"-h"},
			wantCode:   exitOK,
			wantStdout: "usage:",
		},
		{
			name:       "version prints the version",
			args:       []string{"version"},
			wantCode:   exitOK,
			wantStdout: "typetown ",
		},
		{
			name:       "version names the index format it reads",
			args:       []string{"version"},
			wantCode:   exitOK,
			wantStdout: "(index format v4)",
		},
		{
			name:       "version -index-format prints only the number",
			args:       []string{"version", "-index-format"},
			wantCode:   exitOK,
			wantStdout: "4\n",
		},
		{
			name:       "version rejects extra arguments",
			args:       []string{"version", "please"},
			wantCode:   exitError,
			wantStderr: `unexpected argument "please"`,
		},
		{
			name:       "unknown command is a usage error",
			args:       []string{"nope"},
			wantCode:   exitUsage,
			wantStderr: `unknown command "nope"`,
		},
		{
			name:       "unknown flag is a usage error",
			args:       []string{"-nope"},
			wantCode:   exitUsage,
			wantStderr: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := run(t, tt.args...)

			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if !strings.Contains(stdout, tt.wantStdout) {
				t.Errorf("stdout = %q, want it to contain %q", stdout, tt.wantStdout)
			}
			if !strings.Contains(stderr, tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.wantStderr)
			}
			if tt.wantStdout == "" && stdout != "" {
				t.Errorf("stdout = %q, want it empty", stdout)
			}
		})
	}
}

func TestUsageListsEveryCommand(t *testing.T) {
	var buf bytes.Buffer
	usage(&buf)

	for _, c := range commands {
		if !strings.Contains(buf.String(), c.name) {
			t.Errorf("usage does not mention command %q", c.name)
		}
	}
}

func TestVersionIsNeverEmpty(t *testing.T) {
	if Version() == "" {
		t.Error("Version() = \"\", want a non-empty string")
	}
}

func TestQueryDisplaysTimezoneWhenPresent(t *testing.T) {
	dir := testindex.Build(t)

	code, stdout, stderr := run(t, "query", "-index", dir, "-limit", "1", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query failed: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "Europe/London") {
		t.Errorf("query stdout = %q, want Europe/London", stdout)
	}

	// Removing timezones.bin makes query omit the timezone without error.
	if err := os.Remove(filepath.Join(dir, "timezones.bin")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = run(t, "query", "-index", dir, "-limit", "1", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query without timezones.bin failed: code=%d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "Europe/London") {
		t.Errorf("query stdout still contains timezone after removal: %q", stdout)
	}
}

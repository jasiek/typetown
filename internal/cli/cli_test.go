package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	// Fixed summer UTC instant: 2025-07-15 12:30:00 UTC
	// -> Europe/London is 13:30 BST (+01:00)
	// -> America/New_York is 08:30 EDT (-04:00)
	fixedNow := func() time.Time { return time.Date(2025, 7, 15, 12, 30, 0, 0, time.UTC) }
	runAt := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := Run(Env{Stdout: &out, Stderr: &errOut, Now: fixedNow}, args)
		return code, out.String(), errOut.String()
	}

	code, stdout, stderr := runAt("query", "-index", dir, "-limit", "2", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query failed: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "Europe/London (2025-07-15 13:30 BST)") {
		t.Errorf("query stdout = %q, want London timezone and local time", stdout)
	}
	if !strings.Contains(stdout, "America/New_York (2025-07-15 08:30 EDT)") {
		t.Errorf("query stdout = %q, want New York timezone and local time", stdout)
	}

	// JSON output includes both timezone and localTime (RFC3339).
	code, stdout, stderr = runAt("query", "-index", dir, "-limit", "1", "-json", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query -json failed: code=%d stderr=%q", code, stderr)
	}
	var got []struct {
		Timezone  string `json:"timezone"`
		LocalTime string `json:"localTime"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, stdout)
	}
	if len(got) != 1 || got[0].Timezone != "Europe/London" || got[0].LocalTime != "2025-07-15T13:30:00+01:00" {
		t.Errorf("query -json = %+v, want Europe/London / 2025-07-15T13:30:00+01:00", got)
	}

	// Removing timezones.bin makes query omit both timezone and local time without error.
	if err := os.Remove(filepath.Join(dir, "timezones.bin")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runAt("query", "-index", dir, "-limit", "1", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query without timezones.bin failed: code=%d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "Europe/London") || strings.Contains(stdout, "2025-07-15") {
		t.Errorf("query stdout still contains timezone/local time after removal: %q", stdout)
	}
	code, stdout, stderr = runAt("query", "-index", dir, "-limit", "1", "-json", "london")
	if code != exitOK || stderr != "" {
		t.Fatalf("query -json without timezones.bin failed: code=%d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, `"timezone"`) || strings.Contains(stdout, `"localTime"`) {
		t.Errorf("query -json still contains timezone/localTime after removal: %s", stdout)
	}
}

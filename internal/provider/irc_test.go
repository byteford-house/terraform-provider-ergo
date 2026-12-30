package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// dialDropped logs in to a fake that hangs up during the login after sending
// lines, and returns the error of dialIRC.
func dialDropped(t *testing.T, lines ...string) (cfg *ircConfig, err error) {
	t.Helper()
	srv := newFakeIRC(t)
	srv.addAccount(chanFounder, testPassword)
	srv.hangUpDuringLogin(lines...)
	cfg = srv.config()
	s, err := dialIRC(context.Background(), cfg, chanFounder, testPassword)
	if err == nil {
		s.close()
		t.Fatal("dialIRC succeeded although the server hung up during the login")
	}
	return cfg, err
}

func TestADroppedLoginReportsTheServersLine(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{
			name:  "ERROR line",
			lines: []string{"ERROR :Closing Link: 203.0.113.9 (Too many connections)"},
			want:  []string{"The server said: ERROR :Closing Link: 203.0.113.9 (Too many connections)"},
		},
		{
			name:  "error numeric",
			lines: []string{":fake.test 465 * :You are banned"},
			want:  []string{"The server said: 465 :You are banned"},
		},
		{
			name:  "numeric and ERROR",
			lines: []string{":fake.test 465 * :You are banned", "ERROR :Closing Link: fake.test (Banned)"},
			want:  []string{"465 :You are banned / ERROR :Closing Link: fake.test (Banned)"},
		},
		{
			name:  "NOTICE of the server",
			lines: []string{":fake.test NOTICE * :Throttled: too many connections from your address"},
			want:  []string{"NOTICE :Throttled: too many connections from your address"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := dialDropped(t, tt.lines...)
			got := err.Error()
			for _, want := range append([]string{
				"logging in to the Ergo IRC server " + cfg.address,
				fmt.Sprintf("as %q failed: Disconnected by server.", chanFounder),
			}, tt.want...) {
				if !strings.Contains(got, want) {
					t.Errorf("the error does not contain %q: %s", want, got)
				}
			}
		})
	}
}

func TestALoginDroppedInSilenceKeepsTheOldError(t *testing.T) {
	cfg, err := dialDropped(t,
		":someone!user@host NOTICE * :a message of another user is not the server's reason",
		":fake.test 372 * :- a line that is not an error",
	)
	want := fmt.Sprintf("logging in to the Ergo IRC server %s as %q failed: Disconnected by server.", cfg.address, chanFounder)
	eq(t, "error", err.Error(), want)

	cfg, err = dialDropped(t)
	want = fmt.Sprintf("logging in to the Ergo IRC server %s as %q failed: Disconnected by server.", cfg.address, chanFounder)
	eq(t, "error without any line", err.Error(), want)
}

// What the server echoes is scrubbed: the password, even with a formatting
// code inside it, and the control characters.
func TestADroppedLoginsLineIsScrubbed(t *testing.T) {
	_, err := dialDropped(t, "ERROR :\x02Closing Link\x02 \x1f(password {password}) \x01bye\x07")
	got := err.Error()
	if strings.Contains(got, testPassword) {
		t.Errorf("the error contains the password: %s", got)
	}
	for _, want := range []string{"Closing Link (password [redacted]) bye"} {
		if !strings.Contains(got, want) {
			t.Errorf("the error does not contain %q: %s", want, got)
		}
	}
	for _, r := range got {
		if r < 0x20 {
			t.Errorf("the error contains the control character %q: %s", r, got)
		}
	}
}

// A password with a control character in the middle, as a server could echo it
// to get past a plain search, is found as well.
func TestADroppedLoginsLineHidesAPasswordSplitByControlCharacters(t *testing.T) {
	half := len(testPassword) / 2
	split := testPassword[:half] + "\x02" + testPassword[half:]
	_, err := dialDropped(t, "ERROR :bad login "+split)
	if got := err.Error(); strings.Contains(got, testPassword) {
		t.Errorf("the error contains the password: %s", got)
	}
}

// A server that sends lines without end keeps only the last few.
func TestADroppedLoginKeepsOnlyTheLastLines(t *testing.T) {
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, fmt.Sprintf(":fake.test 465 * :refusal-%02d", i))
	}
	_, err := dialDropped(t, lines...)
	got := err.Error()
	for i := 1; i <= 20; i++ {
		kept := strings.Contains(got, fmt.Sprintf("refusal-%02d", i))
		if want := i > 20-loginLinesKept; kept != want {
			t.Errorf("refusal-%02d kept: %v, want %v: %s", i, kept, want, got)
		}
	}
}

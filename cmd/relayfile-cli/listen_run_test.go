package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runListenTemplate(t *testing.T, tmpl string, evt listenEvent, raw string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	var out bytes.Buffer
	runListenCommand(context.Background(), tmpl, evt, json.RawMessage(raw), &out)
	return out.String()
}

func TestRunListenCommandPassesValuesThroughEveryQuotingStyle(t *testing.T) {
	evt := listenEvent{Path: "/linear/it's a \"big\"  one", Type: "file.created", Provider: "linear", Revision: "r1"}
	for tmpl, want := range map[string]string{
		`printf %s {{path}}`:                                     evt.Path,
		`printf %s "{{path}}"`:                                   evt.Path,
		`printf %s '{{path}}'`:                                   evt.Path,
		`printf %s 'New at {{path}}. Go.'`:                       "New at " + evt.Path + ". Go.",
		`printf %s "New \"at\" {{path}}."`:                       `New "at" ` + evt.Path + ".",
		`printf '%s|%s|%s' {{type}} '{{provider}}' {{revision}}`: "file.created|linear|r1",
		`printf %s '{{event}}'`:                                  `{"a":"b c"}`,
		`cat {{event_file}}`:                                     `{"a":"b c"}`,
		`cat`:                                                    `{"a":"b c"}`,
	} {
		if got := runListenTemplate(t, tmpl, evt, `{"a":"b c"}`); got != want {
			t.Errorf("%s = %q, want %q", tmpl, got, want)
		}
	}
}

func TestRunListenCommandNeverExecutesEventValues(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pwned")
	for _, payload := range []string{
		"$(touch " + marker + ")",
		"`touch " + marker + "`",
		"; touch " + marker + " #",
		"'; touch " + marker + "; '",
		"\"; touch " + marker + "; \"",
		"'\"$(touch " + marker + ")\"'",
	} {
		for _, tmpl := range []string{
			`echo {{path}}`,
			`echo "{{path}}"`,
			`echo 'x {{path}} y'`,
			`echo "$(printf %s "{{path}}")"`,
			`echo '{{event}}'`,
			`echo {{event}}`,
		} {
			raw, err := json.Marshal(map[string]string{"path": payload})
			if err != nil {
				t.Fatal(err)
			}
			runListenTemplate(t, tmpl, listenEvent{Path: payload}, string(raw))
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("payload %q ran through template %q", payload, tmpl)
			}
		}
	}
}

func TestRunListenCommandSkipsOversizedEvent(t *testing.T) {
	raw := `"` + strings.Repeat("x", maxRunListenCommandBytes) + `"`
	if got := runListenTemplate(t, `echo {{event}}`, listenEvent{}, raw); got != "" {
		t.Fatalf("oversized event ran: %d bytes of output", len(got))
	}
	if got := runListenTemplate(t, `wc -c < {{event_file}}`, listenEvent{}, raw); strings.TrimSpace(got) == "" {
		t.Fatal("{{event_file}} should work for an event too large to inline")
	}
}

func TestOpenBrowserRejectsNonWebTargets(t *testing.T) {
	for _, target := range []string{"", "file:///etc/passwd", "/Applications/Calculator.app", "-a Calculator", "ssh://host", "https:opaque", "javascript:alert(1)"} {
		if err := openBrowser(target); err == nil {
			t.Errorf("openBrowser(%q) was accepted", target)
		}
	}
}

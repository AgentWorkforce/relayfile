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
		`printf %s {{path}}`:                                                                  evt.Path,
		`printf %s "{{path}}"`:                                                                evt.Path,
		`printf %s '{{path}}'`:                                                                evt.Path,
		`printf %s 'New at {{path}}. Go.'`:                                                    "New at " + evt.Path + ". Go.",
		`printf %s "New \"at\" {{path}}."`:                                                    `New "at" ` + evt.Path + ".",
		`printf '%s|%s|%s' {{type}} '{{provider}}' {{revision}}`:                              "file.created|linear|r1",
		`printf %s '{{event}}'`:                                                               `{"a":"b c"}`,
		`printf '<%s>' "$(printf '<%s>' "{{path}}")"`:                                         "<<" + evt.Path + ">>",
		`printf '<%s>' "$(printf '<%s>' {{path}})"`:                                           "<<" + evt.Path + ">>",
		`printf '<%s>' "$(printf '<%s>' '{{path}}')" "{{type}}"`:                              "<<" + evt.Path + ">><file.created>",
		`printf '<%s>' "$( (printf '<%s>' "{{path}}") )" '{{type}}'`:                          "<<" + evt.Path + ">><file.created>",
		"printf '<%s>' \"`printf '<%s>' '{{type}}'`\" '{{path}}'":                             "<<file.created>><" + evt.Path + ">",
		`printf '%s %s' "$((1+2))" "{{path}}"`:                                                "3 " + evt.Path,
		"# don't stop\nprintf %s '{{path}}'":                                                  evt.Path,
		"cat <<EOF\n$RELAYFILE_EVENT_PATH\nEOF":                                               evt.Path + "\n",
		"cat <<EOF\nIt's {{path}}\nEOF\nprintf '<%s>' \"{{path}}\"":                           "It's " + evt.Path + "\n<" + evt.Path + ">",
		"cat <<EOF\nIt's $RELAYFILE_EVENT_PATH\nEOF\nprintf '<%s>' \"{{path}}\"":              "It's " + evt.Path + "\n<" + evt.Path + ">",
		"cat <<'EOF'\nIt's {{path}} `\nEOF\nprintf '<%s>' '{{path}}'":                         "It's {{path}} `\n<" + evt.Path + ">",
		"cat <<-\\EOF | cat\n\tdon't\n\tEOF\nprintf '<%s>' {{path}}":                          "don't\n<" + evt.Path + ">",
		"cat <<A - <<B; printf '<%s>' '{{type}}'\nit's\nA\n\"{{path}}\nB\nprintf %s {{path}}": "\"" + evt.Path + "\n<file.created>" + evt.Path,
		"cat <<EOF\n$(printf '<%s>' \"{{path}}\") EOF\nEOF\nprintf %s {{path}}":               "<" + evt.Path + "> EOF\n" + evt.Path,
		"printf '<%s>' \"`cat <<EOF\n{{path}}\nEOF`\" '{{path}}'":                             "<" + evt.Path + "><" + evt.Path + ">",
		"printf '<%s>' \"$(cat <<EOF\n{{path}}\nEOF\n)\" '{{path}}'":                          "<" + evt.Path + "><" + evt.Path + ">",
		"printf '%s ' \"$((1<<2))\" \"$(( (1<<2) + 1 ))\"\nprintf %s \"{{path}}\"":            "4 5 " + evt.Path,
		"cat <<\"E\\\\O\\F\"\nit's\nE\\O\\F\nprintf %s {{path}}":                              "it's\n" + evt.Path,
		`cat {{event_file}}`:                                                                  `{"a":"b c"}`,
		`cat`:                                                                                 `{"a":"b c"}`,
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
			"cat <<EOF\n{{path}}\nEOF",
			"cat <<EOF\n$(printf %s '{{path}}')\nEOF",
			"cat <<'EOF'\n{{path}}\nEOF\necho \"{{path}}\"",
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

func TestRunListenCommandIgnoresUnusedUnsafeValues(t *testing.T) {
	evt := listenEvent{Path: "/a\x00b", Revision: strings.Repeat("r", maxRunListenCommandBytes)}
	for _, tmpl := range []string{`cat`, `cat {{event_file}}`} {
		if got := runListenTemplate(t, tmpl, evt, `{"a":1}`); got != `{"a":1}` {
			t.Errorf("%s = %q", tmpl, got)
		}
	}
}

func TestOpenBrowserRejectsNonWebTargets(t *testing.T) {
	for _, target := range []string{"", "file:///etc/passwd", "/Applications/Calculator.app", "-a Calculator", "ssh://host", "https:opaque", "javascript:alert(1)"} {
		if err := openBrowser(target); err == nil {
			t.Errorf("openBrowser(%q) was accepted", target)
		}
	}
}

func TestOpenPrivateLogTightensExistingLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	logFile := filepath.Join(t.TempDir(), "listen.log")
	if err := os.WriteFile(logFile, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handle, err := openPrivateLog(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("log mode = %o, want 600", got)
	}
}

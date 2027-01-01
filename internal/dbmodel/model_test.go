package dbmodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestPasswordNeverPrints(t *testing.T) {
	const plain = "s3cret-value-of-the-test"
	p := AppPasswords{App: plain, Readonly: plain}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "p", p.App, "both", p)
	js, err := json.Marshal(map[string]any{"p": p.App, "both": p})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{
		fmt.Sprint(p, p.App), fmt.Sprintf("%v %+v %#v %s %q %x", p, p, p, p.App, p.App, p.App), log.String(), string(js),
	} {
		if strings.Contains(out, plain) || strings.Contains(out, fmt.Sprintf("%x", plain)) {
			t.Errorf("password printed: %s", out)
		}
	}
	if p.App.Reveal() != plain {
		t.Error("Reveal must return the plaintext")
	}
}

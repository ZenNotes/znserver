package main

import (
	"strings"
	"testing"

	"github.com/ZenNotes/znserver"
)

func TestInfoText(t *testing.T) {
	for _, arg := range []string{"help", "--help", "-help", "-h"} {
		if !strings.HasPrefix(infoText(arg), "Usage: zennotes-server") {
			t.Errorf("%s should show the usage", arg)
		}
	}
	for _, arg := range []string{"version", "--version", "-version", "-v"} {
		if !strings.Contains(infoText(arg), znserver.Version()) {
			t.Errorf("%s should show the version", arg)
		}
	}
	// Anything else starts the server, as it always has.
	for _, arg := range []string{"", "serve", "--bind"} {
		if infoText(arg) != "" {
			t.Errorf("%q should start the server", arg)
		}
	}
}

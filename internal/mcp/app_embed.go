package mcp

import (
	_ "embed"
	"os"
	"strings"
)

const (
	terminalAppURI  = "ui://fleet/terminal.html"
	terminalAppMIME = "text/html;profile=mcp-app"
)

//go:embed app/terminal.html
var embeddedTerminalAppHTML string

func readTerminalAppHTML() (string, error) {
	if override := strings.TrimSpace(os.Getenv("FLEET_APP_HTML")); override != "" {
		b, err := os.ReadFile(override)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	return embeddedTerminalAppHTML, nil
}

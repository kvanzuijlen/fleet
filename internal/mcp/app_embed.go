package mcp

import (
	_ "embed"
	"os"
	"strings"
)

const (
	terminalAppURI  = "ui://fleet/terminal.html"
	devicesAppURI   = "ui://fleet/devices.html"
	jobsAppURI      = "ui://fleet/jobs.html"
	terminalAppMIME = "text/html;profile=mcp-app"
)

//go:embed app/terminal.html
var embeddedTerminalAppHTML string

func isAppResourceURI(uri string) bool {
	switch strings.TrimSpace(uri) {
	case terminalAppURI, devicesAppURI, jobsAppURI:
		return true
	default:
		return false
	}
}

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

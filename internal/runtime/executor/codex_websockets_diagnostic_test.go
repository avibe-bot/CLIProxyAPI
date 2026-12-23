package executor

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
)

func TestCodexWebsocketDisconnectDiagnosticOmitsPeerData(t *testing.T) {
	var out bytes.Buffer
	logger := log.StandardLogger()
	previous := logger.Out
	level := logger.GetLevel()
	logger.SetOutput(&out)
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() { logger.SetOutput(previous); logger.SetLevel(level) })
	const marker = "synthetic-private-marker"
	logCodexWebsocketDisconnectedWithLastEvent(nil, "fixture-session", marker, marker, "read_error", marker, errors.New(marker))
	if out.Len() == 0 || strings.Contains(out.String(), marker) {
		t.Fatal("disconnect diagnostic must contain no credential identifier, URL, peer event or error body")
	}
}

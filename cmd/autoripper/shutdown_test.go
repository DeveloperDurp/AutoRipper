package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
)

func TestShutdownReportsHTTPFailure(t *testing.T) {
	svc := service.New(service.Config{OutputDir: t.TempDir()}, nil, nil, nil, nil)
	var output bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	failure := errors.New("injected HTTP drain failure")
	shutdown(ctx, svc, func(ctx context.Context) error {
		select {
		case <-svc.Done():
			return failure
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if !strings.Contains(output.String(), failure.Error()) {
		t.Fatalf("missing HTTP failure: %s", output.String())
	}
}
